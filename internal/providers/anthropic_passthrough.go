package providers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/resillm/resillm/internal/config"
)

// DefaultAnthropicVersion is sent upstream when the client omits anthropic-version
const DefaultAnthropicVersion = "2023-06-01"

// maxErrorBodySize caps how much of an upstream error body is buffered
const maxErrorBodySize = 1 << 20

// ErrNoAnthropicCredentials is returned when neither a configured key nor an
// allowed client key is available.
var ErrNoAnthropicCredentials = errors.New("no Anthropic credentials: configure providers.anthropic.api_key or enable passthrough_client_key")

// forwardedRequestHeaders are the client headers copied to the upstream request.
// Auth headers are handled separately and never copied blindly.
var forwardedRequestHeaders = []string{
	"Anthropic-Version",
	"Anthropic-Beta",
	"Content-Type",
	"Accept",
	"User-Agent",
}

// AnthropicPassthrough forwards Anthropic Messages API requests unchanged.
// Unlike GoOpenAIProvider it performs no format translation.
type AnthropicPassthrough struct {
	baseURL         string // always ends in /v1
	apiKey          string
	allowClientKey  bool
	retryableErrors []int
	client          *http.Client
}

// NewAnthropicPassthrough creates a passthrough client for the anthropic provider.
// retryableErrors is the configured list of retryable HTTP status codes.
func NewAnthropicPassthrough(cfg config.ProviderConfig, timeout config.TimeoutConfig, retryableErrors []int) *AnthropicPassthrough {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.anthropic.com/v1"
	}
	if !strings.HasSuffix(baseURL, "/v1") {
		baseURL += "/v1"
	}

	connectTimeout := timeout.Connect
	if connectTimeout <= 0 {
		connectTimeout = 5 * time.Second
	}
	// Header timeout bounds time-to-first-byte; streamed bodies are not cut off
	// by a client-wide timeout (long agent turns can stream for minutes).
	headerTimeout := cfg.Timeout
	if headerTimeout <= 0 {
		headerTimeout = timeout.Request
	}
	if headerTimeout <= 0 {
		headerTimeout = 120 * time.Second
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext
	transport.ResponseHeaderTimeout = headerTimeout
	transport.MaxIdleConnsPerHost = 32

	return &AnthropicPassthrough{
		baseURL:         baseURL,
		apiKey:          cfg.APIKey,
		allowClientKey:  cfg.PassthroughClientKey,
		retryableErrors: retryableErrors,
		client:          &http.Client{Transport: transport},
	}
}

// PassthroughError is a non-2xx upstream response. The body and headers are kept
// so the proxy can return the upstream error to the client verbatim.
type PassthroughError struct {
	Code            int
	Body            []byte
	Header          http.Header
	retryableErrors []int
}

func (e *PassthroughError) Error() string {
	return fmt.Sprintf("anthropic error (status %d): %s", e.Code, strings.TrimSpace(string(e.Body)))
}

// StatusCode implements resilience.ProviderError
func (e *PassthroughError) StatusCode() int {
	return e.Code
}

// IsRetryable implements resilience.RetryableError. The upstream x-should-retry
// header wins; otherwise the configured retryable codes plus 529 (overloaded).
func (e *PassthroughError) IsRetryable() bool {
	switch strings.ToLower(e.Header.Get("X-Should-Retry")) {
	case "true":
		return true
	case "false":
		return false
	}
	if e.Code == 529 {
		return true
	}
	for _, code := range e.retryableErrors {
		if e.Code == code {
			return true
		}
	}
	return false
}

// Do sends body to <baseURL><path> (path like "/messages"). On a 2xx response the
// caller owns resp.Body. Non-2xx responses are returned as *PassthroughError.
func (p *AnthropicPassthrough) Do(ctx context.Context, path string, body []byte, clientHeader http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("building upstream request: %w", err)
	}

	for _, name := range forwardedRequestHeaders {
		for _, v := range clientHeader.Values(name) {
			req.Header.Add(name, v)
		}
	}
	if req.Header.Get("Anthropic-Version") == "" {
		req.Header.Set("Anthropic-Version", DefaultAnthropicVersion)
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if err := p.applyAuth(req.Header, clientHeader); err != nil {
		return nil, err
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodySize))
		_ = resp.Body.Close()
		return nil, &PassthroughError{
			Code:            resp.StatusCode,
			Body:            errBody,
			Header:          resp.Header.Clone(),
			retryableErrors: p.retryableErrors,
		}
	}

	return resp, nil
}

// applyAuth sets upstream credentials. Client credentials are only used when
// passthrough_client_key is enabled; otherwise the configured key is used and
// whatever the client sent (often a placeholder) is discarded.
func (p *AnthropicPassthrough) applyAuth(out, clientHeader http.Header) error {
	if p.allowClientKey {
		if key := clientHeader.Get("X-Api-Key"); key != "" {
			out.Set("X-Api-Key", key)
			return nil
		}
		if auth := clientHeader.Get("Authorization"); auth != "" {
			token := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
			if strings.HasPrefix(token, "sk-ant-api") {
				// API keys sent via ANTHROPIC_AUTH_TOKEN must go upstream as x-api-key
				out.Set("X-Api-Key", token)
			} else {
				out.Set("Authorization", auth)
			}
			return nil
		}
	}
	if p.apiKey == "" {
		return ErrNoAnthropicCredentials
	}
	out.Set("X-Api-Key", p.apiKey)
	return nil
}
