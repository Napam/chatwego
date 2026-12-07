package pages

import (
	"bytes"
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/Napam/chatwego/db/generated/sqlc"
	"github.com/Napam/chatwego/lib/agent"
)

// The composer must not clear its draft before the server confirms the store;
// the server patches draft to "" after a successful insert, so a failed
// request keeps the text in the textarea.
func TestComposerDoesNotClearDraftOnSubmit(t *testing.T) {
	var buf bytes.Buffer
	if err := RootPage("", nil, nil).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	if strings.Contains(got, "$draft = ''") {
		t.Error("composer clears the draft optimistically instead of waiting for the server")
	}
	if !strings.Contains(got, "@post('/send-prompt'") {
		t.Error("composer submit no longer posts to /send-prompt")
	}
}

func TestStoredToolCallsUsesSafeDOMIDs(t *testing.T) {
	const calls = `[{"id":"call.same/1","name":"a","arguments":"{}"},` +
		`{"id":"call.same/1","name":"b","arguments":"{}"}]`
	msg := sqlc.ChatMessage{
		ID:        7,
		ToolCalls: sql.NullString{String: calls, Valid: true},
	}

	entries := storedToolCalls(msg, map[string]string{})
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].DOMID != "tool-7-0" || entries[1].DOMID != "tool-7-1" {
		t.Errorf("DOMIDs = %q, %q, want tool-7-0 and tool-7-1", entries[0].DOMID, entries[1].DOMID)
	}
	if strings.Contains(entries[0].DOMID, "call.same") {
		t.Errorf("DOMID %q contains the model call id", entries[0].DOMID)
	}
	if ToolCallStateID(entries[0].DOMID) == ToolCallStateID(entries[1].DOMID) {
		t.Errorf("reused model call ids produced the same state target")
	}
}

func TestToolCallViewsUseDOMID(t *testing.T) {
	entry := ToolCallEntry{
		Call:   agent.StoredToolCall{ID: "call.1", Name: "test"},
		DOMID:  "tool-abc",
		Status: ToolCallRunning,
	}

	var status bytes.Buffer
	if err := ToolCallStatusView(entry).Render(context.Background(), &status); err != nil {
		t.Fatal(err)
	}
	if got := status.String(); !strings.Contains(got, `id="tool-state-tool-abc"`) {
		t.Errorf("status view does not target the DOMID:\n%s", got)
	} else if strings.Contains(got, "call.1") {
		t.Errorf("status view leaked the model call id:\n%s", got)
	}

	var result bytes.Buffer
	if err := ToolCallResultView(entry).Render(context.Background(), &result); err != nil {
		t.Fatal(err)
	}
	if got := result.String(); !strings.Contains(got, `id="tool-result-tool-abc"`) {
		t.Errorf("result view does not target the DOMID:\n%s", got)
	}

	var view bytes.Buffer
	if err := ToolCallEntryView(entry).Render(context.Background(), &view); err != nil {
		t.Fatal(err)
	}
	if got := view.String(); !strings.Contains(got, `id="tool-abc"`) {
		t.Errorf("entry view does not use the DOMID:\n%s", got)
	}
}
