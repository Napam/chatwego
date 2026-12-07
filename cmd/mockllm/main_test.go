package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type streamChunk struct {
	Choices []struct {
		Delta struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

func testClient() *http.Client {
	return &http.Client{Timeout: 10 * time.Second}
}

type toolCallChunk struct {
	Choices []struct {
		Delta struct {
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// streamedToolCalls collects tool call ids and arguments from an SSE body.
func streamedToolCalls(
	t *testing.T,
	body string,
) (ids map[int]string, args map[int]string, finished bool) {
	t.Helper()
	ids = make(map[int]string)
	args = make(map[int]string)
	for _, line := range strings.Split(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var chunk toolCallChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("invalid chunk %q: %v", data, err)
		}
		for _, choice := range chunk.Choices {
			if choice.FinishReason == "tool_calls" {
				finished = true
			}
			for _, call := range choice.Delta.ToolCalls {
				if call.ID != "" {
					ids[call.Index] = call.ID
				}
				args[call.Index] += call.Function.Arguments
			}
		}
	}
	return ids, args, finished
}

func TestStreamsReasoningContentAndDone(t *testing.T) {
	srv := httptest.NewServer(handler(time.Millisecond))
	defer srv.Close()

	resp, err := testClient().Post(
		srv.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(`{"stream":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type = %q, want text/event-stream", ct)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	var content, reasoning strings.Builder
	var done, finished, sawRole bool
	for _, line := range strings.Split(string(body), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			done = true
			continue
		}
		var chunk streamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("invalid chunk %q: %v", data, err)
		}
		for _, choice := range chunk.Choices {
			if choice.Delta.Role == "assistant" {
				sawRole = true
			}
			content.WriteString(choice.Delta.Content)
			reasoning.WriteString(choice.Delta.ReasoningContent)
			if choice.FinishReason == "stop" {
				finished = true
			}
		}
	}

	if !done {
		t.Error("stream has no [DONE]")
	}
	if !finished {
		t.Error("stream has no finish_reason stop")
	}
	if !sawRole {
		t.Error("stream has no initial assistant role delta")
	}
	if !strings.Contains(reasoning.String(), "Checking the request") {
		t.Errorf("reasoning = %q, want the canned trace", reasoning.String())
	}
	if !strings.Contains(content.String(), "Hello from the mock model!") {
		t.Errorf("content = %q, want the canned reply", content.String())
	}
	// Newlines must survive streaming, otherwise markdown lists and fences
	// collapse into a single paragraph.
	if !strings.Contains(content.String(), "\n\n- streaming works") {
		t.Errorf("content = %q, want preserved newlines", content.String())
	}
}

func TestStreamsToolCallForMocktoolPrompt(t *testing.T) {
	srv := httptest.NewServer(handler(time.Millisecond))
	defer srv.Close()

	body := `{"stream":true,"messages":[{"role":"user","content":"use MOCKTOOL"}]}`
	resp, err := testClient().Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, want := range []string{
		`"tool_calls"`,
		`"get_current_time"`,
		`"finish_reason":"tool_calls"`,
		"data: [DONE]",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("tool response does not contain %q", want)
		}
	}
}

func TestStreamsParallelToolCallsForParallelPrompt(t *testing.T) {
	srv := httptest.NewServer(handler(time.Millisecond))
	defer srv.Close()

	body := `{"stream":true,"messages":[` +
		`{"role":"user","content":"use MOCKTOOL_PARALLEL"}]}`
	resp, err := testClient().Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	ids, args, finished := streamedToolCalls(t, string(data))
	if !finished {
		t.Error("parallel tool stream has no finish_reason tool_calls")
	}
	if len(ids) != 3 {
		t.Fatalf("got %d tool call ids, want 3: %v", len(ids), ids)
	}

	seen := make(map[string]bool, len(ids))
	for i := range ids {
		if seen[ids[i]] {
			t.Errorf("duplicate tool call id %q", ids[i])
		}
		seen[ids[i]] = true
	}
	for i, want := range []string{`"1+1"`, `"2*3"`, `"(3+4)*2"`} {
		if !strings.Contains(args[i], want) {
			t.Errorf("arguments for call %d = %q, want %q", i, args[i], want)
		}
	}
}

func TestParallelFollowUpAfterToolResultsStreamsText(t *testing.T) {
	srv := httptest.NewServer(handler(time.Millisecond))
	defer srv.Close()

	body := `{"stream":true,"messages":[` +
		`{"role":"user","content":"use MOCKTOOL_PARALLEL"},` +
		`{"role":"tool","content":"2"},` +
		`{"role":"tool","content":"6"},` +
		`{"role":"tool","content":"14"}]}`
	resp, err := testClient().Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if strings.Contains(got, `"tool_calls"`) {
		t.Errorf("follow-up response still calls tools: %s", got)
	}
	if !strings.Contains(got, `"content":"Hello `) {
		t.Errorf("follow-up response has no text content: %s", got)
	}
}

func TestFollowUpAfterToolResultStreamsText(t *testing.T) {
	srv := httptest.NewServer(handler(time.Millisecond))
	defer srv.Close()

	body := `{"stream":true,"messages":[` +
		`{"role":"user","content":"use MOCKTOOL"},` +
		`{"role":"tool","content":"2026-01-01T00:00:00Z"}]}`
	resp, err := testClient().Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if strings.Contains(got, `"tool_calls"`) {
		t.Errorf("follow-up response still calls tools: %s", got)
	}
	if !strings.Contains(got, `"content":"Hello `) {
		t.Errorf("follow-up response has no text content: %s", got)
	}
}

func TestNonStreamingCompletion(t *testing.T) {
	srv := httptest.NewServer(handler(time.Millisecond))
	defer srv.Close()

	resp, err := testClient().Post(
		srv.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(`{"stream":false}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type = %q, want application/json", ct)
	}
	var completion struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&completion); err != nil {
		t.Fatal(err)
	}
	if len(completion.Choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(completion.Choices))
	}
	if !strings.Contains(completion.Choices[0].Message.Content, "Hello from the mock model!") {
		t.Errorf("content = %q, want the canned reply", completion.Choices[0].Message.Content)
	}
}

func TestNonStreamingTitleRequestReturnsShortTitle(t *testing.T) {
	srv := httptest.NewServer(handler(time.Millisecond))
	defer srv.Close()

	body := `{"stream":false,"messages":[` +
		`{"role":"system","content":"Write a title for this chat from the user's message."},` +
		`{"role":"user","content":"hello"}]}`
	resp, err := testClient().Post(
		srv.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(body),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	var completion struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&completion); err != nil {
		t.Fatal(err)
	}
	if len(completion.Choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(completion.Choices))
	}
	if got := completion.Choices[0].Message.Content; got != titleText {
		t.Errorf("content = %q, want %q", got, titleText)
	}
}

func TestRejectsUnknownPaths(t *testing.T) {
	srv := httptest.NewServer(handler(time.Millisecond))
	defer srv.Close()

	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/v1/embeddings"},
		{http.MethodGet, "/v1/embeddings"},
	} {
		req, err := http.NewRequest(tc.method, srv.URL+tc.path, strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := testClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}
}
