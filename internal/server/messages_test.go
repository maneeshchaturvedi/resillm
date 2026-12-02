package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resillm/resillm/internal/config"
	"github.com/resillm/resillm/internal/transcript"
	openai "github.com/sashabaranov/go-openai"
)

const (
	testConfiguredKey = "sk-ant-api03-CONFIGUREDKEY000000000000000000"
	testClientKey     = "sk-ant-api03-CLIENTKEY00000000000000000000000"
)

const testMessagesBody = `{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"Hello"}],  "metadata":{"user_id":"u1"}}`

const testMessageResponse = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Hi there"}],"stop_reason":"end_turn","usage":{"input_tokens":1000,"output_tokens":500,"cache_creation_input_tokens":400,"cache_read_input_tokens":2000}}`

// Expected cost for testMessageResponse at claude-sonnet-4-6 ($3/$15 per 1M):
// 1000*3 + 500*15 + 400*3*1.25 + 2000*3*0.1 = 3000 + 7500 + 1500 + 600 = 12600 / 1e6
const testMessageCost = 0.0126

// testStreamEvents is a Messages API stream with a text block and a tool_use block
var testStreamEvents = []string{
	"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_s\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-6\",\"content\":[],\"usage\":{\"input_tokens\":1000,\"output_tokens\":1,\"cache_creation_input_tokens\":400,\"cache_read_input_tokens\":2000}}}\n\n",
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
	"event: ping\ndata: {\"type\":\"ping\"}\n\n",
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Let me \"}}\n\n",
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"check.\"}}\n\n",
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"Bash\",\"input\":{}}}\n\n",
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\": \\\"ls\"}}\n\n",
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\" -la\\\"}\"}}\n\n",
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
	"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":500}}\n\n",
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
}

// fakeAnthropic is a configurable fake upstream
type fakeAnthropic struct {
	t       *testing.T
	calls   atomic.Int32
	mu      sync.Mutex
	headers []http.Header
	bodies  [][]byte
	handler func(w http.ResponseWriter, r *http.Request, call int)
}

func newFakeAnthropic(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, call int)) (*fakeAnthropic, *httptest.Server) {
	f := &fakeAnthropic{t: t, handler: handler}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.headers = append(f.headers, r.Header.Clone())
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		call := int(f.calls.Add(1))
		f.handler(w, r, call)
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeAnthropic) lastHeader() http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.headers[len(f.headers)-1]
}

func (f *fakeAnthropic) lastBody() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[len(f.bodies)-1]
}

// newMessagesTestServer builds a full Server (real routes and middleware)
// pointed at the fake upstream, with transcripts enabled.
func newMessagesTestServer(t *testing.T, upstreamURL string, mutate func(*config.Config)) (*Server, *httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: testConfiguredKey, BaseURL: upstreamURL + "/v1"},
		},
		Models: map[string]config.ModelConfig{},
		Resilience: config.ResilienceConfig{
			Retry: config.RetryConfig{
				MaxAttempts:       3,
				InitialBackoff:    time.Millisecond,
				MaxBackoff:        5 * time.Millisecond,
				BackoffMultiplier: 2,
				RetryableErrors:   []int{429, 500, 502, 503, 504},
			},
			CircuitBreaker: config.CircuitBreakerConfig{
				FailureThreshold: 3,
				SuccessThreshold: 1,
				Timeout:          time.Minute,
			},
			Timeout: config.TimeoutConfig{Connect: time.Second, Request: 5 * time.Second},
		},
		Budget: config.BudgetConfig{
			Enabled:          true,
			MaxCostPerHour:   100,
			MaxCostPerDay:    1000,
			AlertThreshold:   0.8,
			ActionOnExceeded: "reject",
		},
		Transcripts: config.TranscriptsConfig{Enabled: true, Dir: dir, DefaultSession: "default"},
	}
	if mutate != nil {
		mutate(cfg)
	}

	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(s.httpServer.Handler)
	t.Cleanup(func() {
		ts.Close()
		s.closeTranscripts()
	})
	return s, ts, dir
}

func postMessages(t *testing.T, url, body string, header map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	return resp
}

// finish waits for in-flight handlers (the client can see the last byte before
// the handler returns) and flushes the transcript queue.
func finish(s *Server, ts *httptest.Server) {
	ts.Close()
	s.closeTranscripts()
}

// readTranscript finishes the server and parses the session file
func readTranscript(t *testing.T, s *Server, ts *httptest.Server, dir, session string) []transcript.Entry {
	t.Helper()
	finish(s, ts)
	data, err := os.ReadFile(filepath.Join(dir, session+".jsonl"))
	if err != nil {
		t.Fatalf("reading transcript: %v", err)
	}
	entries, skipped := transcript.ParseEntries(data)
	if skipped != 0 {
		t.Fatalf("transcript has %d malformed lines", skipped)
	}
	return entries
}

func writeStream(w http.ResponseWriter, events []string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher := w.(http.Flusher)
	for _, ev := range events {
		_, _ = io.WriteString(w, ev)
		flusher.Flush()
	}
}

func TestMessages_NonStreamingPassthrough(t *testing.T) {
	fake, upstream := newFakeAnthropic(t, func(w http.ResponseWriter, r *http.Request, call int) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", "req_upstream_1")
		w.Header().Set("Anthropic-Ratelimit-Requests-Remaining", "99")
		_, _ = io.WriteString(w, testMessageResponse)
	})
	s, ts, dir := newMessagesTestServer(t, upstream.URL, nil)

	resp := postMessages(t, ts.URL, testMessagesBody, map[string]string{
		"anthropic-beta": "prompt-caching-2024-07-31,interleaved-thinking-2025-05-14",
		"x-api-key":      testClientKey,
		"Authorization":  "Bearer placeholder",
		"X-Request-ID":   "req-test-1",
		"X-Custom-Thing": "should-not-forward",
	})
	defer func() { _ = resp.Body.Close() }()

	gotBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, gotBody)
	}
	if string(gotBody) != testMessageResponse {
		t.Errorf("response body altered:\n got %s\nwant %s", gotBody, testMessageResponse)
	}
	if !bytes.Equal(fake.lastBody(), []byte(testMessagesBody)) {
		t.Errorf("request body not byte-for-byte:\n got %s\nwant %s", fake.lastBody(), testMessagesBody)
	}

	h := fake.lastHeader()
	if got := h.Get("X-Api-Key"); got != testConfiguredKey {
		t.Errorf("upstream x-api-key = %q, want configured key", got)
	}
	if got := h.Get("Authorization"); got != "" {
		t.Errorf("client Authorization forwarded: %q", got)
	}
	if got := h.Get("Anthropic-Version"); got != "2023-06-01" {
		t.Errorf("anthropic-version = %q", got)
	}
	if got := h.Get("Anthropic-Beta"); got != "prompt-caching-2024-07-31,interleaved-thinking-2025-05-14" {
		t.Errorf("anthropic-beta = %q", got)
	}
	if got := h.Get("X-Custom-Thing"); got != "" {
		t.Errorf("unexpected header forwarded: %q", got)
	}
	if resp.Header.Get("X-Request-ID") != "req-test-1" {
		t.Errorf("X-Request-ID = %q", resp.Header.Get("X-Request-ID"))
	}
	if resp.Header.Get("Request-Id") != "req_upstream_1" {
		t.Errorf("upstream request-id not relayed")
	}
	if resp.Header.Get("Anthropic-Ratelimit-Requests-Remaining") != "99" {
		t.Errorf("anthropic-* headers not relayed")
	}

	entries := readTranscript(t, s, ts, dir, "default")

	// Cost accounting from usage
	if spent := s.budget.Status().HourlySpent; math.Abs(spent-testMessageCost) > 1e-9 {
		t.Errorf("budget spent = %v, want %v", spent, testMessageCost)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d transcript entries, want 1", len(entries))
	}
	e := entries[0]
	if e.RequestID != "req-test-1" || e.Endpoint != "/v1/messages" || e.Model != "claude-sonnet-4-6" || e.Status != 200 {
		t.Errorf("unexpected entry metadata: %+v", e)
	}
	if math.Abs(e.CostUSD-testMessageCost) > 1e-9 {
		t.Errorf("transcript cost = %v", e.CostUSD)
	}
	if e.Usage == nil || e.Usage.InputTokens != 1000 || e.Usage.CacheReadInputTokens != 2000 {
		t.Errorf("transcript usage = %+v", e.Usage)
	}
	if !jsonEqual(t, e.Request, []byte(testMessagesBody)) || !jsonEqual(t, e.Response, []byte(testMessageResponse)) {
		t.Errorf("transcript request/response not preserved")
	}
}

func TestMessages_ClientKeyPassthroughOption(t *testing.T) {
	tests := []struct {
		name        string
		allow       bool
		header      map[string]string
		wantAPIKey  string
		wantAuthHdr string
	}{
		{"disabled ignores client key", false, map[string]string{"x-api-key": testClientKey}, testConfiguredKey, ""},
		{"enabled forwards x-api-key", true, map[string]string{"x-api-key": testClientKey}, testClientKey, ""},
		{"enabled converts bearer api key", true, map[string]string{"Authorization": "Bearer " + testClientKey}, testClientKey, ""},
		{"enabled forwards oauth bearer", true, map[string]string{"Authorization": "Bearer sk-ant-oat01-token"}, "", "Bearer sk-ant-oat01-token"},
		{"enabled falls back to configured key", true, nil, testConfiguredKey, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake, upstream := newFakeAnthropic(t, func(w http.ResponseWriter, r *http.Request, call int) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, testMessageResponse)
			})
			_, ts, _ := newMessagesTestServer(t, upstream.URL, func(c *config.Config) {
				p := c.Providers["anthropic"]
				p.PassthroughClientKey = tt.allow
				c.Providers["anthropic"] = p
			})
			resp := postMessages(t, ts.URL, testMessagesBody, tt.header)
			_ = resp.Body.Close()

			h := fake.lastHeader()
			if got := h.Get("X-Api-Key"); got != tt.wantAPIKey {
				t.Errorf("x-api-key = %q, want %q", got, tt.wantAPIKey)
			}
			if got := h.Get("Authorization"); got != tt.wantAuthHdr {
				t.Errorf("authorization = %q, want %q", got, tt.wantAuthHdr)
			}
		})
	}
}

func TestMessages_StreamingIncrementalAndOrdered(t *testing.T) {
	release := make(chan struct{})
	_, upstream := newFakeAnthropic(t, func(w http.ResponseWriter, r *http.Request, call int) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = io.WriteString(w, testStreamEvents[0])
		flusher.Flush()
		// Hold the rest until the client proves it already got event 0
		select {
		case <-release:
		case <-time.After(5 * time.Second):
			return
		}
		for _, ev := range testStreamEvents[1:] {
			_, _ = io.WriteString(w, ev)
			flusher.Flush()
		}
	})
	s, ts, dir := newMessagesTestServer(t, upstream.URL, nil)

	body := strings.Replace(testMessagesBody, `"max_tokens":1024`, `"max_tokens":1024,"stream":true`, 1)
	resp := postMessages(t, ts.URL, body, map[string]string{"X-Resillm-Session": "SPC-03"})
	defer func() { _ = resp.Body.Close() }()

	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}

	reader := bufio.NewReader(resp.Body)
	readEvent := func() string {
		var sb strings.Builder
		for {
			line, err := reader.ReadString('\n')
			sb.WriteString(line)
			if line == "\n" || err != nil {
				return sb.String()
			}
		}
	}

	first := make(chan string, 1)
	go func() { first <- readEvent() }()
	select {
	case ev := <-first:
		if ev != testStreamEvents[0] {
			t.Fatalf("first event = %q", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first event not delivered before upstream finished: stream is buffered")
	}
	close(release)

	for i, want := range testStreamEvents[1:] {
		if got := readEvent(); got != want {
			t.Fatalf("event %d = %q, want %q", i+1, got, want)
		}
	}

	entries := readTranscript(t, s, ts, dir, "SPC-03")
	if spent := s.budget.Status().HourlySpent; math.Abs(spent-testMessageCost) > 1e-9 {
		t.Errorf("streaming cost = %v, want %v", spent, testMessageCost)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d entries", len(entries))
	}
	e := entries[0]
	if !e.Stream || e.Session != "SPC-03" {
		t.Errorf("entry stream/session = %v/%q", e.Stream, e.Session)
	}
	var msg struct {
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"content"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(e.Response, &msg); err != nil {
		t.Fatalf("response not assembled JSON: %v", err)
	}
	if len(msg.Content) != 2 || msg.Content[0].Text != "Let me check." {
		t.Fatalf("assembled content = %+v", msg.Content)
	}
	if msg.Content[1].Name != "Bash" || msg.Content[1].Input["command"] != "ls -la" {
		t.Errorf("assembled tool_use = %+v", msg.Content[1])
	}
	if msg.StopReason != "tool_use" || msg.Usage.OutputTokens != 500 || msg.Usage.InputTokens != 1000 {
		t.Errorf("assembled stop/usage = %q %+v", msg.StopReason, msg.Usage)
	}
	if math.Abs(e.CostUSD-testMessageCost) > 1e-9 {
		t.Errorf("transcript cost = %v", e.CostUSD)
	}
}

func TestMessages_RetriesBeforeFirstByte(t *testing.T) {
	fake, upstream := newFakeAnthropic(t, func(w http.ResponseWriter, r *http.Request, call int) {
		if call <= 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(529)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
			return
		}
		writeStream(w, testStreamEvents)
	})
	s, ts, dir := newMessagesTestServer(t, upstream.URL, nil)

	body := strings.Replace(testMessagesBody, `"max_tokens":1024`, `"max_tokens":1024,"stream":true`, 1)
	resp := postMessages(t, ts.URL, body, nil)
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, got)
	}
	if string(got) != strings.Join(testStreamEvents, "") {
		t.Errorf("stream altered after retries")
	}
	if n := fake.calls.Load(); n != 3 {
		t.Errorf("upstream calls = %d, want 3", n)
	}
	if resp.Header.Get("X-Resillm-Retries") != "2" {
		t.Errorf("X-Resillm-Retries = %q", resp.Header.Get("X-Resillm-Retries"))
	}
	if entries := readTranscript(t, s, ts, dir, "default"); entries[0].Retries != 2 {
		t.Errorf("transcript retries = %d", entries[0].Retries)
	}
}

func TestMessages_NoRetryMidStream(t *testing.T) {
	fake, upstream := newFakeAnthropic(t, func(w http.ResponseWriter, r *http.Request, call int) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, testStreamEvents[0])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // drop the connection mid-stream
	})
	_, ts, _ := newMessagesTestServer(t, upstream.URL, nil)

	body := strings.Replace(testMessagesBody, `"max_tokens":1024`, `"max_tokens":1024,"stream":true`, 1)
	resp := postMessages(t, ts.URL, body, nil)
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if n := fake.calls.Load(); n != 1 {
		t.Errorf("upstream calls = %d, want 1 (no mid-stream retry)", n)
	}
	if !strings.HasPrefix(string(got), testStreamEvents[0]) {
		t.Errorf("first event not relayed: %q", got)
	}
	if !strings.Contains(string(got), "event: error") || !strings.Contains(string(got), `"type":"api_error"`) {
		t.Errorf("expected trailing Anthropic error event, got %q", got)
	}
}

func TestMessages_NonRetryableErrorPassedThrough(t *testing.T) {
	const upstreamErr = `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: field required"}}`
	fake, upstream := newFakeAnthropic(t, func(w http.ResponseWriter, r *http.Request, call int) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, upstreamErr)
	})
	s, ts, _ := newMessagesTestServer(t, upstream.URL, nil)

	resp := postMessages(t, ts.URL, testMessagesBody, nil)
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest || string(got) != upstreamErr {
		t.Errorf("got %d %s", resp.StatusCode, got)
	}
	if n := fake.calls.Load(); n != 1 {
		t.Errorf("upstream calls = %d, want 1", n)
	}
	if state := s.circuitBreakers["anthropic"].State().String(); state != "closed" {
		t.Errorf("circuit = %s after client error", state)
	}
}

func assertAnthropicError(t *testing.T, resp *http.Response, wantStatus int, wantType string) {
	t.Helper()
	if resp.StatusCode != wantStatus {
		t.Errorf("status = %d, want %d", resp.StatusCode, wantStatus)
	}
	var body struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decoding error body: %v", err)
	}
	if body.Type != "error" || body.Error.Type != wantType || !strings.HasPrefix(body.Error.Message, "resillm: ") {
		t.Errorf("error body = %+v, want type=error error.type=%s", body, wantType)
	}
}

func TestMessages_BudgetExceededShape(t *testing.T) {
	fake, upstream := newFakeAnthropic(t, func(w http.ResponseWriter, r *http.Request, call int) {
		t.Error("upstream must not be called when over budget")
	})
	s, ts, _ := newMessagesTestServer(t, upstream.URL, func(c *config.Config) {
		c.Budget.MaxCostPerHour = 0.01
	})
	s.budget.Record(0.02)

	resp := postMessages(t, ts.URL, testMessagesBody, nil)
	defer func() { _ = resp.Body.Close() }()

	assertAnthropicError(t, resp, http.StatusTooManyRequests, "rate_limit_error")
	if resp.Header.Get("X-Should-Retry") != "false" {
		t.Errorf("x-should-retry = %q, want false", resp.Header.Get("X-Should-Retry"))
	}
	if fake.calls.Load() != 0 {
		t.Errorf("upstream called")
	}
}

func TestMessages_CircuitOpenShape(t *testing.T) {
	fake, upstream := newFakeAnthropic(t, func(w http.ResponseWriter, r *http.Request, call int) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	s, ts, _ := newMessagesTestServer(t, upstream.URL, nil)
	for i := 0; i < 3; i++ {
		s.circuitBreakers["anthropic"].RecordFailure()
	}

	resp := postMessages(t, ts.URL, testMessagesBody, nil)
	defer func() { _ = resp.Body.Close() }()

	assertAnthropicError(t, resp, http.StatusServiceUnavailable, "overloaded_error")
	if fake.calls.Load() != 0 {
		t.Errorf("upstream called with open circuit")
	}
}

func TestMessages_CountTokensNotBilled(t *testing.T) {
	fake, upstream := newFakeAnthropic(t, func(w http.ResponseWriter, r *http.Request, call int) {
		if r.URL.Path != "/v1/messages/count_tokens" {
			t.Errorf("upstream path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":42}`)
	})
	s, ts, _ := newMessagesTestServer(t, upstream.URL, nil)

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/messages/count_tokens", strings.NewReader(testMessagesBody))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if string(got) != `{"input_tokens":42}` || fake.calls.Load() != 1 {
		t.Errorf("count_tokens = %s", got)
	}
	finish(s, ts)
	if spent := s.budget.Status().HourlySpent; spent != 0 {
		t.Errorf("count_tokens billed %v", spent)
	}
}

func TestMessages_NoSecretsInTranscript(t *testing.T) {
	_, upstream := newFakeAnthropic(t, func(w http.ResponseWriter, r *http.Request, call int) {
		w.Header().Set("Content-Type", "application/json")
		// An upstream echo of the key must still be redacted
		_, _ = io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"your key is `+testConfiguredKey+`"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	})
	s, ts, dir := newMessagesTestServer(t, upstream.URL, func(c *config.Config) {
		c.Server.AdminAPIKey = "admin-secret-value-123"
	})

	body := `{"model":"claude-sonnet-4-6","max_tokens":10,"messages":[{"role":"user","content":"my key is sk-ant-api03-PASTEDINPROMPT0000000 and admin-secret-value-123"}]}`
	resp := postMessages(t, ts.URL, body, map[string]string{
		"x-api-key":     testClientKey,
		"Authorization": "Bearer " + testClientKey,
	})
	_ = resp.Body.Close()

	finish(s, ts)
	data, err := os.ReadFile(filepath.Join(dir, "default.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{testConfiguredKey, testClientKey, "sk-ant-api03-PASTEDINPROMPT", "admin-secret-value-123", "Bearer"} {
		if bytes.Contains(data, []byte(secret)) {
			t.Errorf("transcript contains secret %q", secret)
		}
	}
	if _, skipped := transcript.ParseEntries(data); skipped != 0 {
		t.Errorf("redaction broke JSON")
	}
}

func TestMessages_ConcurrentTranscriptWrites(t *testing.T) {
	_, upstream := newFakeAnthropic(t, func(w http.ResponseWriter, r *http.Request, call int) {
		if call%2 == 0 {
			writeStream(w, testStreamEvents)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, testMessageResponse)
	})
	s, ts, dir := newMessagesTestServer(t, upstream.URL, nil)

	const n = 40
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := testMessagesBody
			if i%2 == 0 {
				body = strings.Replace(body, `"max_tokens":1024`, `"max_tokens":1024,"stream":true`, 1)
			}
			resp := postMessages(t, ts.URL, body, map[string]string{
				"X-Resillm-Session": fmt.Sprintf("s%d", i%3),
				"X-Request-ID":      fmt.Sprintf("req-%d", i),
			})
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}(i)
	}
	wg.Wait()
	finish(s, ts)

	seen := map[string]bool{}
	for sess := 0; sess < 3; sess++ {
		data, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("s%d.jsonl", sess)))
		if err != nil {
			t.Fatal(err)
		}
		entries, skipped := transcript.ParseEntries(data)
		if skipped != 0 {
			t.Errorf("session s%d: %d torn/malformed lines", sess, skipped)
		}
		for _, e := range entries {
			seen[e.RequestID] = true
		}
	}
	if len(seen) != n {
		t.Errorf("got %d distinct entries, want %d", len(seen), n)
	}
}

func TestChatCompletions_TranscriptLines(t *testing.T) {
	provider := NewMockProvider("openai")
	registry := NewMockRegistry()
	registry.Add("openai", provider)
	models := map[string]config.ModelConfig{
		"gpt-4o": {Primary: config.EndpointConfig{Provider: "openai", Model: "gpt-4o"}},
	}
	server := createTestServer(registry, models)
	dir := t.TempDir()
	tw, err := transcript.NewWriter(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	server.transcripts = tw
	server.transcriptDefaultSession = "chat-session"
	handler := server.transcriptMiddleware(transcript.EndpointChatCompletions, server.handleChatCompletions)

	for _, stream := range []bool{false, true} {
		body, _ := json.Marshal(openai.ChatCompletionRequest{
			Model:    "gpt-4o",
			Stream:   stream,
			Messages: []openai.ChatCompletionMessage{{Role: "user", Content: "Hello"}},
		})
		req := httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(body))
		w := httptest.NewRecorder()
		handler(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("stream=%v status %d", stream, w.Code)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(dir, "chat-session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := transcript.ParseEntries(data)
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(entries))
	}

	nonStream, stream := entries[0], entries[1]
	if nonStream.Provider != "openai" || nonStream.CostUSD != 0.001 || nonStream.Usage == nil || nonStream.Usage.OutputTokens != 20 {
		t.Errorf("non-stream entry = %+v", nonStream)
	}
	if nonStream.RequestID == "" || nonStream.Endpoint != "/v1/chat/completions" {
		t.Errorf("non-stream metadata = %+v", nonStream)
	}

	var assembled struct {
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(stream.Response, &assembled); err != nil {
		t.Fatal(err)
	}
	if !stream.Stream || len(assembled.Choices) != 1 || assembled.Choices[0].Message.Content != "Hello world" {
		t.Errorf("assembled stream = %s", stream.Response)
	}
}

func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return bytes.Equal(xa, ya)
}
