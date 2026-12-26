// Package httpretry provides dependency-free retry policy for external HTTP
// clients, including safe handling for streaming responses.
package httpretry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultMaxRetries = 6
	DefaultBaseDelay  = time.Second
	// DefaultMaxBackoff is the largest accepted server-directed wait.
	DefaultMaxBackoff    = 2 * time.Minute
	LocalBackoffCap      = 30 * time.Second
	StreamTurnMaxRetries = DefaultMaxRetries
)

type Policy struct {
	MaxRetries int
	// UnlimitedRetries ignores MaxRetries. Cancellation, replay safety and
	// the maximum acceptable wait still apply.
	UnlimitedRetries bool
	// LocalBackoffCap overrides the exponential cap before jitter.
	LocalBackoffCap time.Duration
	BaseDelay       time.Duration
	MaxBackoff      time.Duration
	After           func(time.Duration) <-chan time.Time
	OnRetry         func(RetryEvent)
	// WrapNetworkError lets a provider preserve its public typed errors.
	WrapNetworkError func(error) error
	// AllowReplay explicitly permits repeating an operation that may be
	// non-idempotent. It is false by default so generic callers cannot
	// accidentally duplicate POST side effects.
	AllowReplay bool
	// RetryableError may extend the default transient-error classification.
	RetryableError func(error) bool
	// RetryableResponse may extend the default transient response classification.
	RetryableResponse func(*http.Response) bool
	Now               func() time.Time
}

type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

type retryContextKey struct{}

type retryTimerContextKey struct{}

// WithRetryTimer overrides retry waiting for calls made with ctx, including
// nested provider retries. It lets integration tests advance retries without
// real backoff delays. Retry counts, classification and reported delays remain
// unchanged. Without an override, each policy uses its normal timer.
func WithRetryTimer(ctx context.Context, after func(time.Duration) <-chan time.Time) context.Context {
	return context.WithValue(ctx, retryTimerContextKey{}, after)
}

// Wait pauses between application-level retries, honoring cancellation and any
// timer override attached with WithRetryTimer.
func Wait(ctx context.Context, delay time.Duration) error {
	return wait(ctx, time.After, delay)
}

// RetryEvent describes a retry that will be attempted. Attempt is the
// one-based retry number (the initial request is not counted as a retry).
type RetryEvent struct {
	Attempt    int
	MaxRetries int
	Delay      time.Duration
	StatusCode int
	Err        error
}

// StreamTurnPolicy configures retries around a logical model turn. Callers
// rebuild the provider request from canonical turn state on every attempt, so
// provider-side history commits only successful attempts. Live callbacks from
// failed attempts may already have been emitted; callers own whether those
// visible/persisted deltas are appended, marked, or rolled back.
type StreamTurnPolicy struct {
	// MaxRetries overrides the default when positive.
	MaxRetries     int
	After          func(time.Duration) <-chan time.Time
	OnRetry        func(RetryEvent)
	RetryableError func(error) bool
	Recover        func(error) (bool, error)
}

// StreamError marks a failure that happened while consuming a successful HTTP
// streaming response, as opposed to while establishing the request.
type StreamError struct{ Err error }

func (e *StreamError) Error() string { return "stream read: " + e.Err.Error() }
func (e *StreamError) Unwrap() error { return e.Err }

func NewStreamError(err error) error {
	if err == nil {
		return nil
	}
	return &StreamError{Err: err}
}

// ResponseError preserves HTTP retry metadata after provider-specific code has
// consumed and closed a response body.
type ResponseError struct {
	StatusCode int
	Header     http.Header
	Err        error
	// NonRetryable preserves an explicit provider refusal to retry, even for 5xx.
	NonRetryable bool
}

func (e *ResponseError) Error() string { return e.Err.Error() }
func (e *ResponseError) Unwrap() error { return e.Err }

func NewResponseError(resp *http.Response, err error) error {
	if err == nil {
		return nil
	}
	if resp == nil {
		return err
	}
	return &ResponseError{StatusCode: resp.StatusCode, Header: resp.Header.Clone(), Err: err}
}

func DefaultPolicy() Policy {
	return Policy{
		MaxRetries: DefaultMaxRetries,
		BaseDelay:  DefaultBaseDelay,
		MaxBackoff: DefaultMaxBackoff,
		After:      time.After,
		Now:        time.Now,
	}
}

func IsRetryableStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusRequestTimeout,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		529: // Provider overloaded.
		return true
	default:
		return false
	}
}

func IsRetryableNetworkError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	// net/http wraps redirect and endpoint-policy failures in url.Error,
	// which implements net.Error even when its cause is permanent.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return IsRetryableNetworkError(urlErr.Err)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	// A plain provider refusal can mention a timeout or connection reset.
	if isNonRetryableRateLimitMessage(msg) {
		return false
	}
	for _, hint := range []string{"timeout", "timed out", "connection refused", "connection reset", "network is unreachable", "no such host", "broken pipe", "unexpected eof", "tls handshake"} {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	return false
}

// IsRetryableError recognizes transient transport and provider errors. It is
// intentionally conservative and is only acted on when replay is allowed.
func IsRetryableError(err error) bool {
	// A provider's explicit status takes precedence over network-related words
	// in its message, such as a 429 telling the caller to wait for a timeout.
	var responseErr *ResponseError
	if errors.As(err, &responseErr) {
		return !responseErr.NonRetryable && IsRetryableStatus(responseErr.StatusCode)
	}
	if IsRetryableNetworkError(err) {
		return true
	}
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	msg := strings.ToLower(err.Error())
	if isNonRetryableRateLimitMessage(msg) {
		return false
	}
	for _, hint := range []string{"overloaded", "temporar", "unavailable", "server error", "internal_error", "received from peer", "retry your request", "try again"} {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	for _, field := range strings.Fields(msg) {
		field = strings.Trim(field, "()[]{}:;,.\"")
		if code, parseErr := strconv.Atoi(field); parseErr == nil && IsRetryableStatus(code) {
			return true
		}
	}
	return false
}

func isNonRetryableRateLimitMessage(msg string) bool {
	for _, hint := range []string{"rate_limit", "rate limit", "too many requests", "usage limit", "exceeded your account", "insufficient_quota", "quota exceeded"} {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	return messageHasStatusCode(msg, http.StatusTooManyRequests)
}

func messageHasStatusCode(msg string, statusCode int) bool {
	want := strconv.Itoa(statusCode)
	for _, field := range strings.Fields(msg) {
		field = strings.Trim(field, "()[]{}:;,.\"'")
		if field == want {
			return true
		}
	}
	return false
}

// StreamTurnBackoff returns the shared jittered delay for a one-based retry.
func StreamTurnBackoff(retry int) time.Duration {
	return Backoff(retry-1, nil, DefaultBaseDelay)
}

func StreamTurnRetryDelay(retry int, err error, now ...time.Time) time.Duration {
	var responseErr *ResponseError
	if errors.As(err, &responseErr) {
		return Backoff(retry-1, &http.Response{Header: responseErr.Header}, DefaultBaseDelay, now...)
	}
	return StreamTurnBackoff(retry)
}

// IsConnectionSetupFailure reports whether the request failed before a stream
// was established. These failures consume the same budget as stream errors.
func IsConnectionSetupFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var streamErr *StreamError
	if errors.As(err, &streamErr) {
		return false
	}
	var responseErr *ResponseError
	if errors.As(err, &responseErr) {
		return false
	}
	if !IsRetryableNetworkError(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "send request") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "network is unreachable") ||
		strings.Contains(msg, "no such host") ||
		strings.Contains(msg, "tls handshake")
}

// DoStreamTurn retries a logical model turn using the shared stream retry
// policy. It is intended to wrap provider-specific request construction and
// parsing, while keeping retry count, backoff, Retry-After handling, and
// connection failure behavior consistent across providers. It does
// not buffer callbacks or enforce UI rollback; fn/callers decide live-output
// semantics.
func DoStreamTurn[T any](ctx context.Context, policy StreamTurnPolicy, fn func(context.Context) (T, error)) (T, error) {
	maxRetries := streamTurnNotifyPolicy(policy).MaxRetries
	if nested, _ := ctx.Value(retryContextKey{}).(bool); nested {
		maxRetries = 0
	}
	after := policy.After
	if after == nil {
		after = time.After
	}
	retryable := func(err error) bool {
		if IsRetryableError(err) {
			return true
		}
		return policy.RetryableError != nil && policy.RetryableError(err)
	}

	retries := 0
	for {
		if err := ctx.Err(); err != nil {
			var zero T
			return zero, err
		}
		attemptCtx := context.WithValue(ctx, retryContextKey{}, true)
		result, err := fn(attemptCtx)
		if err == nil {
			return result, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			var zero T
			return zero, ctxErr
		}
		if policy.Recover != nil && retries < maxRetries {
			recovered, recoverErr := policy.Recover(err)
			if recoverErr != nil {
				return result, recoverErr
			}
			if recovered {
				retries++
				continue
			}
		}
		if !retryable(err) {
			return result, err
		}

		if retries >= maxRetries {
			return result, err
		}
		retries++
		delay := StreamTurnRetryDelay(retries, err)
		if delay > DefaultMaxBackoff {
			return result, err
		}
		notify(streamTurnNotifyPolicy(policy), retries, delay, 0, err)
		if waitErr := wait(ctx, after, delay); waitErr != nil {
			var zero T
			return zero, waitErr
		}
	}
}

func streamTurnNotifyPolicy(policy StreamTurnPolicy) Policy {
	maxRetries := policy.MaxRetries
	if maxRetries <= 0 {
		maxRetries = StreamTurnMaxRetries
	}
	return Policy{
		MaxRetries:     maxRetries,
		After:          policy.After,
		OnRetry:        policy.OnRetry,
		RetryableError: policy.RetryableError,
	}
}

// Backoff caps exponential backoff before applying +/-10% jitter. Retry-After
// is a minimum, never truncated: callers reject waits above their limit.
func Backoff(retry int, resp *http.Response, baseDelay time.Duration, now ...time.Time) time.Duration {
	return Policy{BaseDelay: baseDelay}.Backoff(retry, resp, now...)
}

// Backoff computes a delay for a caller that schedules its own attempts.
func (p Policy) Backoff(retry int, resp *http.Response, now ...time.Time) time.Duration {
	if p.BaseDelay <= 0 {
		p.BaseDelay = DefaultBaseDelay
	}
	if p.LocalBackoffCap <= 0 {
		p.LocalBackoffCap = LocalBackoffCap
	}
	local := min(p.BaseDelay, p.LocalBackoffCap)
	for i := 0; i < retry && local < p.LocalBackoffCap; i++ {
		local += min(local, p.LocalBackoffCap-local)
	}
	jittered := float64(local) * (0.9 + rand.Float64()*0.2)
	if jittered >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	local = time.Duration(jittered)
	if resp != nil {
		return max(local, RetryAfter(resp.Header, now...))
	}
	return local
}

// RetryAfter parses the server's minimum wait without adding local backoff.
func RetryAfter(header http.Header, now ...time.Time) time.Duration {
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil && seconds > 0 {
		if seconds > math.MaxInt64/int64(time.Second) {
			return math.MaxInt64
		}
		return time.Duration(seconds) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(raw, "-") {
		return math.MaxInt64
	}
	if at, err := http.ParseTime(raw); err == nil {
		current := time.Now()
		if len(now) > 0 {
			current = now[0]
		}
		return max(0, at.Sub(current))
	}
	return 0
}

func (p Policy) exhausted(attempt int) bool {
	return !p.UnlimitedRetries && attempt >= p.MaxRetries
}

// RetryDelay lets event loops schedule a retry without blocking other work.
// The caller must first check that replay is safe. attempt starts at zero.
func (p Policy) RetryDelay(attempt int, err error) (time.Duration, bool) {
	p = normalize(p)
	if err == nil || p.exhausted(attempt) || !retryableError(p, err) {
		return 0, false
	}
	delay := backoffForError(attempt, err, p)
	return delay, delay <= p.MaxBackoff
}

// Do executes a fresh request for every attempt. It retries transient network
// errors and provider statuses, returning the final response unchanged for
// provider-specific error parsing.
func Do(ctx context.Context, client Doer, buildReq func() (*http.Request, error), policy Policy) (*http.Response, error) {
	policy = normalize(policy)
	if nested, _ := ctx.Value(retryContextKey{}).(bool); nested {
		policy.UnlimitedRetries = false
		policy.MaxRetries = 0
	}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := buildReq()
		if err != nil {
			return nil, fmt.Errorf("create request: %w", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if policy.exhausted(attempt) || !requestReplayable(req, policy) || !retryableError(policy, err) {
				if policy.WrapNetworkError != nil {
					err = policy.WrapNetworkError(err)
				}
				return nil, fmt.Errorf("send request: %w", err)
			}
			delay := policy.Backoff(attempt, nil, policy.Now())
			if delay > policy.MaxBackoff {
				if policy.WrapNetworkError != nil {
					err = policy.WrapNetworkError(err)
				}
				return nil, fmt.Errorf("send request: %w", err)
			}
			notify(policy, attempt+1, delay, 0, err)
			if err := wait(ctx, policy.After, delay); err != nil {
				return nil, err
			}
			continue
		}
		if !retryableResponse(policy, resp) || policy.exhausted(attempt) || !requestReplayable(req, policy) {
			return resp, nil
		}
		delay := policy.Backoff(attempt, resp, policy.Now())
		if delay > policy.MaxBackoff || delay < 0 {
			return resp, nil
		}
		drainAndClose(resp.Body)
		notify(policy, attempt+1, delay, resp.StatusCode, nil)
		if err := wait(ctx, policy.After, delay); err != nil {
			return nil, err
		}
	}
}

// DoStream retries a stream read only when the failed attempt emitted no text,
// thinking, or tool activity. This avoids replaying partial turns and tool calls.
func DoStream[T any](ctx context.Context, policy Policy, fn func(context.Context) (result T, observed bool, err error)) (T, error) {
	policy = normalize(policy)
	if nested, _ := ctx.Value(retryContextKey{}).(bool); nested {
		policy.UnlimitedRetries = false
		policy.MaxRetries = 0
	}
	for attempt := 0; ; attempt++ {
		// A streamed operation owns the retry budget. Any HTTP helper it calls
		// must make a single attempt so nested policies cannot multiply it.
		if err := ctx.Err(); err != nil {
			var zero T
			return zero, err
		}
		attemptCtx := context.WithValue(ctx, retryContextKey{}, true)
		result, observed, err := fn(attemptCtx)
		if err == nil {
			return result, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result, ctxErr
		}
		if observed || !policy.AllowReplay {
			return result, err
		}
		delay, retry := policy.RetryDelay(attempt, err)
		if !retry {
			return result, err
		}
		notify(policy, attempt+1, delay, 0, err)
		if err := wait(ctx, policy.After, delay); err != nil {
			var zero T
			return zero, err
		}
	}
}

func backoffForError(attempt int, err error, policy Policy) time.Duration {
	var responseErr *ResponseError
	if errors.As(err, &responseErr) {
		return policy.Backoff(attempt, &http.Response{StatusCode: responseErr.StatusCode, Header: responseErr.Header}, policy.Now())
	}
	return policy.Backoff(attempt, nil, policy.Now())
}

func normalize(policy Policy) Policy {
	if policy.MaxRetries < 0 {
		policy.MaxRetries = 0
	}
	if policy.BaseDelay <= 0 {
		policy.BaseDelay = DefaultBaseDelay
	}
	if policy.MaxBackoff <= 0 {
		policy.MaxBackoff = DefaultMaxBackoff
	}
	if policy.After == nil {
		policy.After = time.After
	}
	if policy.Now == nil {
		policy.Now = time.Now
	}
	return policy
}

func retryableError(policy Policy, err error) bool {
	if IsRetryableError(err) {
		return true
	}
	return policy.RetryableError != nil && policy.RetryableError(err)
}

func retryableResponse(policy Policy, resp *http.Response) bool {
	if resp == nil {
		return false
	}
	if IsRetryableStatus(resp.StatusCode) {
		return true
	}
	return policy.RetryableResponse != nil && policy.RetryableResponse(resp)
}

func requestReplayable(req *http.Request, policy Policy) bool {
	if policy.AllowReplay || strings.TrimSpace(req.Header.Get("Idempotency-Key")) != "" {
		return true
	}
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete, http.MethodOptions, http.MethodTrace:
		return true
	default:
		return false
	}
}

func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
	_ = body.Close()
}

func notify(policy Policy, attempt int, delay time.Duration, statusCode int, err error) {
	if policy.OnRetry != nil {
		policy.OnRetry(RetryEvent{Attempt: attempt, MaxRetries: policy.MaxRetries, Delay: delay, StatusCode: statusCode, Err: err})
	}
}

func wait(ctx context.Context, after func(time.Duration) <-chan time.Time, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if override, ok := ctx.Value(retryTimerContextKey{}).(func(time.Duration) <-chan time.Time); ok && override != nil {
		after = override
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-after(delay):
		return nil
	}
}
