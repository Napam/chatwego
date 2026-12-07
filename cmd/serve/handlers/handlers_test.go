package handlers

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Napam/chatwego"
	"github.com/Napam/chatwego/db"
	"github.com/Napam/chatwego/db/generated/sqlc"
	ds "github.com/Napam/chatwego/lib/datastar"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

func newTestHandlers(t *testing.T) (*Handlers, *sql.DB) {
	t.Helper()
	dbConn, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "test.db")+
		"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbConn.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := db.RunMigrations(
		context.Background(),
		chatwego.MigrationsFS,
		dbConn,
		logger,
	); err != nil {
		t.Fatal(err)
	}
	return New(logger, dbConn, sqlc.New(dbConn), nil), dbConn
}

func createTestSession(t *testing.T, h *Handlers) sqlc.ChatSession {
	t.Helper()
	session, err := h.queries.CreateChatSession(context.Background(), sqlc.CreateChatSessionParams{
		ID:    uuid.NewString(),
		Title: sql.NullString{String: "Fallback title", Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func requestWithSessionID(r *http.Request, sessionID string) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("sessionID", sessionID)
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
}

func TestRenameSessionHandlesDeletedRow(t *testing.T) {
	h, dbConn := newTestHandlers(t)
	session := createTestSession(t, h)

	// Simulate another tab deleting the row between the handler's load and
	// its compare-and-set update: the update matches nothing.
	if _, err := dbConn.Exec(`
		CREATE TRIGGER delete_session_before_update
		BEFORE UPDATE ON chat_sessions
		BEGIN
			DELETE FROM chat_sessions WHERE id = OLD.id;
		END;
	`); err != nil {
		t.Fatal(err)
	}

	form := url.Values{"sessionId": {session.ID}, "title": {"Renamed"}}
	req := httptest.NewRequest(
		http.MethodPost,
		"/chats/"+session.ID+"/rename",
		strings.NewReader(form.Encode()),
	)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = requestWithSessionID(req, session.ID)
	rec := httptest.NewRecorder()

	h.RenameSession(rec, req)

	body := rec.Body.String()
	if strings.Contains(body, "Renamed") {
		t.Errorf("rename reported success for a deleted session:\n%s", body)
	}
	if !strings.Contains(body, "mode remove") {
		t.Errorf("deleted session row was not removed:\n%s", body)
	}
}

func TestTitleCASRespectsManualProvenance(t *testing.T) {
	h, _ := newTestHandlers(t)
	session := createTestSession(t, h)
	ctx := context.Background()

	// Saving the prefilled fallback title unchanged still marks the title as
	// user-owned.
	rows, err := h.queries.UpdateChatSessionTitle(ctx, sqlc.UpdateChatSessionTitleParams{
		ID:           session.ID,
		Title:        session.Title,
		Metadata:     sql.NullString{String: titleSourceUser, Valid: true},
		OldTitle:     sql.NullString{String: session.Title.String, Valid: true},
		OldUpdatedAt: session.UpdatedAt,
		OldMetadata:  sql.NullString{String: session.Metadata.String, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("manual rename rows = %d, want 1", rows)
	}

	// An auto title still holding the state read before that rename must not
	// match, even though the visible title is unchanged.
	rows, err = h.queries.UpdateChatSessionTitle(ctx, sqlc.UpdateChatSessionTitleParams{
		ID:           session.ID,
		Title:        sql.NullString{String: "Generated Title", Valid: true},
		Metadata:     sql.NullString{String: titleSourceGenerated, Valid: true},
		OldTitle:     sql.NullString{String: session.Title.String, Valid: true},
		OldUpdatedAt: session.UpdatedAt,
		OldMetadata:  sql.NullString{String: session.Metadata.String, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("auto title rows = %d, want 0 for a manually saved title", rows)
	}

	stored, err := h.queries.GetSessionById(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Title.String != session.Title.String {
		t.Errorf("title = %q, want unchanged %q", stored.Title.String, session.Title.String)
	}
}

func TestTitleCASChecksUpdatedAt(t *testing.T) {
	h, _ := newTestHandlers(t)
	session := createTestSession(t, h)
	ctx := context.Background()

	if _, err := h.db.ExecContext(
		ctx,
		"UPDATE chat_sessions SET updated_at = '2999-01-01 00:00:00' WHERE id = ?",
		session.ID,
	); err != nil {
		t.Fatal(err)
	}

	rows, err := h.queries.UpdateChatSessionTitle(ctx, sqlc.UpdateChatSessionTitleParams{
		ID:           session.ID,
		Title:        sql.NullString{String: "Generated Title", Valid: true},
		Metadata:     sql.NullString{String: titleSourceGenerated, Valid: true},
		OldTitle:     sql.NullString{String: session.Title.String, Valid: true},
		OldUpdatedAt: session.UpdatedAt,
		OldMetadata:  sql.NullString{String: session.Metadata.String, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("rows = %d, want 0 when updated_at changed", rows)
	}
}

func TestNewToolDOMIDIsGenerated(t *testing.T) {
	first, second := newToolDOMID(), newToolDOMID()
	if first == second {
		t.Errorf("DOMIDs are not unique: %q", first)
	}
	for _, id := range []string{first, second} {
		if !strings.HasPrefix(id, "tool-") {
			t.Errorf("DOMID %q does not start with tool-", id)
		}
		for _, r := range id {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				t.Errorf("DOMID %q contains selector punctuation %q", id, r)
			}
		}
	}
}

func TestWriteNewSessionPartialsInsertsRowAfterNew(t *testing.T) {
	h, _ := newTestHandlers(t)
	session := createTestSession(t, h)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/send-prompt", nil)
	sse := ds.NewSSE(rec, req)
	if err := h.writeNewSessionPartials(context.Background(), sse, session.ID); err != nil {
		t.Fatal(err)
	}

	body := rec.Body.String()
	if strings.Contains(body, "selector #session-list") {
		t.Errorf("new session morphed the whole sidebar list:\n%s", body)
	}
	if !strings.Contains(body, "selector #new-session-row") {
		t.Errorf("new session row was not inserted after the + New row:\n%s", body)
	}
	if !strings.Contains(body, "mode after") {
		t.Errorf("new session row did not use after mode:\n%s", body)
	}
}
