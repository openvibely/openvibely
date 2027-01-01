package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/httpretry"
)

// Keep the transport and timeouts of the supplied client. Only the managed
// installation's SDK sees this wrapper. The delivery queue owns retries.
func managedBotClient(base *http.Client) *http.Client {
	client := *base
	if client.Transport == nil {
		client.Transport = http.DefaultTransport
	}
	client.Transport = botRateLimitTransport{client.Transport}
	return &client
}

type botRateLimitTransport struct{ http.RoundTripper }

func (t botRateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	return botHTTPResponse(req.Context(), resp, err)
}

// Catch a confirmed rejection before an SDK can turn a missing header or
// undecodable body into an ambiguous send failure. Never replay a request here.
func botHTTPResponse(ctx context.Context, resp *http.Response, err error) (*http.Response, error) {
	if manualConnectionTest(ctx) {
		if err != nil {
			return nil, ErrConnectionTestNetwork
		}
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			if resp.Body != nil {
				resp.Body.Close()
			}
			return nil, channel.ErrAuthentication
		}
	}
	if err != nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		return resp, err
	}
	delay := httpretry.RetryAfter(resp.Header)
	if resp.Body != nil {
		defer resp.Body.Close()
		var body struct {
			RetryAfter float64 `json:"retry_after"` // Discord allows fractional seconds.
			Parameters struct {
				RetryAfter float64 `json:"retry_after"`
			} `json:"parameters"` // Telegram
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&body) == nil {
			// Honor the longer wait if both a header and a body are present.
			for _, seconds := range []float64{body.RetryAfter, body.Parameters.RetryAfter} {
				if wait := time.Duration(seconds * float64(time.Second)); wait > delay {
					delay = wait
				}
			}
		}
	}
	return nil, botRequestRetryAfter(ctx, delay)
}

func botRequestRetryAfter(ctx context.Context, delay time.Duration) channel.RetryAfter {
	if manualConnectionTest(ctx) {
		return channel.RetryAfter{Delay: delay}
	}
	return botRetryAfter(delay)
}

func botRetryAfter(delay time.Duration) channel.RetryAfter {
	if delay <= 0 {
		delay = defaultDeliveryRetryDelay
	}
	return channel.RetryAfter{Delay: delay}
}

// A throttled lookup is retryable. All other lookup failures still deny access.
func botLookupError(err error) error {
	if errors.Is(err, ErrConnectionTestNetwork) {
		return ErrConnectionTestNetwork
	}
	if errors.Is(err, channel.ErrAuthentication) {
		return channel.ErrAuthentication
	}
	var retry channel.RetryAfter
	if errors.As(err, &retry) {
		return retry
	}
	return channel.ErrUnavailable
}
