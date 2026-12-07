package handlers

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Napam/chatwego"
	"github.com/Napam/chatwego/db"
	"github.com/Napam/chatwego/db/generated/sqlc"
	"github.com/Napam/chatwego/lib/agent"
	ds "github.com/Napam/chatwego/lib/datastar"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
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

// newAgentWithServer points an agent at an in-process OpenAI-compatible
// server. respond gets the 1-based request number.
func newAgentWithServer(t *testing.T, respond func(w http.ResponseWriter, n int)) *agent.Agent {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		respond(w, int(requests.Add(1)))
	}))
	t.Cleanup(srv.Close)
	return agent.New(
		openai.NewClient(
			option.WithAPIKey("test"),
			option.WithBaseURL(srv.URL),
			option.WithMaxRetries(0),
		),
		"test-model",
	)
}

func writeTextReply(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(
		w,
		`data: {"id":"chatcmpl","object":"chat.completion.chunk","created":1,"model":"test","choices":[{"index":0,"delta":{"role":"assistant","content":%q},"finish_reason":null}]}

`,
		content,
	)
	_, _ = fmt.Fprint(
		w,
		`data: {"id":"chatcmpl","object":"chat.completion.chunk","created":1,"model":"test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

`,
	)
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	w.(http.Flusher).Flush()
}

func TestSendPromptMessageInsertFailureReturns500(t *testing.T) {
	// Every message insert fails, as if another tab deleted the session after
	// lookup.
	failInsert := func(t *testing.T, dbConn *sql.DB) {
		t.Helper()
		if _, err := dbConn.Exec(`
			CREATE TRIGGER fail_message_insert
			BEFORE INSERT ON chat_messages
			BEGIN
				SELECT RAISE(ABORT, 'insert blocked');
			END;
		`); err != nil {
			t.Fatal(err)
		}
	}
	send := func(t *testing.T, h *Handlers, sessionID string) {
		t.Helper()
		body := `{"sessionId":"` + sessionID + `","draft":"hello"}`
		req := httptest.NewRequest(http.MethodPost, "/send-prompt", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.SendPrompt(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf(
				"status = %d, want %d\nbody: %s",
				rec.Code,
				http.StatusInternalServerError,
				rec.Body.String(),
			)
		}
		if ct := rec.Header().Get("Content-Type"); strings.Contains(ct, "text/event-stream") {
			t.Errorf("opened SSE after a failed insert: content type %q", ct)
		}
		if strings.Contains(rec.Body.String(), "event:") {
			t.Errorf("wrote an SSE event after a failed insert:\n%s", rec.Body.String())
		}
	}
	newHandlers := func(t *testing.T) (*Handlers, *sql.DB) {
		t.Helper()
		h, dbConn := newTestHandlers(t)
		h.agent = newAgentWithServer(t, func(w http.ResponseWriter, _ int) {
			writeTextReply(w, "reply")
		})
		return h, dbConn
	}

	t.Run("existing session", func(t *testing.T) {
		h, dbConn := newHandlers(t)
		session := createTestSession(t, h)
		failInsert(t, dbConn)

		send(t, h, session.ID)
	})

	t.Run("new session is removed", func(t *testing.T) {
		h, dbConn := newHandlers(t)
		failInsert(t, dbConn)

		send(t, h, "")

		var count int
		if err := dbConn.QueryRow("SELECT COUNT(*) FROM chat_sessions").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Errorf("session rows = %d, want 0 after a failed first insert", count)
		}
	})
}

// TestSendPromptSerializesTurnsPerSession blocks the first reply and submits a
// second prompt for the same session. The second turn must not persist its
// user message, or load history, until the first turn's rounds are stored.
func TestSendPromptSerializesTurnsPerSession(t *testing.T) {
	h, _ := newTestHandlers(t)
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	h.agent = newAgentWithServer(t, func(w http.ResponseWriter, n int) {
		if n == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		writeTextReply(w, fmt.Sprintf("reply-%d", n))
	})
	session := createTestSession(t, h)

	send := func(draft string) {
		body := `{"sessionId":"` + session.ID + `","draft":"` + draft + `"}`
		req := httptest.NewRequest(http.MethodPost, "/send-prompt", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		h.SendPrompt(httptest.NewRecorder(), req)
	}

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		send("first")
	}()
	<-firstStarted

	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		send("second")
	}()

	// The second turn can't legitimately finish while the first reply is
	// still streaming. Pre-fix it does, and its rows land before the first
	// reply's.
	secondFinishedEarly := false
	select {
	case <-secondDone:
		secondFinishedEarly = true
	case <-time.After(250 * time.Millisecond):
	}

	close(releaseFirst)
	<-firstDone
	<-secondDone

	if secondFinishedEarly {
		t.Errorf("second turn finished before the first reply persisted")
	}

	messages, err := h.queries.GetMessagesBySession(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(messages))
	for i, m := range messages {
		got[i] = m.Type + ":" + m.Content.String
	}
	want := []string{
		"user:first",
		"assistant:reply-1",
		"user:second",
		"assistant:reply-2",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("persisted order = %v, want %v", got, want)
	}
}

func TestKeyedLocksSerializeSameKey(t *testing.T) {
	locks := newKeyedLocks()
	var active, overlaps atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := locks.lock("session")
			if active.Add(1) != 1 {
				overlaps.Add(1)
			}
			time.Sleep(time.Millisecond)
			active.Add(-1)
			unlock()
		}()
	}
	wg.Wait()
	if got := overlaps.Load(); got != 0 {
		t.Errorf("%d critical sections overlapped, want 0", got)
	}
}

func TestKeyedLocksReleaseRemovesEntry(t *testing.T) {
	locks := newKeyedLocks()
	for range 10 {
		unlock := locks.lock("session")
		unlock()
	}

	locks.mu.Lock()
	defer locks.mu.Unlock()
	if len(locks.locks) != 0 {
		t.Errorf("locks map has %d entries after release, want 0", len(locks.locks))
	}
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
