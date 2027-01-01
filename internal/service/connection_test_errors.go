package service

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/httpretry"
)

// Test and Save verify credentials once. A provider that didn't supply a wait time must not
// appear to have specified the delivery queue's default backoff.
type manualConnectionTestKey struct{}

func withManualConnectionTest(ctx context.Context) context.Context {
	return context.WithValue(ctx, manualConnectionTestKey{}, true)
}

func manualConnectionTest(ctx context.Context) bool {
	return ctx.Value(manualConnectionTestKey{}) == true
}

var (
	ErrConnectionTestNetwork   = errors.New("connection test network failure")
	ErrConnectionTestTemporary = errors.New("connection test temporarily unavailable")
	ErrSlackMissingScope       = errors.New("A required Slack permission is missing. Check your Slack app permissions.")
	ErrSlackAppScope           = errors.New("The Slack app-level token needs the connections:write permission. Update the token in your Slack app settings.")
)

// Only return known categories to the account dialog. Provider errors can
// contain request URLs, credentials and arbitrary response text.
func githubTestError(err error) error {
	var resp *httpretry.ResponseError
	if errors.As(err, &resp) {
		wait := httpretry.RetryAfter(resp.Header)
		exhausted := resp.Header.Get("X-RateLimit-Remaining") == "0"
		switch {
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden && (exhausted || wait > 0):
			if reset, e := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); e == nil && exhausted {
				if remaining := time.Until(time.Unix(reset, 0)); remaining > wait {
					wait = remaining
				}
			}
			return channel.RetryAfter{Delay: wait}
		case resp.StatusCode == http.StatusUnauthorized:
			return channel.ErrAuthentication
		case resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout:
			return ErrConnectionTestTemporary
		}
	}
	var network net.Error
	if errors.As(err, &network) {
		return ErrConnectionTestNetwork
	}
	return channel.ErrUnavailable
}

func mailboxTestError(err, fallback error) error {
	var retry channel.RetryAfter
	var network net.Error
	var smtp *textproto.Error
	switch {
	case errors.As(err, &retry):
		return retry
	case errors.As(err, &network):
		return ErrConnectionTestNetwork
	}
	// IMAP LOGIN can return an untyped rejection. Match explicit throttling
	// before login failures, since the server may mention both.
	text := strings.ToLower(err.Error())
	for _, marker := range []string{"rate limit", "too many requests", "too many connections", "too many attempts", "too many login", "too many authentication", "too many failed"} {
		if strings.Contains(text, marker) {
			return channel.RetryAfter{}
		}
	}
	if errors.As(err, &smtp) {
		if smtp.Code == 535 {
			return channel.ErrAuthentication
		}
		if smtp.Code >= 400 && smtp.Code < 500 {
			return ErrConnectionTestTemporary
		}
	}
	if strings.Contains(text, "temporarily unavailable") || strings.Contains(text, "try again later") {
		return ErrConnectionTestTemporary
	}
	if errors.Is(err, channel.ErrAuthentication) || errors.Is(emailLoginError(err), channel.ErrAuthentication) {
		return channel.ErrAuthentication
	}
	return fallback
}
