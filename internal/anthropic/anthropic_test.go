package anthropic

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func readAll(t *testing.T, stream string) []Event {
	t.Helper()
	r := NewSSEReader(strings.NewReader(stream))
	var events []Event
	for {
		ev, err := r.Next()
		if len(ev.Raw) > 0 {
			events = append(events, ev)
		}
		if errors.Is(err, io.EOF) {
			return events
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
	}
}

func TestSSEReader_PreservesBytes(t *testing.T) {
	tests := []struct {
		name       string
		stream     string
		wantEvents int
		wantTypes  []string
	}{
		{"lf", "event: a\ndata: {\"x\":1}\n\nevent: b\ndata: {}\n\n", 2, []string{"a", "b"}},
		{"crlf", "event: a\r\ndata: 1\r\n\r\n", 1, []string{"a"}},
		{"comment only", ": ping\n\nevent: a\ndata: 1\n\n", 2, []string{"", "a"}},
		{"multi-line data", "data: line1\ndata: line2\n\n", 1, []string{""}},
		{"trailing partial", "event: a\ndata: 1\n\nevent: b\ndata: 2", 2, []string{"a", "b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			events := readAll(t, tt.stream)
			if len(events) != tt.wantEvents {
				t.Fatalf("got %d events, want %d", len(events), tt.wantEvents)
			}
			var joined bytes.Buffer
			for i, ev := range events {
				joined.Write(ev.Raw)
				if ev.Type != tt.wantTypes[i] {
					t.Errorf("event %d type = %q, want %q", i, ev.Type, tt.wantTypes[i])
				}
			}
			if joined.String() != tt.stream {
				t.Errorf("raw bytes not preserved:\n got %q\nwant %q", joined.String(), tt.stream)
			}
		})
	}

	if ev := readAll(t, "data: line1\ndata: line2\n\n")[0]; string(ev.Data) != "line1\nline2" {
		t.Errorf("multi-line data = %q", ev.Data)
	}
}

func TestStreamAssembler(t *testing.T) {
	stream := strings.Join([]string{
		`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"m1","role":"assistant","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":10,"output_tokens":1,"cache_read_input_tokens":5}}}` + "\n\n",
		`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}` + "\n\n",
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}` + "\n\n",
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}` + "\n\n",
		`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}` + "\n\n",
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hel"}}` + "\n\n",
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"lo"}}` + "\n\n",
		`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"t1","name":"Read","input":{}}}` + "\n\n",
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}` + "\n\n",
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"a.go\"}"}}` + "\n\n",
		`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":42}}` + "\n\n",
		`event: message_stop` + "\n" + `data: {"type":"message_stop"}` + "\n\n",
	}, "")

	asm := NewStreamAssembler()
	for _, ev := range readAll(t, stream) {
		asm.Feed(ev)
	}

	if u := asm.Usage(); u.InputTokens != 10 || u.OutputTokens != 42 || u.CacheReadInputTokens != 5 {
		t.Errorf("usage = %+v", u)
	}
	if asm.Model() != "claude-opus-5-5" {
		t.Errorf("model = %q", asm.Model())
	}

	var msg struct {
		StopReason string           `json:"stop_reason"`
		Content    []map[string]any `json:"content"`
	}
	if err := json.Unmarshal(asm.Message(), &msg); err != nil {
		t.Fatal(err)
	}
	if msg.StopReason != "tool_use" || len(msg.Content) != 3 {
		t.Fatalf("message = %s", asm.Message())
	}
	if msg.Content[0]["thinking"] != "hmm" || msg.Content[0]["signature"] != "sig" {
		t.Errorf("thinking block = %v", msg.Content[0])
	}
	if msg.Content[1]["text"] != "Hello" {
		t.Errorf("text block = %v", msg.Content[1])
	}
	if input, _ := msg.Content[2]["input"].(map[string]any); input["path"] != "a.go" {
		t.Errorf("tool_use block = %v", msg.Content[2])
	}
}

func TestStreamAssembler_TruncatedToolInput(t *testing.T) {
	asm := NewStreamAssembler()
	asm.Feed(Event{Type: "content_block_start", Data: []byte(`{"index":0,"content_block":{"type":"tool_use","name":"Bash","input":{}}}`)})
	asm.Feed(Event{Type: "content_block_delta", Data: []byte(`{"index":0,"delta":{"type":"input_json_delta","partial_json":"{\"comm"}}`)})

	var msg struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal(asm.Message(), &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Content[0]["input_raw"] != `{"comm` {
		t.Errorf("truncated input not kept raw: %v", msg.Content[0])
	}
}

func TestParseUsage(t *testing.T) {
	model, u, ok := ParseUsage([]byte(`{"model":"m","usage":{"input_tokens":3,"output_tokens":4,"cache_creation_input_tokens":5}}`))
	if !ok || model != "m" || u.InputTokens != 3 || u.OutputTokens != 4 || u.CacheCreationInputTokens != 5 {
		t.Errorf("ParseUsage = %q %+v %v", model, u, ok)
	}
	if _, _, ok := ParseUsage([]byte(`{"input_tokens":3}`)); ok {
		t.Error("expected no usage for count_tokens body")
	}
}
