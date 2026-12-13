package openaiclient

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/openvibely/openvibely/internal/httpretry"
)

// Only an explicit false overrides the shared HTTP retry policy. Missing, null,
// or malformed fields must not turn a temporary gateway failure into a refusal.
func managedInferenceRetryRefused(body []byte) bool {
	var failure struct {
		Error struct {
			Retryable *bool `json:"retryable"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &failure) == nil && failure.Error.Retryable != nil && !*failure.Error.Retryable
}

// Retry temporary concurrency refusals after the provider-directed delay.
// Credit failures return immediately through the normal HTTP error path.
func (c *Client) doCompletionsRequest(ctx context.Context, endpoint string, build func() (*http.Request, error), opts *CompletionsOptions) (*http.Response, error) {
	for {
		resp, err := c.doWithOAuthRecovery(ctx, endpoint, c.oauthUnauthorizedHandler != nil, build)
		if err != nil || !opts.ManagedInference || resp.StatusCode != http.StatusTooManyRequests {
			return resp, err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		var failure struct {
			Error struct {
				Retryable bool
			}
		}
		if json.Unmarshal(body, &failure) != nil {
			return resp, nil
		}
		if !failure.Error.Retryable {
			return resp, nil
		}
		delay := httpretry.Backoff(0, resp, time.Second)
		resp.Body.Close()
		if err := httpretry.Wait(ctx, delay); err != nil {
			return nil, err
		}
	}
}
