package transcript

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"

	"github.com/resillm/resillm/internal/anthropic"
)

// Endpoint names recorded in transcripts
const (
	EndpointChatCompletions = "/v1/chat/completions"
	EndpointCompletions     = "/v1/completions"
	EndpointMessages        = "/v1/messages"
	EndpointCountTokens     = "/v1/messages/count_tokens"
)

// BuildResponse converts a captured response into the transcript "response"
// value. SSE streams are assembled into a final message; JSON is kept as-is.
// It also returns normalised usage (nil if absent) and the reported model.
func BuildResponse(endpoint, contentType string, body []byte) (json.RawMessage, *anthropic.Usage, string) {
	if strings.HasPrefix(strings.ToLower(contentType), "text/event-stream") {
		if strings.HasPrefix(endpoint, EndpointMessages) {
			return assembleAnthropicStream(body)
		}
		return assembleOpenAIStream(body)
	}

	usage, model := parseJSONUsage(body)
	return rawJSON(body), usage, model
}

func assembleAnthropicStream(body []byte) (json.RawMessage, *anthropic.Usage, string) {
	asm := anthropic.NewStreamAssembler()
	reader := anthropic.NewSSEReader(bytes.NewReader(body))
	for {
		ev, err := reader.Next()
		asm.Feed(ev)
		if err != nil {
			break
		}
	}
	usage := asm.Usage()
	return asm.Message(), &usage, asm.Model()
}

// openAIChunk is the subset of a chat.completion.chunk we assemble
type openAIChunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role      string `json:"role"`
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    *int   `json:"index"`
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
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
	Error json.RawMessage `json:"error"`
}

type openAIToolCall struct {
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIChoice struct {
	Index   int `json:"index"`
	Message struct {
		Role      string            `json:"role"`
		Content   string            `json:"content"`
		ToolCalls []*openAIToolCall `json:"tool_calls,omitempty"`
	} `json:"message"`
	FinishReason string `json:"finish_reason,omitempty"`

	content strings.Builder
}

func assembleOpenAIStream(body []byte) (json.RawMessage, *anthropic.Usage, string) {
	var (
		id, model string
		choices   = map[int]*openAIChoice{}
		usage     *anthropic.Usage
		errs      []json.RawMessage
	)

	reader := anthropic.NewSSEReader(bytes.NewReader(body))
	for {
		ev, err := reader.Next()
		data := bytes.TrimSpace(ev.Data)
		if len(data) > 0 && !bytes.Equal(data, []byte("[DONE]")) {
			var chunk openAIChunk
			if json.Unmarshal(data, &chunk) == nil {
				if chunk.ID != "" {
					id = chunk.ID
				}
				if chunk.Model != "" {
					model = chunk.Model
				}
				if chunk.Error != nil {
					errs = append(errs, chunk.Error)
				}
				if chunk.Usage != nil {
					usage = &anthropic.Usage{InputTokens: chunk.Usage.PromptTokens, OutputTokens: chunk.Usage.CompletionTokens}
				}
				for _, c := range chunk.Choices {
					ch, ok := choices[c.Index]
					if !ok {
						ch = &openAIChoice{Index: c.Index}
						ch.Message.Role = "assistant"
						choices[c.Index] = ch
					}
					if c.Delta.Role != "" {
						ch.Message.Role = c.Delta.Role
					}
					ch.content.WriteString(c.Delta.Content)
					if c.FinishReason != "" {
						ch.FinishReason = c.FinishReason
					}
					for _, tc := range c.Delta.ToolCalls {
						idx := len(ch.Message.ToolCalls)
						if tc.Index != nil {
							idx = *tc.Index
						}
						for len(ch.Message.ToolCalls) <= idx {
							ch.Message.ToolCalls = append(ch.Message.ToolCalls, &openAIToolCall{})
						}
						call := ch.Message.ToolCalls[idx]
						if tc.ID != "" {
							call.ID = tc.ID
						}
						if tc.Type != "" {
							call.Type = tc.Type
						}
						call.Function.Name += tc.Function.Name
						call.Function.Arguments += tc.Function.Arguments
					}
				}
			}
		}
		if err != nil {
			break // io.EOF or a truncated capture: keep what was assembled
		}
	}

	indexes := make([]int, 0, len(choices))
	for i := range choices {
		indexes = append(indexes, i)
	}
	sort.Ints(indexes)
	ordered := make([]*openAIChoice, 0, len(indexes))
	for _, i := range indexes {
		ch := choices[i]
		ch.Message.Content = ch.content.String()
		ordered = append(ordered, ch)
	}

	out := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"model":   model,
		"choices": ordered,
	}
	if usage != nil {
		out["usage"] = map[string]int{
			"prompt_tokens":     usage.InputTokens,
			"completion_tokens": usage.OutputTokens,
			"total_tokens":      usage.InputTokens + usage.OutputTokens,
		}
	}
	if len(errs) > 0 {
		out["error"] = errs[len(errs)-1]
	}
	b, err := json.Marshal(out)
	if err != nil {
		return json.RawMessage(`null`), usage, model
	}
	return b, usage, model
}

// parseJSONUsage reads usage from an Anthropic or OpenAI JSON response
func parseJSONUsage(body []byte) (*anthropic.Usage, string) {
	var payload struct {
		Model string `json:"model"`
		Usage *struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			PromptTokens             int `json:"prompt_tokens"`
			CompletionTokens         int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return nil, ""
	}
	if payload.Usage != nil {
		u := payload.Usage
		return &anthropic.Usage{
			InputTokens:              u.InputTokens + u.PromptTokens,
			OutputTokens:             u.OutputTokens + u.CompletionTokens,
			CacheCreationInputTokens: u.CacheCreationInputTokens,
			CacheReadInputTokens:     u.CacheReadInputTokens,
		}, payload.Model
	}
	return nil, payload.Model
}
