package providers

import (
	"net/http"
	"testing"

	"github.com/resillm/resillm/internal/config"
)

func TestPassthroughError_IsRetryable(t *testing.T) {
	configured := []int{429, 500, 502, 503, 504}
	tests := []struct {
		name        string
		code        int
		shouldRetry string
		want        bool
	}{
		{"overloaded 529", 529, "", true},
		{"configured 503", 503, "", true},
		{"bad request", 400, "", false},
		{"auth error", 401, "", false},
		{"x-should-retry false wins", 429, "false", false},
		{"x-should-retry true wins", 409, "true", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			if tt.shouldRetry != "" {
				h.Set("X-Should-Retry", tt.shouldRetry)
			}
			e := &PassthroughError{Code: tt.code, Header: h, retryableErrors: configured}
			if got := e.IsRetryable(); got != tt.want {
				t.Errorf("IsRetryable() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewAnthropicPassthrough_BaseURL(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"", "https://api.anthropic.com/v1"},
		{"https://api.anthropic.com/v1", "https://api.anthropic.com/v1"},
		{"https://api.anthropic.com/v1/", "https://api.anthropic.com/v1"},
		{"https://gateway.internal", "https://gateway.internal/v1"},
	}
	for _, tt := range tests {
		p := NewAnthropicPassthrough(config.ProviderConfig{BaseURL: tt.in}, config.TimeoutConfig{}, nil)
		if p.baseURL != tt.want {
			t.Errorf("base %q -> %q, want %q", tt.in, p.baseURL, tt.want)
		}
	}
}

func TestApplyAuth_NoCredentials(t *testing.T) {
	p := NewAnthropicPassthrough(config.ProviderConfig{}, config.TimeoutConfig{}, nil)
	if err := p.applyAuth(http.Header{}, http.Header{"X-Api-Key": {"client"}}); err != ErrNoAnthropicCredentials {
		t.Errorf("err = %v, want ErrNoAnthropicCredentials", err)
	}
}
