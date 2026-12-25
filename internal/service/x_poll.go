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
	"github.com/openvibely/openvibely/internal/persistence"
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

const xPollPrefix = "x-poll:"

// Preserve the exact query across restarts, including the initial start_time
// when there was no since_id. Stream handoffs can advance the live cursor.
type xPollState struct {
	Since, Start, Token, Newest string
	// Handled also includes staged IDs so overlapping pages enqueue each ID once.
	Handled  map[string]bool `json:",omitempty"`
	Pending  []string        `json:",omitempty"`
	Complete bool            `json:",omitempty"`
}

func (r *xRuntime) pollMentions(ctx context.Context, lease string) error {
	return r.pollMentionsFrom(ctx, lease, nil)
}

// A stream event can advance the live checkpoint while recovery backs off.
// Keep the earlier cursor until the missed interval is covered.
type xGapRecovery struct {
	cursor  string
	active  bool
	attempt int
	retry   <-chan time.Time
}

// Pin the first request before live handoffs resume. A failure before the
// first response has no page token to save, even though the gap is still open.
func (r *xRuntime) pinRecovery(ctx context.Context, lease string) (string, error) {
	cursor, saved, err := r.db.Checkpoint(ctx, r.c.ID)
	if err != nil || strings.HasPrefix(saved, xPollPrefix) {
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
	delay, retry := xRetryWait(g.attempt, err)
	if !retry {
		*g = xGapRecovery{}
		return
	}
	g.attempt++
	g.retry = time.After(delay)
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
	} else if data, ok := strings.CutPrefix(saved, xPollPrefix); ok {
		if err := json.Unmarshal([]byte(data), &state); err != nil {
			return err
		}
	}
	resuming := state.Token != "" || state.Complete
	if err := r.drainPoll(ctx, lease, &state); err != nil {
		return err
	}
	if !state.Complete {
		if err := r.pollMentionBatch(ctx, lease, &state, saved != ""); err != nil {
			return err
		}
	}
	// A continuation only fetches older mentions. During reconnect, also
	// cover arrivals since its first page, even if the live cursor moved on.
	if recoveryCursor != nil && resuming {
		state = xPollState{Since: state.Newest, Newest: state.Newest}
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
	return r.db.XSavePoll(ctx, r.c, lease, state.Newest, xPollPrefix+string(data))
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
	if state.Handled == nil {
		state.Handled = make(map[string]bool)
	}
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
		var page []persistence.XMention
		for _, m := range result.Data {
			if !xNumeric.MatchString(m.ID) || !r.validMentionTime(m.Created) || state.Handled[m.ID] {
				continue
			}
			state.Handled[m.ID] = true
			state.Pending = append(state.Pending, m.ID)
			if xTweetIDLess(state.Newest, m.ID) {
				state.Newest = m.ID
			}
			page = append(page, persistence.XMention{ID: m.ID, Sealed: r.seal(grantLabel(r.c)+"/mention/"+m.ID, m.XTweet)})
		}
		token = result.Meta.Next
		if token != "" && seen[token] {
			// A repeated token ends this batch without replaying earlier pages.
			token = ""
		}
		state.Token = token
		if partial {
			state.Token = retryToken
		}
		state.Complete = token == "" && !partial && pageErr == nil
		if len(state.Pending) > 0 || state.Token != "" {
			data, err := json.Marshal(state)
			if err != nil {
				return err
			}
			if err := r.db.XStagePoll(ctx, r.c, lease, xPollPrefix+string(data), page); err != nil {
				return err
			}
			saved = true
		}
		if token == "" {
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
	if err := r.drainPoll(ctx, lease, state); err != nil {
		return err
	}
	if pageErr != nil && (saved || token != "") {
		state.Token = token
		if err := r.savePollState(ctx, lease, state); err != nil {
			return err
		}
	}
	return pageErr
}

// Pending contains IDs only. Receipts and rejected mentions remove their inbox
// rows, so resuming after a budget pause skips them without another reservation.
func (r *xRuntime) drainPoll(ctx context.Context, lease string, state *xPollState) error {
	sort.Slice(state.Pending, func(i, j int) bool { return xTweetIDLess(state.Pending[i], state.Pending[j]) })
	for _, id := range state.Pending {
		m, err := r.db.XPollMention(ctx, r.c.ID, lease, id)
		if err != nil {
			return err
		}
		if m.Seq != 0 {
			if err := r.consumeMention(ctx, lease, m); err != nil {
				return err
			}
		}
	}
	state.Pending = nil
	return nil
}
