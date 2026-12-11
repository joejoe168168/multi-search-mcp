// Package apierr classifies upstream API failures so the key pool knows
// whether to bench a key, try another key, or move to another provider.
package apierr

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Kind says what a failure means for the key that was used.
type Kind string

const (
	// Invalid: the key is wrong, revoked or blocked. Bench it for a long time.
	Invalid Kind = "invalid"
	// Quota: credits / plan limit used up. Bench until it may have reset.
	Quota Kind = "quota"
	// Rate: too many requests right now. Bench briefly, try another key.
	Rate Kind = "rate"
	// Transient: provider-side trouble (5xx, timeout, network). The key is
	// fine; retry once with another key, then move to another provider.
	Transient Kind = "transient"
	// BadRequest: the request itself is wrong for every key (400/422).
	// Do not retry and do not bench the key.
	BadRequest Kind = "bad_request"
	// Canceled: the caller gave up.
	Canceled Kind = "canceled"
)

// KeyProblem reports whether this kind means the key itself is unusable for now.
func (k Kind) KeyProblem() bool { return k == Invalid || k == Quota || k == Rate }

// Error is an upstream failure.
type Error struct {
	Provider   string
	Status     int // HTTP status, 0 for network errors
	Kind       Kind
	Message    string // short, redacted
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("%s: HTTP %d (%s): %s", e.Provider, e.Status, e.Kind, e.Message)
	}
	return fmt.Sprintf("%s: %s: %s", e.Provider, e.Kind, e.Message)
}

// KindOf extracts the kind of any error.
func KindOf(err error) Kind {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	if errors.Is(err, context.Canceled) {
		return Canceled
	}
	return Transient
}

var (
	quotaHints = []string{"quota", "credit", "insufficient", "out of", "exceeded your", "plan limit",
		"usage limit", "monthly limit", "billing", "payment required", "balance", "no_more_credits", "budget_exceeded", "limit exceeded"}
	rateHints = []string{"rate limit", "rate_limit", "too many requests", "per minute", "per second",
		"concurrency", "slow down", "throttl"}
	authHints = []string{"api key", "api-key", "apikey", "unauthorized", "unauthorised", "invalid key",
		"invalid_api_key", "authentication", "not authorized", "revoked", "forbidden", "team_blocked", "disabled key"}
)

func has(body string, hints []string) bool {
	for _, h := range hints {
		if strings.Contains(body, h) {
			return true
		}
	}
	return false
}

// Classify maps an HTTP status and body to a Kind. Providers may override
// specific cases before calling this.
func Classify(status int, body string) Kind {
	b := strings.ToLower(body)
	switch {
	case status == 401:
		if has(b, rateHints) {
			return Rate
		}
		return Invalid
	case status == 402:
		return Quota
	case status == 403:
		switch {
		case has(b, quotaHints):
			return Quota
		case has(b, rateHints):
			return Rate
		case has(b, authHints):
			return Invalid
		}
		// Often a WAF / geo block rather than a bad key: short bench.
		return Rate
	case status == 429:
		if has(b, quotaHints) && !has(b, rateHints) {
			return Quota
		}
		return Rate
	case status == 432 || status == 433: // Tavily: key/plan limit, pay-as-you-go limit
		return Quota
	case status == 408 || status == 425 || status == 434 || status >= 500:
		return Transient
	case status >= 400:
		if has(b, quotaHints) {
			return Quota
		}
		return BadRequest
	}
	return Transient
}

// RetryAfter parses a Retry-After header (seconds or HTTP date).
func RetryAfter(h http.Header) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// Network wraps a transport error (timeout, DNS, reset).
func Network(provider string, err error) *Error {
	if errors.Is(err, context.Canceled) {
		return &Error{Provider: provider, Kind: Canceled, Message: "request canceled"}
	}
	msg := err.Error()
	if errors.Is(err, context.DeadlineExceeded) {
		msg = "timed out"
	}
	return &Error{Provider: provider, Kind: Transient, Message: msg}
}
