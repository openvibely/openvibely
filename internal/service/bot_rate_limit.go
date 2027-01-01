package service

import (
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
	return botHTTPResponse(t.RoundTripper.RoundTrip(req))
}

// Catch a confirmed rejection before an SDK can turn a missing header or
// undecodable body into an ambiguous send failure. Never replay a request here.
func botHTTPResponse(resp *http.Response, err error) (*http.Response, error) {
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
	return nil, botRetryAfter(delay)
}

func botRetryAfter(delay time.Duration) channel.RetryAfter {
	if delay <= 0 {
		delay = defaultDeliveryRetryDelay
	}
	return channel.RetryAfter{Delay: delay}
}

// A throttled lookup is retryable. All other lookup failures still deny access.
func botLookupError(err error) error {
	var retry channel.RetryAfter
	if errors.As(err, &retry) {
		return retry
	}
	return channel.ErrUnavailable
}
