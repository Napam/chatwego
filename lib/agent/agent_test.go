package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

// testCalls builds n distinct calls in model order.
func testCalls(n int) []StoredToolCall {
	calls := make([]StoredToolCall, n)
	for i := range calls {
		calls[i] = StoredToolCall{
			ID:        fmt.Sprintf("call_%d", i+1),
			Name:      "test_tool",
			Arguments: "{}",
		}
	}
	return calls
}

type toolOutcomeList struct {
	records []ToolCallRecord
	err     error
}

func TestExecuteToolCallsRunsConcurrently(t *testing.T) {
	calls := testCalls(3)
	allStarted := make(chan struct{})
	release := make(chan struct{})

	var count atomic.Int32
	run := func(_ context.Context, tc StoredToolCall) (string, error) {
		if count.Add(1) == int32(len(calls)) {
			close(allStarted)
		}
		<-release
		return "result " + tc.ID, nil
	}

	done := make(chan toolOutcomeList, 1)
	go func() {
		records, err := executeToolCalls(context.Background(), calls, run, ReplyHandlers{})
		done <- toolOutcomeList{records: records, err: err}
	}()

	select {
	case <-allStarted:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("tool calls did not all start; they are not running concurrently")
	}
	close(release)

	got := <-done
	if got.err != nil {
		t.Fatalf("executeToolCalls() error = %v", got.err)
	}
	for i, call := range calls {
		if got.records[i].ID != call.ID {
			t.Errorf("records[%d].ID = %q, want %q", i, got.records[i].ID, call.ID)
		}
	}
}

func TestExecuteToolCallsKeepsModelOrder(t *testing.T) {
	calls := testCalls(3)
	release := map[string]chan struct{}{
		"call_1": make(chan struct{}),
		"call_2": make(chan struct{}),
		"call_3": make(chan struct{}),
	}
	finished := make(chan string, len(calls))
	handlers := ReplyHandlers{
		OnToolCallDone: func(call ToolCallRecord, _ time.Duration, _ error) error {
			finished <- call.ID
			return nil
		},
	}
	run := func(_ context.Context, tc StoredToolCall) (string, error) {
		<-release[tc.ID]
		return "result " + tc.ID, nil
	}

	done := make(chan toolOutcomeList, 1)
	go func() {
		records, err := executeToolCalls(context.Background(), calls, run, handlers)
		done <- toolOutcomeList{records: records, err: err}
	}()

	// Finish in reverse model order: the record order must not follow it.
	for _, id := range []string{"call_3", "call_2", "call_1"} {
		close(release[id])
		select {
		case got := <-finished:
			if got != id {
				t.Fatalf("done event for %q, want %q", got, id)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not finish", id)
		}
	}

	got := <-done
	if got.err != nil {
		t.Fatalf("executeToolCalls() error = %v", got.err)
	}
	for i, call := range calls {
		if got.records[i].ID != call.ID {
			t.Errorf("records[%d].ID = %q, want %q", i, got.records[i].ID, call.ID)
		}
		if want := "result " + call.ID; got.records[i].Result != want {
			t.Errorf("records[%d].Result = %q, want %q", i, got.records[i].Result, want)
		}
	}
}

func TestExecuteToolCallsKeepsGoingAfterToolError(t *testing.T) {
	calls := testCalls(3)
	boom := errors.New("boom")
	callErrs := make(map[string]error)
	handlers := ReplyHandlers{
		OnToolCallDone: func(call ToolCallRecord, _ time.Duration, err error) error {
			callErrs[call.ID] = err
			return nil
		},
	}
	run := func(_ context.Context, tc StoredToolCall) (string, error) {
		if tc.ID == "call_2" {
			return "", boom
		}
		return "ok " + tc.ID, nil
	}

	records, err := executeToolCalls(context.Background(), calls, run, handlers)
	if err != nil {
		t.Fatalf("executeToolCalls() error = %v, want nil", err)
	}
	want := []string{"ok call_1", "error: boom", "ok call_3"}
	for i, wantResult := range want {
		if records[i].Result != wantResult {
			t.Errorf("records[%d].Result = %q, want %q", i, records[i].Result, wantResult)
		}
	}
	if !errors.Is(callErrs["call_2"], boom) {
		t.Errorf("done error for call_2 = %v, want %v", callErrs["call_2"], boom)
	}
	if callErrs["call_1"] != nil || callErrs["call_3"] != nil {
		t.Errorf("unexpected done errors: %v", callErrs)
	}
}

func TestExecuteToolCallsCancellationStopsQueuedCalls(t *testing.T) {
	calls := testCalls(maxParallelToolCalls + 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var started atomic.Int32
	runStarted := make(chan struct{}, len(calls))
	run := func(runCtx context.Context, _ StoredToolCall) (string, error) {
		started.Add(1)
		runStarted <- struct{}{}
		<-runCtx.Done()
		return "", runCtx.Err()
	}

	done := make(chan toolOutcomeList, 1)
	go func() {
		records, err := executeToolCalls(ctx, calls, run, ReplyHandlers{})
		done <- toolOutcomeList{records: records, err: err}
	}()

	// Fill the pool, then cancel while the rest are still queued.
	for range maxParallelToolCalls {
		select {
		case <-runStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("pool did not fill")
		}
	}
	cancel()

	select {
	case got := <-done:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("executeToolCalls() error = %v, want context.Canceled", got.err)
		}
		if got.records != nil {
			t.Errorf("records = %v, want nil for a cancelled round", got.records)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("executeToolCalls did not return after cancellation")
	}
	if got := started.Load(); got != maxParallelToolCalls {
		t.Errorf("started %d calls, want %d (queued calls must not run)", got, maxParallelToolCalls)
	}
}

func TestExecuteToolCallsKeepsRecordsWhenFinalDoneWriteFails(t *testing.T) {
	calls := testCalls(2)
	writeErr := errors.New("write failed")
	var doneCount atomic.Int32
	handlers := ReplyHandlers{
		OnToolCallDone: func(ToolCallRecord, time.Duration, error) error {
			if doneCount.Add(1) == int32(len(calls)) {
				return writeErr
			}
			return nil
		},
	}
	run := func(_ context.Context, tc StoredToolCall) (string, error) {
		return "ok " + tc.ID, nil
	}

	records, err := executeToolCalls(context.Background(), calls, run, handlers)
	if !errors.Is(err, writeErr) {
		t.Fatalf("executeToolCalls() error = %v, want %v", err, writeErr)
	}
	if len(records) != len(calls) {
		t.Fatalf("records = %d, want all %d completed calls", len(records), len(calls))
	}
	for i, call := range calls {
		if want := "ok " + call.ID; records[i].Result != want {
			t.Errorf("records[%d].Result = %q, want %q", i, records[i].Result, want)
		}
	}
}

func TestExecuteToolCallsHandlerErrorAborts(t *testing.T) {
	boom := errors.New("handler failed")
	var ran atomic.Int32
	run := func(_ context.Context, tc StoredToolCall) (string, error) {
		ran.Add(1)
		return tc.ID, nil
	}
	handlers := ReplyHandlers{
		OnToolCallStart: func(StoredToolCall) error {
			return boom
		},
	}

	records, err := executeToolCalls(context.Background(), testCalls(2), run, handlers)
	if !errors.Is(err, boom) {
		t.Fatalf("executeToolCalls() error = %v, want %v", err, boom)
	}
	if records != nil {
		t.Errorf("records = %v, want nil", records)
	}
	if ran.Load() != 0 {
		t.Errorf("ran %d tools, want 0 after a start-handler error", ran.Load())
	}
}

func TestExecuteToolCallsNormalizesLineEndings(t *testing.T) {
	run := func(context.Context, StoredToolCall) (string, error) {
		return "a\r\nb\rc\n", nil
	}

	records, err := executeToolCalls(context.Background(), testCalls(1), run, ReplyHandlers{})
	if err != nil {
		t.Fatalf("executeToolCalls() error = %v", err)
	}
	if want := "a\nb\nc\n"; records[0].Result != want {
		t.Errorf("result = %q, want %q", records[0].Result, want)
	}
}

func TestNormalizeLineEndings(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "lf unchanged", in: "a\nb", want: "a\nb"},
		{name: "crlf", in: "a\r\nb", want: "a\nb"},
		{name: "bare cr", in: "a\rb", want: "a\nb"},
		{name: "mixed", in: "a\r\n\rb\n", want: "a\n\nb\n"},
		{name: "empty", in: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeLineEndings(tt.in); got != tt.want {
				t.Errorf("normalizeLineEndings(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// fakeChatServer streams the same reply for every request. respond gets the
// 1-based request number and writes the SSE body.
func fakeChatServer(
	t *testing.T,
	respond func(w http.ResponseWriter, n int),
) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(requests.Add(1))
		w.Header().Set("Content-Type", "text/event-stream")
		respond(w, n)
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

// writeToolCallChunk streams a reply that calls one tool and carries text.
func writeToolCallChunk(w http.ResponseWriter, n int) {
	_, _ = fmt.Fprintf(
		w,
		`data: {"id":"chatcmpl-%d","object":"chat.completion.chunk","created":1,"model":"test","choices":[{"index":0,"delta":{"role":"assistant","content":"final","tool_calls":[{"index":0,"id":"call_%d","type":"function","function":{"name":"test_tool","arguments":"{}"}}]},"finish_reason":null}]}

`,
		n,
		n,
	)
	_, _ = fmt.Fprint(
		w,
		`data: {"id":"chatcmpl","object":"chat.completion.chunk","created":1,"model":"test","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

`,
	)
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}

// TestStreamReplyStopsAtToolCap proves a provider that keeps returning tool
// calls after the tools are dropped cannot extend the loop past the cap. The
// fake gives up after a few extra requests so a regression fails instead of
// hanging.
func TestStreamReplyStopsAtToolCap(t *testing.T) {
	srv, requests := fakeChatServer(t, func(w http.ResponseWriter, n int) {
		if n > maxToolRounds+5 {
			_, _ = fmt.Fprint(
				w,
				`data: {"id":"chatcmpl","object":"chat.completion.chunk","created":1,"model":"test","choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":null}]}

`,
			)
			_, _ = fmt.Fprint(
				w,
				`data: {"id":"chatcmpl","object":"chat.completion.chunk","created":1,"model":"test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

`,
			)
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		writeToolCallChunk(w, n)
	})

	client := openai.NewClient(
		option.WithAPIKey("test"),
		option.WithBaseURL(srv.URL),
		option.WithMaxRetries(0),
	)
	a := New(client, "test-model")

	rounds, err := a.StreamReply(context.Background(), nil, ReplyHandlers{})
	if err != nil {
		t.Fatalf("StreamReply() error = %v", err)
	}
	if got := requests.Load(); got > maxToolRounds+1 {
		t.Errorf("sent %d requests, want at most %d", got, maxToolRounds+1)
	}
	if len(rounds) != maxToolRounds+1 {
		t.Fatalf("rounds = %d, want %d", len(rounds), maxToolRounds+1)
	}
	last := rounds[len(rounds)-1]
	if len(last.ToolCalls) != 0 {
		t.Errorf("final round kept %d unexecuted tool calls, want none", len(last.ToolCalls))
	}
	if last.Content != "final" {
		t.Errorf("final round content = %q, want %q", last.Content, "final")
	}
}
