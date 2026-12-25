package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strings"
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

var errXInvalidPage = errors.New("X rejected the mention pagination token")

// Preserve the exact query across restarts, including the initial start_time
// when there was no since_id. Stream handoffs can advance the live cursor.
type xPollState struct {
	Since, Start, Token, Newest string
}

func (r *xRuntime) pollMentions(ctx context.Context, lease string) error {
	return r.pollMentionsFrom(ctx, lease, nil)
}

// A stream event can advance the live checkpoint while recovery backs off.
// Keep the earlier cursor until the missed interval is covered.
type xGapRecovery struct {
	cursor string
	active bool
	delay  time.Duration
	retry  <-chan time.Time
}

// Pin the first request before live handoffs resume. A failure before the
// first response has no page token to save, even though the gap is still open.
func (r *xRuntime) pinRecovery(ctx context.Context, lease string) (string, error) {
	cursor, saved, err := r.db.Checkpoint(ctx, r.c.ID)
	if err != nil || strings.HasPrefix(saved, "x-poll:") {
		return cursor, err
	}
	state := xPollState{Since: cursor}
	if cursor == "" && r.opts.ConnectedAt.IsZero() {
		if start, ok := strings.CutPrefix(saved, "x-start:"); ok {
			state.Start = start
		} else {
			state.Start = time.Now().UTC().Format(time.RFC3339)
		}
	}
	return cursor, r.savePollState(ctx, lease, &state)
}

func (g *xGapRecovery) schedule(err error) {
	next, delay := xRetryBackoff(g.delay, err)
	if err == nil || errors.Is(err, channel.ErrTerminal) {
		*g = xGapRecovery{}
		return
	}
	g.delay = delay
	g.retry = time.After(time.Until(next))
}

func (r *xRuntime) pollMentionsFrom(ctx context.Context, lease string, recoveryCursor *string) error {
	cursor, saved, err := r.db.Checkpoint(ctx, r.c.ID)
	if err != nil {
		return err
	}
	if recoveryCursor != nil {
		cursor = *recoveryCursor
	}
	state := xPollState{Since: cursor}
	if start, ok := strings.CutPrefix(saved, "x-start:"); ok {
		state.Start = start
	} else if data, ok := strings.CutPrefix(saved, "x-poll:"); ok {
		if err := json.Unmarshal([]byte(data), &state); err != nil {
			return err
		}
	}
	if err := r.pollMentionBatch(ctx, lease, &state, saved != ""); err != nil {
		return err
	}
	// A continuation only fetches older mentions. During reconnect, also
	// cover arrivals since its first page, even if the live cursor moved on.
	if recoveryCursor != nil && state.Token != "" {
		state = xPollState{Since: state.Newest}
		if err := r.savePollState(ctx, lease, &state); err != nil {
			return err
		}
		if err := r.pollMentionBatch(ctx, lease, &state, true); err != nil {
			return err
		}
	}
	if state.Newest == "" && state.Start != "" && r.opts.ConnectedAt.IsZero() {
		// Unlike an interrupted page, a start time can yield to a live checkpoint.
		return r.db.XSavePoll(ctx, r.c, lease, "", "x-start:"+state.Start)
	}
	if state.Newest != "" || saved != "" {
		return r.db.XSavePoll(ctx, r.c, lease, state.Newest, "")
	}
	return nil
}

func (r *xRuntime) savePollState(ctx context.Context, lease string, state *xPollState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return r.db.XSavePoll(ctx, r.c, lease, "", "x-poll:"+string(data))
}

// A mixed response can include a deleted or protected post alongside valid
// mentions. Leave unknown failures retryable, including malformed error details.
func xUnavailableResource(raw json.RawMessage) bool {
	var problem struct {
		Type       string
		Status     int
		ResourceID string `json:"resource_id"`
	}
	if json.Unmarshal(raw, &problem) != nil {
		return false
	}
	return problem.Status == 404 || problem.Status == 410 ||
		strings.HasSuffix(problem.Type, "/resource-not-found") ||
		(problem.ResourceID != "" && strings.HasSuffix(problem.Type, "/not-authorized-for-resource"))
}

func (r *xRuntime) validMentionTime(created time.Time) bool {
	return !created.IsZero() && !created.Before(r.opts.ConnectedAt) && time.Until(created) <= time.Minute
}

func (r *xRuntime) pollMentionBatch(ctx context.Context, lease string, state *xPollState, saved bool) error {
	q := url.Values{"max_results": {"100"}, "tweet.fields": {"author_id,conversation_id,referenced_tweets,created_at,note_tweet"}}
	if xNumeric.MatchString(state.Since) {
		q.Set("since_id", state.Since)
	} else {
		if state.Start == "" {
			start := r.opts.ConnectedAt
			if start.IsZero() {
				// Older connections without a checkpoint have no recorded setup date.
				// Pin the first query even when it returns no mentions.
				state.Start = time.Now().UTC().Format(time.RFC3339)
				if err := r.db.XSavePoll(ctx, r.c, lease, "", "x-start:"+state.Start); err != nil {
					return err
				}
			} else {
				state.Start = start.Format(time.RFC3339)
			}
		}
		q.Set("start_time", state.Start)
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
	token := state.Token
	seen := map[string]bool{token: true}
	restarted := false
	var pageErr error
	var retryToken string
	var partial bool
	for {
		if token != "" {
			q.Set("pagination_token", token)
		} else {
			q.Del("pagination_token")
		}
		g, t, err := r.token(ctx, r.c)
		if err != nil {
			pageErr = err
			break
		}
		var result struct {
			Data []mention
			Meta struct {
				Next string `json:"next_token"`
			}
			Errors []json.RawMessage
		}
		if err = r.request(ctx, g, t, "GET", "/users/"+r.c.Account+"/mentions?"+q.Encode(), nil, &result, check); err != nil {
			if errors.Is(err, errXInvalidPage) {
				token = ""
				state.Token = ""
				if !restarted {
					restarted = true
					partial = false
					clear(seen)
					continue
				}
			}
			pageErr = err
			break
		}
		// Keep paging, but resume at the earliest unresolved page on retry.
		// The first page has an empty token, so track its presence separately.
		for _, problem := range result.Errors {
			if !partial && !xUnavailableResource(problem) {
				retryToken, partial = token, true
			}
		}
		batch = append(batch, result.Data...)
		token = result.Meta.Next
		if token == "" {
			break
		}
		if seen[token] {
			token = ""
			pageErr = errXInvalidPage
			break
		}
		seen[token] = true
	}
	if partial {
		token = retryToken
		if pageErr == nil {
			pageErr = channel.ErrUnavailable
		}
	}
	// Pin the original query before any partial handoff advances the live ID.
	// Save the continuation only once every fetched post has been handled.
	if pageErr != nil && len(batch) > 0 {
		if err := r.savePollState(ctx, lease, state); err != nil {
			return err
		}
	}
	// Restarting an expired continuation can return overlapping pages.
	sort.Slice(batch, func(i, j int) bool { return xTweetIDLess(batch[i].ID, batch[j].ID) })
	last := state.Newest
	var previous string
	for _, m := range batch {
		if !xNumeric.MatchString(m.ID) || !r.validMentionTime(m.Created) {
			continue
		}
		if previous == m.ID {
			continue
		}
		previous = m.ID
		if xTweetIDLess(last, m.ID) {
			last = m.ID
		}
		if err := r.acceptStream(ctx, lease, m.XTweet); err != nil {
			return err
		}
	}
	if pageErr != nil {
		if len(batch) > 0 || saved || token != "" {
			state.Token, state.Newest = token, last
			if err := r.savePollState(ctx, lease, state); err != nil {
				return err
			}
		}
		return pageErr
	}
	state.Newest = last
	return nil
}
