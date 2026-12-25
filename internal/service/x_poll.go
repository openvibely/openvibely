package service

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
)

var errXNoBearer = errors.New("app bearer token missing")

type xFallback struct {
	runtime *xRuntime
	reason  string
	retry   time.Time
	healthy bool
}

func (r *xRuntime) setFallback(reason string, retry time.Time, healthy bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if reason == "" {
		if r.fallbacks[r.c.ID].runtime == r {
			delete(r.fallbacks, r.c.ID)
		}
		return
	}
	if r.fallbacks == nil {
		r.fallbacks = make(map[string]xFallback)
	}
	r.fallbacks[r.c.ID] = xFallback{r, reason, retry, healthy}
}

// X returns newest first. Fetch the bounded window before advancing any
// receipts so a failed page cannot skip older mentions on the next pass.
func (r *xRuntime) pollMentions(ctx context.Context, lease string) error {
	cursor, _, err := r.db.Checkpoint(ctx, r.c.ID)
	if err != nil {
		return err
	}
	return r.pollMentionsFrom(ctx, lease, cursor)
}

// A stream event can advance the live checkpoint while recovery backs off.
// Keep the earlier cursor until the missed interval is covered or ages out.
type xGapRecovery struct {
	cursor  string
	expires time.Time
	delay   time.Duration
	retry   <-chan time.Time
}

func (g *xGapRecovery) schedule(err error) {
	next, delay := xRetryBackoff(g.delay, err)
	if err == nil || errors.Is(err, channel.ErrTerminal) || !next.Before(g.expires) {
		*g = xGapRecovery{}
		return
	}
	g.delay = delay
	g.retry = time.After(time.Until(next))
}

func (r *xRuntime) pollMentionsFrom(ctx context.Context, lease, cursor string) error {
	q := url.Values{"max_results": {"100"}, "tweet.fields": {"author_id,conversation_id,referenced_tweets,created_at,note_tweet"}}
	if xNumeric.MatchString(cursor) {
		q.Set("since_id", cursor)
	} else {
		q.Set("start_time", time.Now().UTC().Add(-5*time.Minute).Format(time.RFC3339))
	}
	type mention struct {
		XTweet
		Created time.Time `json:"created_at"`
	}
	var batch []mention
	check := func() error {
		enabled, err := r.db.XListening(ctx, r.c.ID)
		if err != nil {
			return err
		}
		if !enabled {
			return channel.ErrUnavailable
		}
		return nil
	}
	for page := 0; ; page++ {
		if page >= 8 {
			return channel.ErrUnavailable
		}
		g, t, err := r.token(ctx, r.c)
		if err != nil {
			return err
		}
		var result struct {
			Data []mention
			Meta struct {
				Next string `json:"next_token"`
			}
			Errors []any
		}
		if err = r.request(ctx, g, t, "GET", "/users/"+r.c.Account+"/mentions?"+q.Encode(), nil, &result, check); err != nil {
			return err
		}
		if len(result.Errors) > 0 {
			return channel.ErrUnavailable
		}
		batch = append(batch, result.Data...)
		if result.Meta.Next == "" || len(result.Data) == 0 || time.Since(result.Data[len(result.Data)-1].Created) > 5*time.Minute {
			break
		}
		q.Set("pagination_token", result.Meta.Next)
	}
	slices.Reverse(batch)
	var last string
	for _, m := range batch {
		if !xNumeric.MatchString(m.ID) || m.Created.IsZero() || time.Until(m.Created) > time.Minute {
			continue
		}
		last = m.ID
		if time.Since(m.Created) > 5*time.Minute {
			continue
		}
		if err := r.acceptStream(ctx, lease, m.XTweet); err != nil {
			return err
		}
	}
	// Accepted mentions already moved the checkpoint in the handoff transaction.
	// Include trailing rejections only after the entire batch was handled.
	if last != "" {
		return r.db.XAdvanceCheckpoint(ctx, r.c, lease, last)
	}
	return nil
}
