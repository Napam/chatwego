package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"text/template"
	"time"

	"github.com/Napam/chatwego/db/generated/sqlc"
	"github.com/Napam/chatwego/lib/agent/skills"
	"github.com/Napam/chatwego/lib/agent/tools"
	"github.com/openai/openai-go/v3"
)

// systemPromptTemplate lists each loaded skill (name + description) so the
// model knows what's available and can fetch one with the "skill" tool --
// only summaries, not full bodies. Data: skills.Sorted(). {{if .}} treats
// empty slice as false, so whole section incl. leading blank line disappears
// if no skills loaded.
var systemPromptTemplate = template.Must(template.New("systemPrompt").Parse(
	`
You are a helpful assistant.{{if .}}

Available skills. Fetch one with the skill tool before acting on it:
{{range .}}- {{.Name}}: {{.Description}}
{{end}}{{end}}
`,
))

// systemPrompt: rendered once at package init.
var systemPrompt = buildSystemPrompt()

func buildSystemPrompt() string {
	var b strings.Builder
	if err := systemPromptTemplate.Execute(&b, skills.Sorted()); err != nil {
		panic("failed to build system prompt: " + err.Error())
	}
	return b.String()
}

// maxToolRounds caps tool calls per reply. Past it, the next round omits Tools
// and appends stopCallingToolsNotice, so a well-behaved model answers in text.
// Dropping Tools alone isn't enough for models like local llama.cpp that
// emulate tool calls via learned text tokens (no API grammar constraints) --
// they still emit that syntax as plain content, and a compatible provider can
// still return structured calls. So a round past the cap that returns calls is
// treated as final: its calls are never executed, which bounds the loop no
// matter what upstream sends.
const maxToolRounds = 25

// stopCallingToolsNotice: one-off system message appended on the
// maxToolRounds round. Request-only, never persisted to chat_messages, so it
// doesn't leak into future turns.
const stopCallingToolsNotice = "You have used the maximum number of tool calls " +
	"allowed for this reply. Do not attempt to call any more tools, and do not " +
	"output tool call syntax. Answer the user directly now, in plain text, " +
	"using the information already gathered."

// toolParams: Tools sent with every request, built from tools.All.
var toolParams = func() []openai.ChatCompletionToolUnionParam {
	params := make([]openai.ChatCompletionToolUnionParam, len(tools.All))
	for i, t := range tools.All {
		params[i] = t.Param()
	}
	return params
}()

// callTool runs a tool by name; result fed back to the model. ctx is the
// reply's context, so cancelling the reply stops in-flight tool work.
func callTool(ctx context.Context, tc StoredToolCall) (string, error) {
	t, ok := tools.Find(tc.Name)
	if !ok {
		return "", fmt.Errorf("unknown tool: %q", tc.Name)
	}
	return t.Call(ctx, tc.Arguments)
}

// maxParallelToolCalls bounds how many tool calls run at once in a round.
// Extra calls queue, so a model returning many calls can't spawn unbounded
// goroutines or hammer upstream APIs all at once.
const maxParallelToolCalls = 4

// toolRunner runs one tool call. callTool is the production runner; tests
// substitute a fake so they never touch the network.
type toolRunner func(ctx context.Context, tc StoredToolCall) (string, error)

// toolOutcome is one worker's result, tagged with the call's index so results
// can go back into the model's order no matter which call finished first.
type toolOutcome struct {
	index   int
	record  ToolCallRecord
	err     error
	elapsed time.Duration
}

// executeToolCalls runs calls concurrently, at most maxParallelToolCalls at a
// time, and returns their records in the model's original order. Workers only
// run tools and report into a buffered channel; this coordinator is the only
// goroutine invoking handlers, because the reply writers are not
// concurrency-safe.
//
// A tool error is not fatal: its record reads "error: ...", the error is
// passed to OnToolCallDone, and the other calls still finish. A handler error
// aborts. When ctx is cancelled, queued calls are dropped, running calls are
// awaited, and the ctx error is returned with no records, since a partial
// result set can't be replayed as a valid tool round.
func executeToolCalls(
	ctx context.Context,
	calls []StoredToolCall,
	run toolRunner,
	h ReplyHandlers,
) ([]ToolCallRecord, error) {
	records := make([]ToolCallRecord, len(calls))
	outcomes := make(chan toolOutcome, len(calls))
	sem := make(chan struct{}, maxParallelToolCalls)
	// A handler error means no more progress can be delivered, so cancel the
	// child context instead of waiting on in-flight tool calls (often HTTP)
	// whose results can no longer be sent anywhere.
	toolCtx, cancelTools := context.WithCancel(ctx)
	defer cancelTools()

	var abortErr error
	var completed int
	// recordsComplete is true when only a progress write failed: every call
	// already produced a result, so the records are safe to persist.
	recordsComplete := false
	// finish records one worker's result and forwards it to OnToolCallDone.
	// Only the coordinator calls handlers, so the reply writers stay serial.
	finish := func(outcome toolOutcome) {
		record := outcome.record
		if outcome.err != nil {
			record.Result = fmt.Sprintf("error: %s", outcome.err)
		}
		record.Result = normalizeLineEndings(record.Result)
		records[outcome.index] = record
		completed++
		if abortErr != nil || h.OnToolCallDone == nil {
			return
		}
		if err := h.OnToolCallDone(record, outcome.elapsed, outcome.err); err != nil {
			recordsComplete = completed == len(calls)
			abortErr = fmt.Errorf("write tool call done: %w", err)
			cancelTools()
		}
	}

	launched, running := 0, 0
coordinator:
	for {
		canLaunch := launched < len(calls) && abortErr == nil && ctx.Err() == nil
		switch {
		case running > 0 && canLaunch:
			// Wait for either a free slot or a finished call, so Done goes out
			// as soon as a call ends instead of after the last one launches.
			// A worker reports before releasing its slot, so a free slot
			// always has a matching outcome queued.
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				continue
			case outcome := <-outcomes:
				running--
				finish(outcome)
				continue
			}
		case running > 0:
			outcome := <-outcomes
			running--
			finish(outcome)
			continue
		case canLaunch:
			// No worker in flight, so the slot is free.
			sem <- struct{}{}
		default:
			break coordinator
		}

		// A slot is held: launch the next call.
		index := launched
		launched++
		call := calls[index]
		if ctx.Err() != nil {
			<-sem
			continue
		}
		if h.OnToolCallStart != nil {
			if err := h.OnToolCallStart(call); err != nil {
				<-sem
				abortErr = fmt.Errorf("write tool call start: %w", err)
				cancelTools()
				continue
			}
		}
		running++
		go func() {
			defer func() { <-sem }()
			start := time.Now()
			result, err := run(toolCtx, call)
			outcomes <- toolOutcome{
				index:   index,
				record:  ToolCallRecord{StoredToolCall: call, Result: result},
				err:     err,
				elapsed: time.Since(start),
			}
		}()
	}

	if abortErr != nil {
		if recordsComplete {
			return records, abortErr
		}
		return nil, abortErr
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("run tool calls: %w", err)
	}
	return records, nil
}

// normalizeLineEndings replaces CRLF and bare CR with LF. Tool results are
// rendered through patch elements, which upstream splits only on "\n"; a raw
// "\r" would otherwise be read as a line break by the browser's SSE parser and
// corrupt the patch. Persisted results match what was streamed.
func normalizeLineEndings(s string) string {
	return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s)
}

// StoredToolCall: JSON shape in chat_messages.tool_calls; read back by
// buildMessages to reconstruct history.
type StoredToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolCallRecord: StoredToolCall + result, so callers can persist the full
// tool exchange (call + result) across turns.
type ToolCallRecord struct {
	StoredToolCall
	Result string
}

// Round: one request/response round. ToolCalls is populated when the model
// called tools; a round can also carry reply text alongside those calls.
type Round struct {
	Content   string
	Reasoning string
	ToolCalls []ToolCallRecord
}

// toolCallParam: param sending a tool call back to the model; shared by live
// rounds and history reconstruction (StoredToolCall from the database).
func toolCallParam(tc StoredToolCall) openai.ChatCompletionMessageToolCallUnionParam {
	return openai.ChatCompletionMessageToolCallUnionParam{
		OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
			ID: tc.ID,
			Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{
				Name:      tc.Name,
				Arguments: tc.Arguments,
			},
		},
	}
}

// Agent streams chat replies from a session's message history via an
// OpenAI-compatible chat completion API.
type Agent struct {
	client openai.Client
	model  string
}

func New(client openai.Client, model string) *Agent {
	return &Agent{client: client, model: model}
}

// ReplyHandlers receives the events StreamReply emits. Every field is
// optional (nil handler skipped). Named rather than positional so OnDelta and
// OnReasoningDelta -- same signature -- can't be swapped by mistake. A
// handler returning an error aborts the reply.
type ReplyHandlers struct {
	// OnRoundStart fires before each round streams; caller sets up a fresh
	// destination (e.g. new chat bubble) per round, matching history
	// reconstruction on reload.
	OnRoundStart func() error
	// OnDelta fires per chunk of reply text.
	OnDelta func(delta string) error
	// OnReasoningDelta fires per chunk of reasoning text, if the model
	// exposes any (e.g. llama.cpp's "reasoning_content").
	OnReasoningDelta func(delta string) error
	// OnToolCallStart fires when each tool call starts. Calls in a round run
	// concurrently, so starts follow the model's order but completions can
	// interleave.
	OnToolCallStart func(call StoredToolCall) error
	// OnToolCallDone fires as each call finishes, with its record, how long
	// the call took, and the tool error (nil on success). The record's Result
	// already reads "error: ..." when the call failed.
	OnToolCallDone func(call ToolCallRecord, elapsed time.Duration, err error) error
}

// StreamReply sends session history to the LLM and streams the reply through
// h (see ReplyHandlers). Each round (see Round) is a separate request/response
// round-trip, persisted as its own assistant row plus tool-result rows.
// Returns every round -- including tool-calling ones -- so the caller can
// persist the full exchange, plus an error if the stream failed or a handler
// errored.
//
// Tool calls run locally; independent calls in a round run concurrently and
// results keep the model's order. Results feed back for another round. After
// maxToolRounds, tools are dropped and stopCallingToolsNotice is sent; a round
// past the cap that still returns calls is final and its calls are not run.
func (a *Agent) StreamReply(
	ctx context.Context,
	history []sqlc.ChatMessage,
	h ReplyHandlers,
) (rounds []Round, err error) {
	messages := buildMessages(history)

	for round := 0; ; round++ {
		if h.OnRoundStart != nil {
			if err := h.OnRoundStart(); err != nil {
				return rounds, fmt.Errorf("start round: %w", err)
			}
		}
		// Past the round cap: drop Tools and send stopCallingToolsNotice.
		// Both needed -- models like llama.cpp still emit tool-call syntax
		// as raw content otherwise.
		requestTools := toolParams
		requestMessages := messages
		if round >= maxToolRounds {
			requestTools = nil
			requestMessages = append(
				append([]openai.ChatCompletionMessageParamUnion{}, messages...),
				openai.SystemMessage(stopCallingToolsNotice),
			)
		}
		acc, text, reasoning, err := a.streamOnce(ctx, requestMessages, requestTools, h)
		if err != nil {
			rounds = append(rounds, Round{Content: text, Reasoning: reasoning})
			return rounds, err
		}

		if len(acc.Choices) == 0 {
			rounds = append(rounds, Round{Content: text, Reasoning: reasoning})
			return rounds, nil
		}
		toolCalls := acc.Choices[0].Message.ToolCalls
		if len(toolCalls) == 0 {
			rounds = append(rounds, Round{Content: text, Reasoning: reasoning})
			return rounds, nil
		}
		if round >= maxToolRounds {
			// The tool-free request still returned calls. Executing them
			// would open another round and let a misbehaving provider run
			// tools forever. Keep what the model said and stop; the calls
			// have no results, so they can't be persisted as a valid tool
			// exchange.
			slog.Debug(
				"Dropping tool calls returned after the tool cap",
				slog.Int("round", round),
				slog.Int("tool_calls", len(toolCalls)),
			)
			rounds = append(rounds, Round{Content: text, Reasoning: reasoning})
			return rounds, nil
		}

		assistantMsg := openai.ChatCompletionAssistantMessageParam{
			Content: openai.ChatCompletionAssistantMessageParamContentUnion{
				OfString: openai.String(text),
			},
		}
		stored := make([]StoredToolCall, 0, len(toolCalls))
		for _, toolCall := range toolCalls {
			// toolCall.ToParam() round-trips raw JSON, which the accumulator
			// never populates (it builds fields from deltas), so it marshals
			// empty. Build the param from accumulated fields instead.
			stored = append(stored, StoredToolCall{
				ID:        toolCall.ID,
				Name:      toolCall.Function.Name,
				Arguments: toolCall.Function.Arguments,
			})
		}

		// Calls run concurrently, but records come back in the model's order.
		records, err := executeToolCalls(ctx, stored, callTool, h)
		if err != nil {
			// A partial round can't be replayed as a valid tool exchange, so
			// drop the records unless every call finished and only the final
			// progress write failed.
			rounds = append(rounds, Round{
				Content:   text,
				Reasoning: reasoning,
				ToolCalls: records,
			})
			return rounds, err
		}

		// Assistant's tool-call message must precede the tool results.
		for _, record := range records {
			assistantMsg.ToolCalls = append(
				assistantMsg.ToolCalls,
				toolCallParam(record.StoredToolCall),
			)
		}
		messages = append(
			messages,
			openai.ChatCompletionMessageParamUnion{OfAssistant: &assistantMsg},
		)
		for _, record := range records {
			messages = append(messages, openai.ToolMessage(record.Result, record.ID))
		}
		rounds = append(rounds, Round{Content: text, Reasoning: reasoning, ToolCalls: records})
	}
}

// streamOnce sends one chat completion request and streams its reply;
// returns the accumulated completion (used to detect tool calls) plus the
// response text and reasoning text.
func (a *Agent) streamOnce(
	ctx context.Context,
	messages []openai.ChatCompletionMessageParamUnion,
	requestTools []openai.ChatCompletionToolUnionParam,
	h ReplyHandlers,
) (acc openai.ChatCompletionAccumulator, response, reasoning string, err error) {
	stream := a.client.Chat.Completions.NewStreaming(ctx, openai.ChatCompletionNewParams{
		Model:    openai.ChatModel(a.model),
		Messages: messages,
		Tools:    requestTools,
	})
	defer func() {
		if closeErr := stream.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	var b, r strings.Builder
	for stream.Next() {
		if ctx.Err() != nil {
			return acc, b.String(), r.String(), ctx.Err()
		}
		chunk := stream.Current()
		acc.AddChunk(chunk)
		if len(chunk.Choices) == 0 {
			continue
		}
		delta := chunk.Choices[0].Delta

		if reasoning := reasoningDelta(delta); reasoning != "" {
			r.WriteString(reasoning)
			if h.OnReasoningDelta != nil {
				if err := h.OnReasoningDelta(reasoning); err != nil {
					return acc, b.String(), r.String(), fmt.Errorf("write reasoning delta: %w", err)
				}
			}
		}

		if delta.Content == "" {
			continue
		}
		b.WriteString(delta.Content)
		if h.OnDelta != nil {
			if err := h.OnDelta(delta.Content); err != nil {
				return acc, b.String(), r.String(), fmt.Errorf("write delta: %w", err)
			}
		}
	}
	if err := stream.Err(); err != nil {
		return acc, b.String(), r.String(), fmt.Errorf("stream chat completion: %w", err)
	}
	return acc, b.String(), r.String(), nil
}

// reasoningDelta extracts "reasoning_content", streamed by llama.cpp (and
// other OpenAI-compatible servers) for reasoning models. Not part of the
// official schema, so it lands in JSON.ExtraFields, never the typed fields.
func reasoningDelta(delta openai.ChatCompletionChunkChoiceDelta) string {
	field, ok := delta.JSON.ExtraFields["reasoning_content"]
	if !ok {
		return ""
	}
	var content string
	if err := json.Unmarshal([]byte(field.Raw()), &content); err != nil {
		return ""
	}
	return content
}

// buildMessages turns stored rows into the OpenAI message array, system prompt
// first, in row order.
func buildMessages(history []sqlc.ChatMessage) []openai.ChatCompletionMessageParamUnion {
	messages := make([]openai.ChatCompletionMessageParamUnion, 0, len(history)+1)
	messages = append(messages, openai.SystemMessage(systemPrompt))
	for _, m := range history {
		switch m.Type {
		case "user":
			messages = append(messages, openai.UserMessage(m.Content.String))
		case "assistant":
			assistantMsg := openai.ChatCompletionAssistantMessageParam{
				Content: openai.ChatCompletionAssistantMessageParamContentUnion{
					OfString: openai.String(m.Content.String),
				},
			}
			if m.ToolCalls.Valid {
				var stored []StoredToolCall
				if err := json.Unmarshal([]byte(m.ToolCalls.String), &stored); err == nil {
					for _, tc := range stored {
						assistantMsg.ToolCalls = append(assistantMsg.ToolCalls, toolCallParam(tc))
					}
				}
			}
			messages = append(
				messages,
				openai.ChatCompletionMessageParamUnion{OfAssistant: &assistantMsg},
			)
		case "tool":
			messages = append(messages, openai.ToolMessage(m.Content.String, m.ToolCallID.String))
		}
	}
	return messages
}
