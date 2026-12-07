package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

const (
	// titlePrompt asks for the shape the sidebar needs: a short label, not a
	// summary. The instruction is repeated in the negative so models that
	// wrap titles in quotes or add a period still come back clean.
	titlePrompt = "Write a title for this chat from the user's message. " +
		"Reply with only the title: 3 to 6 words, no quotes, no punctuation, " +
		"no trailing period."

	// titleMaxTokens leaves room for reasoning tokens as well as a few words
	// plus any stray preamble. Reasoning models spend hidden tokens from the
	// same budget, so a small cap can leave no visible output at all.
	titleMaxTokens = 512

	// maxTitleRunes matches the fallback title cap so generated and
	// fallback titles fit the same sidebar row.
	maxTitleRunes = 60
)

// GenerateTitle asks the model for a short title for the first user message.
// It uses the same client and model as replies; callers treat an error as
// "keep the fallback title" rather than failing the reply.
func (a *Agent) GenerateTitle(ctx context.Context, userMessage string) (string, error) {
	completion, err := a.client.Chat.Completions.New(
		ctx,
		openai.ChatCompletionNewParams{
			Model: openai.ChatModel(a.model),
			Messages: []openai.ChatCompletionMessageParamUnion{
				openai.SystemMessage(titlePrompt),
				openai.UserMessage(userMessage),
			},
			// No temperature override: reasoning models such as OpenAI o3
			// reject a custom value and would fail every title request.
			MaxCompletionTokens: openai.Int(titleMaxTokens),
		},
		// Some compatible servers treat a missing stream flag as streaming.
		// Ask for the one-shot JSON response explicitly.
		option.WithJSONSet("stream", false),
	)
	if err != nil {
		return "", fmt.Errorf("generate title: %w", err)
	}
	if len(completion.Choices) == 0 {
		return "", errors.New("generate title: no choices")
	}

	title := cleanTitle(completion.Choices[0].Message.Content)
	if title == "" {
		return "", errors.New("generate title: empty response")
	}
	return title, nil
}

// cleanTitle collapses whitespace, removes wrapping quotes and trailing
// punctuation, and caps the length so the result can't overflow the sidebar.
func cleanTitle(raw string) string {
	title := strings.Join(strings.Fields(raw), " ")
	title = strings.TrimSpace(strings.Trim(title, "\"'`“”‘’"))
	title = strings.TrimSpace(strings.TrimPrefix(title, "Title:"))
	title = strings.TrimSpace(strings.Trim(title, "\"'`“”‘’"))
	title = strings.TrimRight(title, ".,;:!?-–—")
	title = strings.TrimSpace(title)

	if utf8.RuneCountInString(title) > maxTitleRunes {
		title = string([]rune(title)[:maxTitleRunes])
		title = strings.TrimSpace(strings.TrimRight(title, ".,;:!?-–—"))
	}
	return title
}
