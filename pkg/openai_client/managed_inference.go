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

// A refused request has not consumed the key. Keep the same turn and key while
// waiting, so completed tool calls are never repeated to recover model credit.
func (c *Client) doCompletionsRequest(ctx context.Context, endpoint string, build func() (*http.Request, error), opts *CompletionsOptions) (*http.Response, error) {
	notified := false
	for {
		resp, err := c.doWithOAuthRecovery(ctx, endpoint, c.oauthUnauthorizedHandler != nil, build)
		if err != nil || !opts.ManagedInference || (resp.StatusCode != 402 && resp.StatusCode != 429) {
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
				Code      string
				Retryable bool
			}
		}
		if json.Unmarshal(body, &failure) != nil {
			return resp, nil
		}
		delay := 15 * time.Second
		switch {
		case resp.StatusCode == 402 && failure.Error.Code == "insufficient_allowance":
			if !notified && opts.OnCreditWait != nil {
				opts.OnCreditWait()
				notified = true
			}
		case resp.StatusCode == 429 && failure.Error.Retryable:
			delay = httpretry.Backoff(0, resp, time.Second)
		default:
			return resp, nil
		}
		resp.Body.Close()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}
