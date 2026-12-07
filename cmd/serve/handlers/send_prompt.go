package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Napam/chatwego/db/generated/sqlc"
	"github.com/Napam/chatwego/lib/agent"
	ds "github.com/Napam/chatwego/lib/datastar"
	"github.com/Napam/chatwego/web/pages"
	"github.com/google/uuid"
)

const maxTitleLen = 50

// sendPromptSignals is the subset of page signals the composer sends.
type sendPromptSignals struct {
	SessionID string `json:"sessionId"`
	Draft     string `json:"draft"`
}

func (h *Handlers) SendPrompt(w http.ResponseWriter, r *http.Request) {
	// ReadSignals must run before NewSSE: the SSE generator flushes the
	// response, and the request body is only readable until then.
	var signals sendPromptSignals
	if err := ds.ReadSignals(r, &signals); err != nil {
		h.logger.Error("Failed to read signals", slog.Any("error", err))
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	message := strings.TrimSpace(signals.Draft)
	if message == "" {
		http.Error(w, "Message required", http.StatusBadRequest)
		return
	}

	sessionID, isNewSession, err := h.resolveSession(
		r.Context(),
		signals.SessionID,
		message,
	)
	if err != nil {
		h.logger.Error("Failed to resolve session", slog.Any("error", err))
		http.Error(w, "Failed to create session", http.StatusInternalServerError)
		return
	}

	// Turns for one session run one at a time: a second prompt must not store
	// its user row, or load history, until the first turn's rounds are
	// persisted. The lock spans streaming and the final storeRounds.
	unlock := h.sessionLocks.lock(sessionID)
	defer unlock()

	if err := h.storeMessage(r.Context(), sessionID, "user", message); err != nil {
		h.logger.Error(
			"Failed to store user message",
			slog.String("session_id", sessionID),
			slog.Any("error", err),
		)
		if isNewSession {
			if deleteErr := h.queries.DeleteChatSession(r.Context(), sessionID); deleteErr != nil {
				h.logger.Debug(
					"Failed to delete new session after message insert failure",
					slog.String("session_id", sessionID),
					slog.Any("error", deleteErr),
				)
			}
		}
		http.Error(w, "Failed to send message", http.StatusInternalServerError)
		return
	}

	sse := ds.NewSSE(w, r)

	if isNewSession {
		if err := h.writeNewSessionPartials(r.Context(), sse, sessionID); err != nil {
			h.logger.Error("Failed to write new session partials", slog.Any("error", err))
			return
		}
	}

	// Clear the composer and hide the welcome placeholder.
	if err := sse.MarshalAndPatchSignals(map[string]any{
		"draft":       "",
		"hasMessages": true,
	}); err != nil {
		h.logger.Error("Failed to patch composer signals", slog.Any("error", err))
		return
	}

	if err := sse.PatchElementTempl(
		pages.ChatContainer(
			pages.MessageBubble{Message: message, ChatType: pages.ChatTypeQuestion},
		),
		ds.WithModeAppend(),
		ds.WithSelectorID(pages.ChatMessagesID),
	); err != nil {
		h.logger.Error("Failed to write user bubble partial", slog.Any("error", err))
		return
	}

	rounds, err := h.streamAssistantReply(r.Context(), sse, sessionID)
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			h.logger.Debug("Stream aborted by client", slog.String("session_id", sessionID))
		} else {
			h.logger.Error("Failed to stream agent reply", slog.Any("error", err))
		}
	}

	h.storeRounds(context.WithoutCancel(r.Context()), sessionID, rounds)
}

// resolveSession returns the session to use for this prompt. It creates a new
// one when sessionID is empty or unknown.
func (h *Handlers) resolveSession(
	ctx context.Context,
	sessionID, message string,
) (id string, isNew bool, err error) {
	if sessionID != "" {
		_, err := h.queries.GetSessionById(ctx, sessionID)
		switch {
		case err == nil:
			return sessionID, false, nil
		case !errors.Is(err, sql.ErrNoRows):
			return "", false, fmt.Errorf("get chat session: %w", err)
		}
	}

	id = uuid.New().String()
	if _, err := h.queries.CreateChatSession(ctx, sqlc.CreateChatSessionParams{
		ID:    id,
		Title: sql.NullString{String: truncateTitle(message), Valid: true},
	}); err != nil {
		return "", true, fmt.Errorf("create chat session: %w", err)
	}
	return id, true, nil
}

func (h *Handlers) storeMessage(ctx context.Context, sessionID, msgType, content string) error {
	if _, err := h.queries.CreateChatMessage(ctx, sqlc.CreateChatMessageParams{
		SessionID: sessionID,
		Type:      msgType,
		Content:   sql.NullString{String: content, Valid: true},
	}); err != nil {
		return fmt.Errorf("store %s message: %w", msgType, err)
	}
	return nil
}

// storeRounds persists each round as an assistant row plus one tool-result
// row per call, all in a single transaction so a partial write can't leave
// orphan tool results. Rounds with no content, reasoning, or tool calls are
// skipped rather than stored as empty messages.
func (h *Handlers) storeRounds(ctx context.Context, sessionID string, rounds []agent.Round) {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		h.logger.Error("Failed to begin message transaction", slog.Any("error", err))
		return
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			h.logger.Error("Failed to roll back message transaction", slog.Any("error", err))
		}
	}()

	queries := h.queries.WithTx(tx)
	for _, round := range rounds {
		if round.Content == "" && round.Reasoning == "" && len(round.ToolCalls) == 0 {
			continue
		}

		var toolCallsJSON sql.NullString
		if len(round.ToolCalls) > 0 {
			stored := make([]agent.StoredToolCall, len(round.ToolCalls))
			for i, toolCall := range round.ToolCalls {
				stored[i] = toolCall.StoredToolCall
			}
			data, err := json.Marshal(stored)
			if err != nil {
				h.logger.Error("Failed to marshal tool calls", slog.Any("error", err))
				return
			}
			toolCallsJSON = nullableString(string(data))
		}

		if _, err := queries.CreateChatMessage(ctx, sqlc.CreateChatMessageParams{
			SessionID: sessionID,
			Type:      "assistant",
			Content:   nullableString(round.Content),
			Reasoning: nullableString(round.Reasoning),
			ToolCalls: toolCallsJSON,
		}); err != nil {
			h.logger.Error("Failed to store assistant message", slog.Any("error", err))
			return
		}

		for _, toolCall := range round.ToolCalls {
			if _, err := queries.CreateChatMessage(ctx, sqlc.CreateChatMessageParams{
				SessionID:  sessionID,
				Type:       "tool",
				Content:    nullableString(toolCall.Result),
				ToolCallID: sql.NullString{String: toolCall.ID, Valid: true},
			}); err != nil {
				h.logger.Error("Failed to store tool message", slog.Any("error", err))
				return
			}
		}
	}

	if err := tx.Commit(); err != nil {
		h.logger.Error("Failed to commit message transaction", slog.Any("error", err))
	}
}

func nullableString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

// writeNewSessionPartials inserts the new sidebar row, the sessionId signal,
// and the URL replace, all of which apply only when a session is first created.
func (h *Handlers) writeNewSessionPartials(
	ctx context.Context,
	sse *ds.SSE,
	sessionID string,
) error {
	session, err := h.queries.GetSessionById(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("get new session: %w", err)
	}
	// Insert only the new row after "+ New". Morphing the whole list would
	// reset every row, discarding a rename draft open on another chat.
	if err := sse.PatchElementTempl(
		pages.SessionRow(sessionID, session, pages.SessionRowNormal, "", ""),
		ds.WithModeAfter(),
		ds.WithSelectorID(pages.NewSessionRowID),
	); err != nil {
		return fmt.Errorf("write new session row: %w", err)
	}
	if err := sse.MarshalAndPatchSignals(map[string]any{"sessionId": sessionID}); err != nil {
		return fmt.Errorf("write session-id signal: %w", err)
	}
	if err := sse.ReplaceURL(url.URL{Path: "/chats/" + sessionID}); err != nil {
		return fmt.Errorf("replace url: %w", err)
	}
	return nil
}

func (h *Handlers) streamAssistantReply(
	ctx context.Context,
	sse *ds.SSE,
	sessionID string,
) ([]agent.Round, error) {
	history, err := h.queries.GetMessagesBySession(ctx, sessionID)
	if err != nil {
		// Answering without history would drop the just-sent prompt from the
		// model's context, so fail instead of replying to nothing.
		return nil, fmt.Errorf("get message history: %w", err)
	}

	// Each round is persisted as its own row (see storeRounds), so it also
	// gets its own bubble here -- keeping live streaming and reload
	// consistent instead of merging every round into one bubble live but
	// splitting them on reload.
	var botBubbleID, reasoningID, toolCallsID string
	// started holds the current round's calls and their state, so a cancelled
	// stream or handler error can settle entries that never got a done patch.
	started := map[string]pages.ToolCallEntry{}

	patchToolStatus := func(entry pages.ToolCallEntry) error {
		return sse.PatchElementTempl(
			pages.ToolCallStatusView(entry),
			ds.WithModeOuter(),
			ds.WithSelectorID(pages.ToolCallStateID(entry.DOMID)),
		)
	}

	rounds, err := h.agent.StreamReply(ctx, history, agent.ReplyHandlers{
		OnRoundStart: func() error {
			botBubbleID = "bot-" + uuid.New().String()
			reasoningID = "think-" + uuid.New().String()
			toolCallsID = "tools-" + uuid.New().String()
			started = map[string]pages.ToolCallEntry{}
			return sse.PatchElementTempl(
				pages.ChatContainer(pages.MessageBubble{
					ChatType:    pages.ChatTypeAnswer,
					ID:          botBubbleID,
					ReasoningID: reasoningID,
					ToolCallsID: toolCallsID,
				}),
				ds.WithModeAppend(),
				ds.WithSelectorID(pages.ChatMessagesID),
			)
		},
		OnDelta: func(delta string) error {
			return ds.PatchTextAppend(sse, botBubbleID, delta)
		},
		OnReasoningDelta: func(delta string) error {
			return ds.PatchTextAppend(sse, reasoningID, delta)
		},
		OnToolCallStart: func(call agent.StoredToolCall) error {
			entry := pages.ToolCallEntry{
				Call:   call,
				DOMID:  newToolDOMID(),
				Status: pages.ToolCallRunning,
			}
			if err := sse.PatchElementTempl(
				pages.ToolCallEntryView(entry),
				ds.WithModeAppend(),
				ds.WithSelectorID(toolCallsID),
			); err != nil {
				return err
			}
			started[call.ID] = entry
			return nil
		},
		OnToolCallDone: func(
			call agent.ToolCallRecord,
			elapsed time.Duration,
			callErr error,
		) error {
			// Reuse the DOM id from the start patch. The model call id keys
			// the lookup within this round and stays out of the DOM.
			entry, ok := started[call.ID]
			if !ok {
				entry.DOMID = newToolDOMID()
			}
			entry.Call = call.StoredToolCall
			entry.Status = pages.ToolCallDone
			entry.Elapsed = elapsed
			entry.Result = call.Result
			if callErr != nil {
				entry.Status = pages.ToolCallFailed
			}
			started[call.ID] = entry
			if err := patchToolStatus(entry); err != nil {
				return err
			}
			return sse.PatchElementTempl(
				pages.ToolCallResultView(entry),
				ds.WithModeOuter(),
				ds.WithSelectorID(pages.ToolCallResultID(entry.DOMID)),
			)
		},
	})
	// A cancelled stream or handler error leaves running entries without a
	// done patch. Settle them before returning so no entry stays running.
	if err != nil {
		for _, entry := range started {
			if entry.Status != pages.ToolCallRunning {
				continue
			}
			entry.Status = pages.ToolCallStopped
			if patchErr := patchToolStatus(entry); patchErr != nil {
				h.logger.Debug(
					"Failed to settle stopped tool call",
					slog.String("session_id", sessionID),
					slog.String("tool_call_id", entry.Call.ID),
					slog.Any("error", patchErr),
				)
			}
		}
	}

	return rounds, err
}

// newToolDOMID gives each live tool view a selector-safe id. Provider call
// ids can repeat across rounds or contain selector punctuation, so they stay
// in the model history and persisted payload only.
func newToolDOMID() string {
	return "tool-" + uuid.NewString()
}

func truncateTitle(s string) string {
	count := utf8.RuneCountInString(s)
	if count <= maxTitleLen {
		return s
	}
	r := []rune(s)
	return string(r[:maxTitleLen]) + "..."
}
