package insightsummarizer

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	domainmodel "tokamak/core/internal/domain/model"
)

// dialect is the wire shape a provider speaks. Two are enough for the routed
// catalog today: OpenAI chat completions for OpenAI-compatible providers
// (custom, jan, openai, openrouter, … — this is also how the Jan Router serves
// Claude, GPT/Codex and Gemini models), and Anthropic Messages for providers
// of kind `anthropic`, whose native route (and Claude Pool) only understands
// that shape. The Responses API is not spoken: no catalog provider needs it
// for a one-shot, non-streaming text answer.
type dialect struct {
	kind    string
	path    string
	request func(model, system, user string) ([]byte, error)
	parse   func(raw []byte, status int) (string, error)
}

var (
	dialectOpenAI = dialect{
		kind: "openai",
		path: "/chat/completions",
		request: func(model, system, user string) ([]byte, error) {
			return json.Marshal(newChatRequest(model, system, user))
		},
		parse: parseChatResponse,
	}
	dialectAnthropic = dialect{
		kind: "anthropic",
		path: "/messages",
		request: func(model, system, user string) ([]byte, error) {
			return json.Marshal(anthropicRequest{Model: model, MaxTokens: summaryMaxTokens, Temperature: summaryTemperature, System: system, Messages: []anthropicMessage{{Role: "user", Content: user}}})
		},
		parse: parseAnthropicResponse,
	}
)

func dialectFor(provider *domainmodel.Provider) dialect {
	if provider != nil && provider.Kind == domainmodel.ProviderAnthropic {
		return dialectAnthropic
	}
	return dialectOpenAI
}

// Anthropic Messages shapes — only the fields a one-shot text answer needs.
type anthropicRequest struct {
	Model       string             `json:"model"`
	MaxTokens   int                `json:"max_tokens"`
	Temperature float64            `json:"temperature"`
	System      string             `json:"system,omitempty"`
	Messages    []anthropicMessage `json:"messages"`
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type anthropicResponse struct {
	Type    string `json:"type"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// parseAnthropicResponse reads a Messages API body and returns the joined
// text blocks, turning the error envelope or an empty answer into an error.
func parseAnthropicResponse(raw []byte, status int) (string, error) {
	var out anthropicResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		if status >= 300 {
			return "", fmt.Errorf("summary model answered HTTP %d", status)
		}
		return "", fmt.Errorf("summary model answered non-JSON: %w", err)
	}
	if status >= 300 || out.Type == "error" {
		msg := ""
		if out.Error != nil {
			msg = ": " + strings.TrimSpace(out.Error.Type+" "+out.Error.Message)
		}
		return "", fmt.Errorf("summary model answered HTTP %d%s", status, msg)
	}
	var b strings.Builder
	for _, block := range out.Content {
		if block.Type == "text" {
			b.WriteString(block.Text)
		}
	}
	if strings.TrimSpace(b.String()) == "" {
		return "", errors.New("summary model returned no content")
	}
	return b.String(), nil
}
