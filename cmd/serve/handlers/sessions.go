package handlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Napam/chatwego/db/generated/sqlc"
	ds "github.com/Napam/chatwego/lib/datastar"
	"github.com/Napam/chatwego/web/pages"
	"github.com/go-chi/chi/v5"
)

const pageTitleID = "page-title"

// Title provenance stored in chat_sessions.metadata. An empty value means the
// title is still the prompt fallback; either other value means a person or the
// model already chose it, so auto-titling must leave it alone.
const (
	titleSourceUser      = "user"
	titleSourceGenerated = "generated"
)

type sessionSignals struct {
	SessionID string `json:"sessionId"`
}

// RenameSession updates a session's title and patches its sidebar row. The
// rename form posts urlencoded fields: the title input and the page's open
// session. An empty title re-renders the edit row with an inline error instead
// of failing the request, so the draft stays open. Renaming the open session
// also updates the top-bar title.
func (h *Handlers) RenameSession(w http.ResponseWriter, r *http.Request) {
	// Parse the form before NewSSE: the SSE generator flushes the response,
	// and the request body is only readable until then.
	if err := r.ParseForm(); err != nil {
		h.logger.Error("Failed to parse rename form", slog.Any("error", err))
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	sessionID := chi.URLParam(r, "sessionID")
	openSessionID := r.FormValue("sessionId")
	title := truncateTitle(strings.TrimSpace(r.FormValue("title")))

	session, err := h.queries.GetSessionById(r.Context(), sessionID)
	if err != nil {
		h.writeSessionLoadError(w, err)
		return
	}

	if title == "" {
		sse := ds.NewSSE(w, r)
		if err := h.patchSessionRow(
			sse,
			openSessionID,
			session,
			pages.SessionRowEdit,
			"",
			"Title required",
		); err != nil {
			h.logger.Error("Failed to patch session row", slog.Any("error", err))
		}
		return
	}

	// The title update is a compare-and-set on the visible title, the row
	// revision, and the title provenance. A concurrent auto title cannot
	// overwrite a manual rename, even when the manual title equals the
	// fallback text, because the rename records "user" provenance. Retry once
	// when another update won the race, so the rename still lands.
	renamed := false
	for attempt := 0; attempt < 2; attempt++ {
		rows, err := h.queries.UpdateChatSessionTitle(
			r.Context(),
			sqlc.UpdateChatSessionTitleParams{
				ID:           sessionID,
				Title:        sql.NullString{String: title, Valid: true},
				Metadata:     sql.NullString{String: titleSourceUser, Valid: true},
				OldTitle:     sql.NullString{String: session.Title.String, Valid: true},
				OldUpdatedAt: session.UpdatedAt,
				OldMetadata:  sql.NullString{String: session.Metadata.String, Valid: true},
			},
		)
		if err != nil {
			h.logger.Error("Failed to rename session", slog.Any("error", err))
			http.Error(w, "Failed to rename session", http.StatusInternalServerError)
			return
		}
		if rows > 0 {
			renamed = true
			break
		}
		fresh, loadErr := h.queries.GetSessionById(r.Context(), sessionID)
		if errors.Is(loadErr, sql.ErrNoRows) {
			break
		}
		if loadErr != nil {
			h.logger.Error("Failed to reload session for rename", slog.Any("error", loadErr))
			http.Error(w, "Failed to rename session", http.StatusInternalServerError)
			return
		}
		session = fresh
	}

	if !renamed {
		fresh, loadErr := h.queries.GetSessionById(r.Context(), sessionID)
		if errors.Is(loadErr, sql.ErrNoRows) {
			// Another tab deleted the chat while this rename was in flight.
			// Remove its sidebar row instead of leaving a ghost behind.
			sse := ds.NewSSE(w, r)
			if err := sse.RemoveElementByID(pages.SessionRowID(sessionID)); err != nil {
				h.logger.Error("Failed to remove deleted session row", slog.Any("error", err))
			}
			return
		}
		if loadErr != nil {
			h.writeSessionLoadError(w, loadErr)
			return
		}
		// The row still exists, so the conflict outlived the retry. Keep the
		// draft open and let the user try again.
		sse := ds.NewSSE(w, r)
		if err := h.patchSessionRow(
			sse,
			openSessionID,
			fresh,
			pages.SessionRowEdit,
			title,
			"Could not rename; try again",
		); err != nil {
			h.logger.Error("Failed to patch session row", slog.Any("error", err))
		}
		return
	}

	// Only the title changed, so patch the loaded row rather than reloading.
	session.Title = sql.NullString{String: title, Valid: true}
	session.Metadata = sql.NullString{String: titleSourceUser, Valid: true}

	sse := ds.NewSSE(w, r)
	if err := h.patchSessionRow(
		sse,
		openSessionID,
		session,
		pages.SessionRowNormal,
		"",
		"",
	); err != nil {
		h.logger.Error("Failed to patch session row", slog.Any("error", err))
		return
	}
	if openSessionID == sessionID {
		if err := h.patchPageTitle(sse, title); err != nil {
			h.logger.Error("Failed to patch page title", slog.Any("error", err))
		}
	}
}

// titleGenerationTimeout bounds the title request so a slow model cannot keep
// the request open indefinitely.
const titleGenerationTimeout = 15 * time.Second

// TitleSession generates a title from the session's first user message and
// patches the sidebar title in place. The page calls it after the reply stream
// ends, so it never holds the chat stream open. A failure or a title the user
// already replaced leaves the current title alone and answers with a no-op
// patch.
func (h *Handlers) TitleSession(w http.ResponseWriter, r *http.Request) {
	// ReadSignals must run before NewSSE: the SSE generator flushes the
	// response, and the request body is only readable until then.
	var signals sessionSignals
	if err := ds.ReadSignals(r, &signals); err != nil {
		h.logger.Error("Failed to read signals", slog.Any("error", err))
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	sessionID := chi.URLParam(r, "sessionID")

	session, err := h.queries.GetSessionById(r.Context(), sessionID)
	if err != nil {
		h.writeSessionLoadError(w, err)
		return
	}

	firstMessage, err := h.queries.GetFirstUserMessage(r.Context(), sessionID)
	if err != nil {
		h.logger.Debug(
			"Failed to load first user message",
			slog.String("session_id", sessionID),
			slog.Any("error", err),
		)
		h.writeTitleNoop(w, r)
		return
	}

	fallback := truncateTitle(firstMessage.String)
	// A title the user or the model already chose has provenance recorded in
	// metadata. An empty provenance is the only state auto-titling may change,
	// even when the visible title still matches the fallback text.
	if firstMessage.String == "" ||
		session.Metadata.String != "" ||
		session.Title.String != fallback {
		h.writeTitleNoop(w, r)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), titleGenerationTimeout)
	defer cancel()
	title, err := h.agent.GenerateTitle(ctx, firstMessage.String)
	if err != nil {
		h.logger.Debug(
			"Failed to generate session title",
			slog.String("session_id", sessionID),
			slog.Any("error", err),
		)
		h.writeTitleNoop(w, r)
		return
	}

	// Generated titles can run to 60 runes; keep them under the sidebar cap.
	title = truncateTitle(title)
	if title == "" {
		h.writeTitleNoop(w, r)
		return
	}

	rows, err := h.queries.UpdateChatSessionTitle(ctx, sqlc.UpdateChatSessionTitleParams{
		ID:           sessionID,
		Title:        sql.NullString{String: title, Valid: true},
		Metadata:     sql.NullString{String: titleSourceGenerated, Valid: true},
		OldTitle:     sql.NullString{String: fallback, Valid: true},
		OldUpdatedAt: session.UpdatedAt,
		OldMetadata:  sql.NullString{String: session.Metadata.String, Valid: true},
	})
	if err != nil {
		h.logger.Error("Failed to store generated title", slog.Any("error", err))
		h.writeTitleNoop(w, r)
		return
	}
	if rows == 0 {
		// The user renamed the session or another reply changed it while the
		// title was being generated.
		h.writeTitleNoop(w, r)
		return
	}

	session.Title = sql.NullString{String: title, Valid: true}
	session.Metadata = sql.NullString{String: titleSourceGenerated, Valid: true}

	sse := ds.NewSSE(w, r)
	if err := h.patchSessionTitle(sse, signals.SessionID, session); err != nil {
		h.logger.Error("Failed to patch session title", slog.Any("error", err))
		return
	}
	if signals.SessionID == sessionID {
		if err := h.patchPageTitle(sse, title); err != nil {
			h.logger.Error("Failed to patch page title", slog.Any("error", err))
		}
	}
}

// writeTitleNoop answers a title request that has nothing to patch with an
// empty signals event, so the stream still opens and closes cleanly.
func (h *Handlers) writeTitleNoop(w http.ResponseWriter, r *http.Request) {
	sse := ds.NewSSE(w, r)
	if err := sse.MarshalAndPatchSignals(map[string]any{}); err != nil {
		h.logger.Debug("Failed to write title no-op patch", slog.Any("error", err))
	}
}

// EditSessionRow swaps a row into its rename form.
func (h *Handlers) EditSessionRow(w http.ResponseWriter, r *http.Request) {
	h.renderSessionRow(w, r, pages.SessionRowEdit)
}

// ConfirmDeleteSession swaps a row into its delete confirmation.
func (h *Handlers) ConfirmDeleteSession(w http.ResponseWriter, r *http.Request) {
	h.renderSessionRow(w, r, pages.SessionRowConfirmDelete)
}

// ShowSessionRow restores a row to its normal state, cancelling an open edit
// or delete confirmation.
func (h *Handlers) ShowSessionRow(w http.ResponseWriter, r *http.Request) {
	h.renderSessionRow(w, r, pages.SessionRowNormal)
}

// DeleteSession removes a session; its messages go with it through the
// foreign-key cascade. Deleting the open session sends the client to a new
// chat.
func (h *Handlers) DeleteSession(w http.ResponseWriter, r *http.Request) {
	var signals sessionSignals
	if err := ds.ReadSignals(r, &signals); err != nil {
		h.logger.Error("Failed to read signals", slog.Any("error", err))
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	sessionID := chi.URLParam(r, "sessionID")
	isOpen := signals.SessionID == sessionID

	if err := h.queries.DeleteChatSession(r.Context(), sessionID); err != nil {
		h.logger.Error("Failed to delete session", slog.Any("error", err))
		http.Error(w, "Failed to delete session", http.StatusInternalServerError)
		return
	}

	sse := ds.NewSSE(w, r)
	if err := sse.RemoveElementByID(pages.SessionRowID(sessionID)); err != nil {
		h.logger.Error("Failed to remove session row", slog.Any("error", err))
		return
	}
	if isOpen {
		if err := sse.Redirect("/"); err != nil {
			h.logger.Error("Failed to redirect after delete", slog.Any("error", err))
		}
	}
}

// renderSessionRow loads the requested session and patches its row into the
// given state. It reads the page's open session from the sessionId signal so
// the row keeps its active styling.
func (h *Handlers) renderSessionRow(
	w http.ResponseWriter,
	r *http.Request,
	state pages.SessionRowState,
) {
	var signals sessionSignals
	if err := ds.ReadSignals(r, &signals); err != nil {
		h.logger.Error("Failed to read signals", slog.Any("error", err))
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	session, err := h.queries.GetSessionById(r.Context(), chi.URLParam(r, "sessionID"))
	if err != nil {
		h.writeSessionLoadError(w, err)
		return
	}

	draft := ""
	if state == pages.SessionRowEdit {
		draft = session.Title.String
	}

	sse := ds.NewSSE(w, r)
	if err := h.patchSessionRow(sse, signals.SessionID, session, state, draft, ""); err != nil {
		h.logger.Error("Failed to patch session row", slog.Any("error", err))
	}
}

// patchSessionRow outer-patches one row by id. Replacing the <li> is what
// makes the server the only owner of the row's state; draft and errMsg apply
// only to the edit state.
func (h *Handlers) patchSessionRow(
	sse *ds.SSE,
	currentSessionID string,
	session sqlc.ChatSession,
	state pages.SessionRowState,
	draft string,
	errMsg string,
) error {
	if err := sse.PatchElementTempl(
		pages.SessionRow(currentSessionID, session, state, draft, errMsg),
		ds.WithModeOuter(),
		ds.WithSelectorID(pages.SessionRowID(session.ID)),
	); err != nil {
		return fmt.Errorf("write session row: %w", err)
	}
	return nil
}

// writeSessionLoadError maps a failed session load to a response.
func (h *Handlers) writeSessionLoadError(w http.ResponseWriter, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "Session not found", http.StatusNotFound)
		return
	}
	h.logger.Error("Failed to get session", slog.Any("error", err))
	http.Error(w, "Failed to load session", http.StatusInternalServerError)
}

// patchSessionTitle replaces one row's title node in place. Patching the title
// instead of the whole row leaves an open rename form or delete confirmation
// untouched. The title can come from the model, so the templ output is escaped.
func (h *Handlers) patchSessionTitle(
	sse *ds.SSE,
	currentSessionID string,
	session sqlc.ChatSession,
) error {
	if err := sse.PatchElementTempl(
		pages.SessionRowTitle(currentSessionID, session),
		ds.WithModeOuter(),
		ds.WithSelectorID(pages.SessionRowTitleID(session.ID)),
	); err != nil {
		return fmt.Errorf("write session title: %w", err)
	}
	return nil
}

// patchPageTitle replaces the top-bar title text. The title can come from
// the model, so it is escaped before being embedded in the patch.
func (h *Handlers) patchPageTitle(sse *ds.SSE, title string) error {
	if err := sse.PatchElements(
		fmt.Sprintf(
			`<span id="%s" class="block truncate">%s</span>`,
			pageTitleID,
			html.EscapeString(title),
		),
		ds.WithModeOuter(),
		ds.WithSelectorID(pageTitleID),
	); err != nil {
		return fmt.Errorf("write page title: %w", err)
	}
	return nil
}
