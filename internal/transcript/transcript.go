// Package transcript records one JSON line per proxied LLM request into
// <dir>/<session>.jsonl and exports sessions for review.
package transcript

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/resillm/resillm/internal/anthropic"
	"github.com/rs/zerolog/log"
)

// SessionHeader is the request header that selects the transcript session
const SessionHeader = "X-Resillm-Session"

// DefaultSession is used when neither the header nor config names a session
const DefaultSession = "default"

const maxSessionLength = 64

var (
	unsafeSessionChars  = regexp.MustCompile(`[^A-Za-z0-9._-]`)
	openaiKeyPattern    = regexp.MustCompile(`sk-[a-zA-Z0-9]{20,}`)
	anthropicKeyPattern = regexp.MustCompile(`sk-ant-[a-zA-Z0-9_-]+`)
)

// SanitizeSession turns an arbitrary session id into a safe file name stem:
// only [A-Za-z0-9._-], no leading dots, at most 64 characters.
func SanitizeSession(s string) string {
	s = unsafeSessionChars.ReplaceAllString(strings.TrimSpace(s), "_")
	s = strings.TrimLeft(s, ".")
	if len(s) > maxSessionLength {
		s = s[:maxSessionLength]
	}
	if s == "" {
		return DefaultSession
	}
	return s
}

// ResolveSession picks the session from the header, then the configured default
func ResolveSession(header, configured string) string {
	if strings.TrimSpace(header) != "" {
		return SanitizeSession(header)
	}
	if strings.TrimSpace(configured) != "" {
		return SanitizeSession(configured)
	}
	return DefaultSession
}

// Entry is one transcript line
type Entry struct {
	Timestamp   time.Time        `json:"timestamp"`
	RequestID   string           `json:"request_id"`
	Session     string           `json:"session"`
	Endpoint    string           `json:"endpoint"`
	Model       string           `json:"model,omitempty"`
	ActualModel string           `json:"actual_model,omitempty"`
	Provider    string           `json:"provider,omitempty"`
	Stream      bool             `json:"stream"`
	Status      int              `json:"status"`
	LatencyMs   int64            `json:"latency_ms"`
	CostUSD     float64          `json:"cost_usd"`
	Retries     int              `json:"retries"`
	Usage       *anthropic.Usage `json:"usage,omitempty"`
	Request     json.RawMessage  `json:"request"`
	Response    json.RawMessage  `json:"response"`
}

// Record carries handler-computed metadata to the transcript middleware.
// Handlers fill it in the request goroutine; it is read after the handler returns.
type Record struct {
	Provider    string
	ActualModel string
	Cost        float64
	Retries     int
}

type recordKey struct{}

// NewContext returns a context carrying rec
func NewContext(ctx context.Context, rec *Record) context.Context {
	return context.WithValue(ctx, recordKey{}, rec)
}

// FromContext returns the Record for this request, or nil if transcripts are off
func FromContext(ctx context.Context) *Record {
	rec, _ := ctx.Value(recordKey{}).(*Record)
	return rec
}

// Pending is the raw material for an Entry, captured on the response path.
// Parsing and assembly are deferred to the writer goroutine.
type Pending struct {
	Timestamp           time.Time
	RequestID           string
	Session             string
	Endpoint            string
	Status              int
	Latency             time.Duration
	RequestBody         []byte
	ResponseBody        []byte
	ResponseContentType string
	Record              Record
}

// Build parses the captured request/response into an Entry
func (p Pending) Build() Entry {
	var peek struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(p.RequestBody, &peek)

	response, usage, model := BuildResponse(p.Endpoint, p.ResponseContentType, p.ResponseBody)

	actual := p.Record.ActualModel
	if actual == "" && model != "" && model != peek.Model {
		actual = model
	}

	return Entry{
		Timestamp:   p.Timestamp.UTC(),
		RequestID:   p.RequestID,
		Session:     p.Session,
		Endpoint:    p.Endpoint,
		Model:       peek.Model,
		ActualModel: actual,
		Provider:    p.Record.Provider,
		Stream:      peek.Stream,
		Status:      p.Status,
		LatencyMs:   p.Latency.Milliseconds(),
		CostUSD:     p.Record.Cost,
		Retries:     p.Record.Retries,
		Usage:       usage,
		Request:     rawJSON(p.RequestBody),
		Response:    response,
	}
}

// rawJSON returns body as JSON if valid, otherwise as a JSON string
func rawJSON(body []byte) json.RawMessage {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return json.RawMessage(`null`)
	}
	if json.Valid(trimmed) {
		return append(json.RawMessage(nil), trimmed...)
	}
	s, _ := json.Marshal(string(body))
	return s
}

// Writer appends entries to per-session JSONL files from a single goroutine,
// so lines are never interleaved and the response path only enqueues.
type Writer struct {
	dir     string
	secrets []string

	queue chan Pending
	done  chan struct{}

	mu     sync.RWMutex
	closed bool

	files map[string]*os.File // owned by the writer goroutine
}

// NewWriter creates dir (0700) and starts the writer goroutine. secrets are
// literal strings (e.g. configured API keys) that must never reach a transcript.
func NewWriter(dir string, secrets []string) (*Writer, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating transcript dir: %w", err)
	}
	var nonEmpty []string
	for _, s := range secrets {
		if len(s) >= 8 {
			nonEmpty = append(nonEmpty, s)
		}
	}
	w := &Writer{
		dir:     dir,
		secrets: nonEmpty,
		queue:   make(chan Pending, 256),
		done:    make(chan struct{}),
		files:   make(map[string]*os.File),
	}
	go w.run()
	return w, nil
}

// Dir returns the transcript directory
func (w *Writer) Dir() string {
	return w.dir
}

// Submit enqueues an entry. It blocks only if the queue is full.
func (w *Writer) Submit(p Pending) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		log.Warn().Str("request_id", p.RequestID).Msg("Transcript writer closed, dropping entry")
		return
	}
	w.queue <- p
}

// Close drains queued entries, closes files and stops the goroutine
func (w *Writer) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	close(w.queue)
	w.mu.Unlock()

	<-w.done
	return nil
}

func (w *Writer) run() {
	defer close(w.done)
	defer func() {
		for name, f := range w.files {
			if err := f.Close(); err != nil {
				log.Error().Err(err).Str("session", name).Msg("Failed to close transcript file")
			}
		}
	}()

	for p := range w.queue {
		w.write(p)
	}
}

func (w *Writer) write(p Pending) {
	entry := p.Build()
	line, err := json.Marshal(entry)
	if err != nil {
		log.Error().Err(err).Str("request_id", p.RequestID).Msg("Failed to encode transcript entry")
		return
	}
	line = w.redact(line)
	line = append(line, '\n')

	f, err := w.file(entry.Session)
	if err != nil {
		log.Error().Err(err).Str("session", entry.Session).Msg("Failed to open transcript file")
		return
	}
	// One Write per line on an O_APPEND file: lines are always whole
	if _, err := f.Write(line); err != nil {
		log.Error().Err(err).Str("session", entry.Session).Msg("Failed to write transcript entry")
	}
}

func (w *Writer) file(session string) (*os.File, error) {
	if f, ok := w.files[session]; ok {
		return f, nil
	}
	path := filepath.Join(w.dir, SanitizeSession(session)+".jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	w.files[session] = f
	return f, nil
}

// redact removes configured secrets and anything shaped like an API key.
// Replacements keep the JSON valid (they only touch [A-Za-z0-9_-] runs).
func (w *Writer) redact(line []byte) []byte {
	for _, s := range w.secrets {
		if enc, err := json.Marshal(s); err == nil {
			inner := enc[1 : len(enc)-1] // as it appears inside a JSON string
			line = bytes.ReplaceAll(line, inner, []byte("[REDACTED]"))
		}
	}
	return RedactKeys(line)
}

// RedactKeys replaces OpenAI/Anthropic-style API keys with [REDACTED]
func RedactKeys(b []byte) []byte {
	b = anthropicKeyPattern.ReplaceAll(b, []byte("[REDACTED]"))
	return openaiKeyPattern.ReplaceAll(b, []byte("[REDACTED]"))
}
