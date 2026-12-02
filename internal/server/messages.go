package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/resillm/resillm/internal/anthropic"
	"github.com/resillm/resillm/internal/pricing"
	"github.com/resillm/resillm/internal/providers"
	"github.com/resillm/resillm/internal/resilience"
	"github.com/resillm/resillm/internal/transcript"
	"github.com/rs/zerolog/log"
	openai "github.com/sashabaranov/go-openai"
)

// MaxMessagesBodySize matches the Anthropic API's 32MB request limit
// (Claude Code conversations with images/PDFs exceed the 5MB chat limit).
const MaxMessagesBodySize = 32 * 1024 * 1024

// anthropicProvider is the provider name the passthrough is bound to
const anthropicProvider = "anthropic"

// passthroughResponseHeaders are upstream response headers copied to the client
var passthroughResponseHeaders = []string{
	"Content-Type",
	"Request-Id",
	"Retry-After",
	"X-Should-Retry",
}

var anthropicPricing = pricing.NewCalculator()

// handleMessages handles POST /v1/messages (Anthropic Messages API passthrough)
func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	s.handleAnthropicPassthrough(w, r, "/messages", true)
}

// handleCountTokens handles POST /v1/messages/count_tokens (passthrough, not billed)
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	s.handleAnthropicPassthrough(w, r, "/messages/count_tokens", false)
}

// handleAnthropicPassthrough forwards the request body byte-for-byte to the
// anthropic provider. There is no fallback to other providers: the request and
// response formats are Anthropic-specific.
func (s *Server) handleAnthropicPassthrough(w http.ResponseWriter, r *http.Request, upstreamPath string, billable bool) {
	ctx := r.Context()

	r.Body = http.MaxBytesReader(w, r.Body, MaxMessagesBodySize)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeAnthropicError(w, http.StatusRequestEntityTooLarge, "request_too_large",
				fmt.Sprintf("Request body exceeds maximum size of %d bytes", MaxMessagesBodySize))
			return
		}
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "Failed to read request body")
		return
	}
	defer func() { _ = r.Body.Close() }()

	// Peek at the fields we need without re-encoding the body
	var peek struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &peek); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "Invalid JSON: "+err.Error())
		return
	}

	requestID := r.Header.Get("X-Request-ID")
	if requestID == "" {
		requestID = generateRequestID()
	}
	w.Header().Set("X-Request-ID", requestID)
	w.Header().Set("X-Resillm-Provider", anthropicProvider)

	s.mu.RLock()
	cfg := s.cfg
	budgetTracker := s.budget
	cb := s.circuitBreakers[anthropicProvider]
	s.mu.RUnlock()

	if cfg.Logging.LogRequests {
		log.Debug().
			Str("request_id", requestID).
			Str("endpoint", r.URL.Path).
			Str("model", peek.Model).
			Bool("stream", peek.Stream).
			Int("body_bytes", len(body)).
			Msg("Incoming Anthropic messages request")
	}

	if s.anthropic == nil {
		writeAnthropicError(w, http.StatusInternalServerError, "api_error",
			"resillm: no 'anthropic' provider is configured")
		return
	}

	// Budget check before spending anything
	if billable && budgetTracker != nil {
		budgetCheck := budgetTracker.Check(0)
		if !budgetCheck.Allowed {
			// Budgets reset on the hour/day: tell SDK clients not to retry
			w.Header().Set("X-Should-Retry", "false")
			writeAnthropicError(w, http.StatusTooManyRequests, "rate_limit_error",
				"resillm: "+budgetCheck.Message)
			return
		}
		if budgetCheck.Warning {
			w.Header().Set("X-Resillm-Budget-Warning", budgetCheck.Message)
		}
		if budgetCheck.AlertTriggered {
			log.Warn().
				Float64("hourly_remaining", budgetCheck.RemainingHour).
				Float64("daily_remaining", budgetCheck.RemainingDay).
				Msg("Budget alert threshold reached")
		}
	}

	if cb != nil && !cb.Allow() {
		if s.metrics != nil {
			s.metrics.RecordSkipped(anthropicProvider, "circuit_open")
		}
		w.Header().Set("Retry-After", strconv.Itoa(int(cfg.Resilience.CircuitBreaker.Timeout.Seconds())))
		writeAnthropicError(w, http.StatusServiceUnavailable, "overloaded_error",
			"resillm: circuit breaker open for provider anthropic")
		return
	}

	// Retries happen only here, before any byte reaches the client: Do returns
	// on response headers, and streaming starts after a 2xx is in hand.
	start := time.Now()
	retrier := resilience.NewRetrier(cfg.Resilience.Retry)
	result, attempts, err := retrier.ExecuteWithResult(ctx, func() (interface{}, error) {
		return s.anthropic.Do(ctx, upstreamPath, body, r.Header)
	})
	retries := attempts - 1
	if retries < 0 {
		retries = 0
	}
	w.Header().Set("X-Resillm-Retries", strconv.Itoa(retries))

	rec := transcript.FromContext(ctx)
	if rec != nil {
		rec.Provider = anthropicProvider
		rec.Retries = retries
	}

	if err != nil {
		s.handlePassthroughError(w, ctx.Err() != nil, cb, peek.Model, requestID, retries, err)
		return
	}

	resp, ok := result.(*http.Response)
	if !ok || resp == nil {
		writeAnthropicError(w, http.StatusBadGateway, "api_error", "resillm: empty upstream response")
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if cb != nil {
		cb.RecordSuccess()
	}

	for _, name := range passthroughResponseHeaders {
		if v := resp.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	for name, values := range resp.Header {
		if strings.HasPrefix(strings.ToLower(name), "anthropic-") {
			w.Header()[name] = values
		}
	}

	var (
		usage    anthropic.Usage
		model    = peek.Model
		hasUsage bool
	)
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		usage, model, hasUsage = s.streamAnthropic(w, r, resp, requestID, model, cfg.Logging.LogResponses)
	} else {
		usage, model, hasUsage = s.copyAnthropicResponse(w, resp, requestID, model)
	}
	latency := time.Since(start)

	var cost float64
	if billable && hasUsage {
		cost = anthropicPricing.CalculateWithCache(model, usage.InputTokens, usage.OutputTokens,
			usage.CacheCreationInputTokens, usage.CacheReadInputTokens)
		if budgetTracker != nil && cost > 0 {
			budgetTracker.Record(cost)
		}
	}
	if rec != nil {
		rec.Cost = cost
		if model != peek.Model {
			rec.ActualModel = model
		}
	}

	if s.metrics != nil && billable {
		s.metrics.RecordLatency(anthropicProvider, model, latency)
		s.metrics.RecordSuccess(anthropicProvider, model, openai.Usage{
			PromptTokens:     usage.InputTokens + usage.CacheCreationInputTokens + usage.CacheReadInputTokens,
			CompletionTokens: usage.OutputTokens,
		}, cost)
	}

	log.Info().
		Str("request_id", requestID).
		Str("endpoint", r.URL.Path).
		Str("model", model).
		Str("provider", anthropicProvider).
		Bool("stream", peek.Stream).
		Float64("cost_usd", cost).
		Int("input_tokens", usage.InputTokens).
		Int("output_tokens", usage.OutputTokens).
		Int("cache_creation_input_tokens", usage.CacheCreationInputTokens).
		Int("cache_read_input_tokens", usage.CacheReadInputTokens).
		Int("retries", retries).
		Int64("latency_ms", latency.Milliseconds()).
		Msg("Anthropic messages request succeeded")
}

// handlePassthroughError reports a failed upstream call (after retries)
func (s *Server) handlePassthroughError(w http.ResponseWriter, clientGone bool, cb *resilience.CircuitBreaker, model, requestID string, retries int, err error) {
	var upstream *providers.PassthroughError
	isUpstream := errors.As(err, &upstream)

	// Only upstream health problems count against the circuit: 4xx caused by
	// the request (or one user's 429) must not open it for everyone.
	switch {
	case clientGone:
	case isUpstream && upstream.Code < 500:
		if cb != nil {
			cb.RecordSuccess()
		}
	case errors.Is(err, providers.ErrNoAnthropicCredentials):
	default:
		if cb != nil {
			cb.RecordFailure()
		}
	}
	if s.metrics != nil && !clientGone {
		s.metrics.RecordFailure(anthropicProvider, model, err)
	}

	if clientGone {
		log.Debug().Str("request_id", requestID).Msg("Client disconnected before upstream response")
		return
	}

	log.Warn().
		Str("request_id", requestID).
		Str("model", model).
		Int("retries", retries).
		Str("error", sanitizeError(err)).
		Msg("Anthropic messages request failed")

	switch {
	case isUpstream:
		// Upstream errors are already Anthropic-shaped: return them verbatim
		for _, name := range passthroughResponseHeaders {
			if v := upstream.Header.Get(name); v != "" {
				w.Header().Set(name, v)
			}
		}
		w.WriteHeader(upstream.Code)
		if _, werr := w.Write(upstream.Body); werr != nil {
			log.Debug().Err(werr).Str("request_id", requestID).Msg("Failed to write upstream error")
		}
	case errors.Is(err, providers.ErrNoAnthropicCredentials):
		writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "resillm: "+err.Error())
	default:
		writeAnthropicError(w, http.StatusBadGateway, "api_error",
			"resillm: upstream request failed: "+sanitizeError(err))
	}
}

// copyAnthropicResponse relays a non-streaming response and extracts usage
func (s *Server) copyAnthropicResponse(w http.ResponseWriter, resp *http.Response, requestID, model string) (anthropic.Usage, string, bool) {
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Error().Err(err).Str("request_id", requestID).Msg("Failed to read upstream response")
		writeAnthropicError(w, http.StatusBadGateway, "api_error", "resillm: failed to read upstream response")
		return anthropic.Usage{}, model, false
	}

	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(respBody); err != nil {
		log.Debug().Err(err).Str("request_id", requestID).Msg("Failed to write response")
	}

	respModel, usage, ok := anthropic.ParseUsage(respBody)
	if respModel != "" {
		model = respModel
	}
	return usage, model, ok
}

// streamAnthropic relays SSE events as they arrive, flushing after each one.
// Mid-stream failures are never retried; an error event is appended instead.
func (s *Server) streamAnthropic(w http.ResponseWriter, r *http.Request, resp *http.Response, requestID, model string, logEvents bool) (anthropic.Usage, string, bool) {
	ctx := r.Context()

	// Long agent turns can outlive the server's WriteTimeout
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
		log.Debug().Err(err).Str("request_id", requestID).Msg("Could not clear write deadline for stream")
	}

	flusher, _ := w.(http.Flusher)
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(resp.StatusCode)
	if flusher != nil {
		flusher.Flush()
	}

	asm := anthropic.NewStreamAssembler()
	reader := anthropic.NewSSEReader(resp.Body)
	events := 0
	for {
		ev, readErr := reader.Next()
		if len(ev.Raw) > 0 {
			asm.Feed(ev)
			if _, err := w.Write(ev.Raw); err != nil {
				log.Debug().Err(err).Str("request_id", requestID).Msg("Client disconnected during stream")
				break // deferred resp.Body.Close cancels the upstream request
			}
			if flusher != nil {
				flusher.Flush()
			}
			events++

			if logEvents {
				log.Debug().
					Str("request_id", requestID).
					Str("event", ev.Type).
					Msg("Streaming event")
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && ctx.Err() == nil {
				log.Error().
					Err(readErr).
					Str("request_id", requestID).
					Int("events", events).
					Msg("Upstream stream failed")
				writeAnthropicSSEError(w, flusher, "api_error", "resillm: upstream stream interrupted")
			}
			break
		}
	}

	if m := asm.Model(); m != "" {
		model = m
	}
	return asm.Usage(), model, events > 0
}

// writeAnthropicError writes {"type":"error","error":{"type":...,"message":...}}
func writeAnthropicError(w http.ResponseWriter, status int, errType, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(anthropic.NewError(errType, message)); err != nil {
		log.Error().Err(err).Msg("Failed to encode error response")
	}
}

func writeAnthropicSSEError(w http.ResponseWriter, flusher http.Flusher, errType, message string) {
	data, err := json.Marshal(anthropic.NewError(errType, message))
	if err != nil {
		log.Error().Err(err).Msg("Failed to marshal SSE error")
		return
	}
	if _, err := fmt.Fprintf(w, "event: error\ndata: %s\n\n", data); err != nil {
		return
	}
	if flusher != nil {
		flusher.Flush()
	}
}
