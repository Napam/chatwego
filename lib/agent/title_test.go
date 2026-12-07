package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestGenerateTitleOmitsTemperature(t *testing.T) {
	var requestBody map[string]json.RawMessage
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
				t.Errorf("decode title request: %v", err)
			}
			const response = `{"id":"chatcmpl-test","object":"chat.completion",` +
				`"created":0,"model":"test-model","choices":[{"index":0,` +
				`"message":{"role":"assistant","content":"A Test Title"},` +
				`"finish_reason":"stop"}]}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(response)),
				Request:    r,
			}, nil
		}),
	}

	a := New(openai.NewClient(
		option.WithAPIKey("test"),
		option.WithHTTPClient(httpClient),
	), "test-model")

	title, err := a.GenerateTitle(context.Background(), "hello")
	if err != nil {
		t.Fatalf("GenerateTitle() error = %v", err)
	}
	if title != "A Test Title" {
		t.Errorf("GenerateTitle() = %q, want %q", title, "A Test Title")
	}

	if _, ok := requestBody["temperature"]; ok {
		t.Errorf("title request must omit temperature: %s", requestBody["temperature"])
	}

	var maxTokens int64
	if raw, ok := requestBody["max_completion_tokens"]; ok {
		if err := json.Unmarshal(raw, &maxTokens); err != nil {
			t.Fatalf("decode max_completion_tokens: %v", err)
		}
	}
	if maxTokens < 256 {
		t.Errorf("max_completion_tokens = %d, want room for reasoning tokens", maxTokens)
	}
}
