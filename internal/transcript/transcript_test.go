package transcript

import (
	"github.com/resillm/resillm/internal/anthropic"

	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSanitizeSession(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"SPC-03", "SPC-03"},
		{"alice.smith_2", "alice.smith_2"},
		{"../../etc/passwd", "_.._etc_passwd"},
		{"..", "default"},
		{"a/b\\c", "a_b_c"},
		{"  spaced name  ", "spaced_name"},
		{"", "default"},
		{"émoji✓", "_moji_"},
		{strings.Repeat("x", 100), strings.Repeat("x", 64)},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got := SanitizeSession(tt.in)
			if got != tt.want {
				t.Errorf("SanitizeSession(%q) = %q, want %q", tt.in, got, tt.want)
			}
			if strings.ContainsAny(got, `/\`) || strings.HasPrefix(got, ".") {
				t.Errorf("unsafe result %q", got)
			}
		})
	}
}

func TestResolveSession(t *testing.T) {
	if got := ResolveSession("SPC-03", "cfg"); got != "SPC-03" {
		t.Errorf("header should win, got %q", got)
	}
	if got := ResolveSession("", "cfg"); got != "cfg" {
		t.Errorf("config default, got %q", got)
	}
	if got := ResolveSession("", ""); got != "default" {
		t.Errorf("fallback, got %q", got)
	}
}

func TestWriter_ConcurrentWholeLines(t *testing.T) {
	dir := t.TempDir()
	w, err := NewWriter(dir, nil)
	if err != nil {
		t.Fatal(err)
	}

	big := strings.Repeat("y", 64*1024) // large lines make torn writes visible
	const n = 100
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w.Submit(Pending{
				Timestamp:           time.Now(),
				RequestID:           fmt.Sprintf("req-%d", i),
				Session:             "s",
				Endpoint:            EndpointMessages,
				Status:              200,
				RequestBody:         []byte(fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":%q}]}`, big)),
				ResponseBody:        []byte(`{"content":[{"type":"text","text":"ok"}]}`),
				ResponseContentType: "application/json",
			})
		}(i)
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w.Submit(Pending{RequestID: "after-close"}) // must not panic

	data, err := os.ReadFile(filepath.Join(dir, "s.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	entries, skipped := ParseEntries(data)
	if skipped != 0 || len(entries) != n {
		t.Fatalf("entries=%d skipped=%d, want %d/0", len(entries), skipped, n)
	}
	if info, _ := os.Stat(filepath.Join(dir, "s.jsonl")); info.Mode().Perm() != 0o600 {
		t.Errorf("transcript perms = %v, want 0600", info.Mode().Perm())
	}
}

func TestWriter_RedactsSecrets(t *testing.T) {
	dir := t.TempDir()
	w, err := NewWriter(dir, []string{"configured-secret-1234", ""})
	if err != nil {
		t.Fatal(err)
	}
	w.Submit(Pending{
		Session:      "s",
		Endpoint:     EndpointChatCompletions,
		RequestBody:  []byte(`{"messages":[{"role":"user","content":"configured-secret-1234 sk-abcdefghijklmnopqrstuvwxyz sk-ant-api03-xyz_ABC-123"}]}`),
		ResponseBody: []byte(`{}`),
	})
	_ = w.Close()

	data, _ := os.ReadFile(filepath.Join(dir, "s.jsonl"))
	for _, s := range []string{"configured-secret-1234", "sk-abcdefghij", "sk-ant-api03"} {
		if bytes.Contains(data, []byte(s)) {
			t.Errorf("secret %q leaked: %s", s, data)
		}
	}
	if !json.Valid(bytes.TrimSpace(data)) {
		t.Errorf("redacted line is not valid JSON")
	}
}

func TestBuildResponse_OpenAIStream(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"Hel"}}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"ci"}}]}}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"lo","tool_calls":[{"index":0,"function":{"arguments":"ty\":\"SF\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	raw, usage, model := BuildResponse(EndpointChatCompletions, "text/event-stream", []byte(stream))
	if model != "gpt-4o" || usage == nil || usage.InputTokens != 7 || usage.OutputTokens != 3 {
		t.Errorf("model/usage = %q %+v", model, usage)
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	c := resp.Choices[0]
	if c.Message.Content != "Hello" || c.FinishReason != "tool_calls" {
		t.Errorf("choice = %+v", c)
	}
	if len(c.Message.ToolCalls) != 1 || c.Message.ToolCalls[0].Function.Arguments != `{"city":"SF"}` {
		t.Errorf("tool calls = %+v", c.Message.ToolCalls)
	}
}

func TestBuildResponse_NonJSONBody(t *testing.T) {
	raw, usage, _ := BuildResponse(EndpointCompletions, "text/plain", []byte("upstream exploded"))
	if string(raw) != `"upstream exploded"` || usage != nil {
		t.Errorf("got %s %+v", raw, usage)
	}
}

func writeSession(t *testing.T, dir string, entries []Entry) {
	t.Helper()
	var buf bytes.Buffer
	for _, e := range entries {
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	buf.WriteString("not json\n")
	if err := os.WriteFile(filepath.Join(dir, "SPC-03.jsonl"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestExport_Markdown(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	writeSession(t, dir, []Entry{
		{
			Timestamp: ts, RequestID: "r1", Session: "SPC-03", Endpoint: EndpointMessages, Model: "claude-opus-5-5",
			Status: 200, LatencyMs: 1200, CostUSD: 0.0125, Usage: usage(1000, 200, 0, 5000),
			Request:  json.RawMessage(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>ctx</system-reminder>"},{"type":"text","text":"Fix the failing test"}]}]}`),
			Response: json.RawMessage(`{"content":[{"type":"thinking","thinking":"abc"},{"type":"text","text":"I'll run the tests."},{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}`),
		},
		{
			Timestamp: ts.Add(time.Second), RequestID: "r2", Endpoint: EndpointCountTokens, Model: "claude-opus-5-5", Status: 200,
			Request: json.RawMessage(`{}`), Response: json.RawMessage(`{"input_tokens":5}`),
		},
		{
			Timestamp: ts.Add(2 * time.Second), RequestID: "r3", Endpoint: EndpointMessages, Model: "claude-opus-5-5",
			Status: 200, LatencyMs: 800, CostUSD: 0.0075, Retries: 1, Usage: usage(1500, 100, 0, 0),
			Request:  json.RawMessage(`{"messages":[{"role":"user","content":"x"},{"role":"assistant","content":"y"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":"FAIL: TestFoo","is_error":true}]}]}`),
			Response: json.RawMessage(`{"content":[{"type":"text","text":"Found it."}]}`),
		},
		{
			Timestamp: ts.Add(3 * time.Second), RequestID: "r4", Endpoint: EndpointMessages, Model: "claude-opus-5-5", Status: 429,
			Request:  json.RawMessage(`{"messages":[{"role":"user","content":"again"}]}`),
			Response: json.RawMessage(`{"type":"error","error":{"type":"rate_limit_error","message":"resillm: Hourly budget exceeded"}}`),
		},
	})

	var out bytes.Buffer
	if err := Export(&out, dir, "SPC-03", "md"); err != nil {
		t.Fatal(err)
	}
	md := out.String()
	for _, want := range []string{
		"# Transcript: SPC-03",
		"**Requests:** 4 (/v1/messages: 3, /v1/messages/count_tokens: 1)",
		"**Tokens:** 2500 input, 300 output, 0 cache write, 5000 cache read",
		"**Total cost:** $0.0200",
		"**Tool calls:** Bash: 1",
		"**Errors:** 1, **retries:** 1",
		"**Malformed lines skipped:** 1",
		"## Turn 1",
		"> Fix the failing test",
		"_[system reminder omitted]_",
		"_[thinking: 3 chars]_",
		"**Tool call** `Bash`: `{\"command\":\"go test ./...\"}`",
		"**Tool result (error)** `toolu_9`",
		"FAIL: TestFoo",
		"Found it.",
		"**Error (HTTP 429):** rate_limit_error: resillm: Hourly budget exceeded",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q\n---\n%s", want, md)
		}
	}
	if !strings.Contains(md, "## Turn 3") || strings.Contains(md, "## Turn 4") {
		t.Errorf("count_tokens should not be a turn (expected exactly 3 turns)\n%s", md)
	}
	if strings.Contains(md, "<system-reminder>") {
		t.Errorf("system reminder text leaked into md")
	}
}

func TestExport_JSONLAndErrors(t *testing.T) {
	dir := t.TempDir()
	writeSession(t, dir, []Entry{{RequestID: "r1", Endpoint: EndpointMessages, Request: json.RawMessage(`{}`), Response: json.RawMessage(`{}`)}})

	var out bytes.Buffer
	if err := Export(&out, dir, "SPC-03", "jsonl"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "SPC-03.jsonl"))
	if !bytes.Equal(out.Bytes(), raw) {
		t.Errorf("jsonl export should be the raw file")
	}

	if err := Export(&out, dir, "nope", "md"); !errors.Is(err, ErrNoSession) {
		t.Errorf("missing session err = %v", err)
	}
	if err := Export(&out, dir, "SPC-03", "pdf"); err == nil {
		t.Error("expected unknown format error")
	}
	// Path traversal in --session is sanitised, not followed
	if err := Export(&out, dir, "../SPC-03", "jsonl"); !errors.Is(err, ErrNoSession) {
		t.Errorf("traversal err = %v", err)
	}
}

func usage(in, out, cw, cr int) *anthropicUsage {
	return &anthropicUsage{InputTokens: in, OutputTokens: out, CacheCreationInputTokens: cw, CacheReadInputTokens: cr}
}

type anthropicUsage = anthropic.Usage
