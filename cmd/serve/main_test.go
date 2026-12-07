package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMutationRoutesRequireDatastarRequestHeader(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	router := SetupRouter(logger, nil, nil)

	post := func(withHeader bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodPost,
			"/send-prompt",
			strings.NewReader(`{"draft":""}`),
		)
		req.Header.Set("Content-Type", "application/json")
		if withHeader {
			req.Header.Set("Datastar-Request", "true")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	if got := post(false).Code; got != http.StatusForbidden {
		t.Errorf("POST without Datastar-Request status = %d, want 403", got)
	}
	// An empty draft fails validation, which proves the request reached the
	// handler instead of being rejected by the header check.
	if got := post(true).Code; got != http.StatusBadRequest {
		t.Errorf("POST with Datastar-Request status = %d, want 400", got)
	}
}
