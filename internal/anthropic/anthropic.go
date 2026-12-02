// Package anthropic contains the small subset of the Anthropic Messages API
// wire format that resillm needs for its byte-for-byte passthrough: SSE event
// framing, usage extraction and assembly of a streamed message.
package anthropic

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// Usage is the token usage reported by the Messages API.
// InputTokens excludes cache writes and cache reads, which are billed separately.
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
}

// merge overlays non-zero fields from other (message_delta usage is cumulative).
func (u *Usage) merge(other Usage) {
	if other.InputTokens > 0 {
		u.InputTokens = other.InputTokens
	}
	if other.OutputTokens > 0 {
		u.OutputTokens = other.OutputTokens
	}
	if other.CacheCreationInputTokens > 0 {
		u.CacheCreationInputTokens = other.CacheCreationInputTokens
	}
	if other.CacheReadInputTokens > 0 {
		u.CacheReadInputTokens = other.CacheReadInputTokens
	}
}

// ErrorResponse is the Anthropic error body: {"type":"error","error":{...}}
type ErrorResponse struct {
	Type  string      `json:"type"`
	Error ErrorDetail `json:"error"`
}

// ErrorDetail contains the Anthropic error type and message
type ErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// NewError builds an Anthropic-shaped error body
func NewError(errType, message string) ErrorResponse {
	return ErrorResponse{Type: "error", Error: ErrorDetail{Type: errType, Message: message}}
}

// Event is one server-sent event.
type Event struct {
	Type string // value of the "event:" field (may be empty)
	Data []byte // joined "data:" lines
	Raw  []byte // the exact bytes of the event, including the terminating blank line
}

// SSEReader splits a server-sent event stream into events without altering bytes.
type SSEReader struct {
	r *bufio.Reader
}

// NewSSEReader creates a reader over an SSE stream
func NewSSEReader(r io.Reader) *SSEReader {
	return &SSEReader{r: bufio.NewReaderSize(r, 64*1024)}
}

// Next returns the next event. At the end of the stream it returns any partial
// trailing event together with io.EOF; callers should process ev.Raw if non-empty.
func (s *SSEReader) Next() (Event, error) {
	var ev Event
	var raw bytes.Buffer
	var data [][]byte

	for {
		line, err := s.r.ReadBytes('\n')
		raw.Write(line)

		trimmed := bytes.TrimRight(line, "\r\n")
		switch {
		case len(line) > 0 && len(trimmed) == 0:
			// Blank line terminates the event (skip leading blank lines)
			if len(data) > 0 || ev.Type != "" || raw.Len() > len(line) {
				ev.Raw = raw.Bytes()
				ev.Data = bytes.Join(data, []byte("\n"))
				return ev, nil
			}
		case bytes.HasPrefix(trimmed, []byte("event:")):
			ev.Type = strings.TrimSpace(string(trimmed[len("event:"):]))
		case bytes.HasPrefix(trimmed, []byte("data:")):
			d := trimmed[len("data:"):]
			if len(d) > 0 && d[0] == ' ' {
				d = d[1:]
			}
			data = append(data, append([]byte(nil), d...))
		}

		if err != nil {
			ev.Raw = raw.Bytes()
			ev.Data = bytes.Join(data, []byte("\n"))
			return ev, err
		}
	}
}

// StreamAssembler rebuilds the final Message from Messages API stream events
// and tracks cumulative usage.
type StreamAssembler struct {
	message map[string]any
	blocks  []*blockState
	usage   Usage
	model   string
	errBody json.RawMessage
}

type blockState struct {
	block     map[string]any
	text      strings.Builder
	inputJSON strings.Builder
	thinking  strings.Builder
	signature strings.Builder
	citations []any
}

// NewStreamAssembler creates an empty assembler
func NewStreamAssembler() *StreamAssembler {
	return &StreamAssembler{}
}

// Feed processes one event. Unknown or malformed events are ignored.
func (a *StreamAssembler) Feed(ev Event) {
	if len(ev.Data) == 0 {
		return
	}
	evType := ev.Type
	if evType == "" {
		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(ev.Data, &probe) != nil {
			return
		}
		evType = probe.Type
	}

	switch evType {
	case "message_start":
		var payload struct {
			Message map[string]any `json:"message"`
		}
		if json.Unmarshal(ev.Data, &payload) != nil || payload.Message == nil {
			return
		}
		a.message = payload.Message
		if m, ok := payload.Message["model"].(string); ok {
			a.model = m
		}
		var u struct {
			Message struct {
				Usage Usage `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(ev.Data, &u) == nil {
			a.usage.merge(u.Message.Usage)
		}

	case "content_block_start":
		var payload struct {
			Index        int            `json:"index"`
			ContentBlock map[string]any `json:"content_block"`
		}
		if json.Unmarshal(ev.Data, &payload) != nil {
			return
		}
		a.block(payload.Index).block = payload.ContentBlock

	case "content_block_delta":
		var payload struct {
			Index int `json:"index"`
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				Citation    any    `json:"citation"`
			} `json:"delta"`
		}
		if json.Unmarshal(ev.Data, &payload) != nil {
			return
		}
		b := a.block(payload.Index)
		switch payload.Delta.Type {
		case "text_delta":
			b.text.WriteString(payload.Delta.Text)
		case "input_json_delta":
			b.inputJSON.WriteString(payload.Delta.PartialJSON)
		case "thinking_delta":
			b.thinking.WriteString(payload.Delta.Thinking)
		case "signature_delta":
			b.signature.WriteString(payload.Delta.Signature)
		case "citations_delta":
			if payload.Delta.Citation != nil {
				b.citations = append(b.citations, payload.Delta.Citation)
			}
		}

	case "message_delta":
		var payload struct {
			Delta map[string]any `json:"delta"`
			Usage Usage          `json:"usage"`
		}
		if json.Unmarshal(ev.Data, &payload) != nil {
			return
		}
		if a.message == nil {
			a.message = map[string]any{}
		}
		for k, v := range payload.Delta {
			a.message[k] = v
		}
		a.usage.merge(payload.Usage)

	case "error":
		a.errBody = append(json.RawMessage(nil), ev.Data...)
	}
}

func (a *StreamAssembler) block(index int) *blockState {
	if index < 0 {
		index = 0
	}
	for len(a.blocks) <= index {
		a.blocks = append(a.blocks, &blockState{})
	}
	return a.blocks[index]
}

// Usage returns the cumulative usage seen so far
func (a *StreamAssembler) Usage() Usage {
	return a.usage
}

// Model returns the model reported in message_start
func (a *StreamAssembler) Model() string {
	return a.model
}

// Message returns the assembled message as JSON: text deltas are concatenated,
// tool_use input_json_delta fragments are joined and parsed, thinking and
// signature deltas are concatenated, and usage is the final cumulative usage.
func (a *StreamAssembler) Message() json.RawMessage {
	msg := map[string]any{}
	for k, v := range a.message {
		msg[k] = v
	}

	content := make([]any, 0, len(a.blocks))
	for _, b := range a.blocks {
		block := map[string]any{}
		for k, v := range b.block {
			block[k] = v
		}
		if b.text.Len() > 0 {
			prefix, _ := block["text"].(string)
			block["text"] = prefix + b.text.String()
		}
		if b.inputJSON.Len() > 0 {
			var input any
			if err := json.Unmarshal([]byte(b.inputJSON.String()), &input); err == nil {
				block["input"] = input
			} else {
				block["input_raw"] = b.inputJSON.String()
			}
		}
		if b.thinking.Len() > 0 {
			prefix, _ := block["thinking"].(string)
			block["thinking"] = prefix + b.thinking.String()
		}
		if b.signature.Len() > 0 {
			block["signature"] = b.signature.String()
		}
		if len(b.citations) > 0 {
			existing, _ := block["citations"].([]any)
			block["citations"] = append(existing, b.citations...)
		}
		content = append(content, block)
	}
	msg["content"] = content
	msg["usage"] = a.usage
	if a.errBody != nil {
		msg["error"] = a.errBody
	}

	out, err := json.Marshal(msg)
	if err != nil {
		return json.RawMessage(`null`)
	}
	return out
}

// ParseUsage extracts model and usage from a non-streaming Messages API body
func ParseUsage(body []byte) (string, Usage, bool) {
	var payload struct {
		Model string `json:"model"`
		Usage *Usage `json:"usage"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.Usage == nil {
		return payload.Model, Usage{}, false
	}
	return payload.Model, *payload.Usage, true
}
