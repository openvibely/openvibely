package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/httpclient"
	"github.com/openvibely/openvibely/internal/httpretry"
	"github.com/openvibely/openvibely/internal/persistence"
)

type xStream struct {
	bearerID  string
	connected bool
	members   map[string]*xRuntime
	cancel    context.CancelFunc
}
type xActivity struct {
	Created time.Time `json:"created_at"`
	Event   string    `json:"event_type"`
	Filter  struct {
		User string `json:"user_id"`
	} `json:"filter"`
	Tag     string `json:"tag"`
	Payload XTweet `json:"payload"`
	ID      string `json:"subscription_id"`
	Webhook string `json:"webhook_id"`
}

var errXBearerChanged = errors.New("X app bearer changed")

// Detach the whole old stream before waking any member. Otherwise the first
// account to rejoin could attach to the old bearer while others are leaving.
func (x *XAccounts) resetBearer(c channel.Connection, oldID string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	wake := func(r *xRuntime) {
		select {
		case r.ended <- errXBearerChanged:
		default:
		}
	}
	if s := x.streams[c.Scope]; s != nil && s.bearerID == oldID {
		delete(x.streams, c.Scope)
		s.cancel()
		for _, r := range s.members {
			wake(r)
		}
		clear(s.members)
	}
	for _, f := range x.fallbacks {
		r := f.runtime
		if r.c.Scope == c.Scope && r.c.OwnerID == c.OwnerID && r.bearerID == oldID {
			wake(r)
		}
	}
}

func (r *xRuntime) leaveStream() {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.streams[r.c.Scope]
	if s == nil || s.members[r.c.Account] != r {
		return
	}
	delete(s.members, r.c.Account)
	if len(s.members) == 0 {
		s.cancel()
		delete(r.streams, r.c.Scope)
	}
}
func (r *xRuntime) joinStream(ctx context.Context, g persistence.XGrant, t xToken, catchUp bool) error {
	r.mu.Lock()
	s := r.streams[r.c.Scope]
	active := s != nil && s.members[r.c.Account] == r
	r.mu.Unlock()
	if active {
		return nil
	}
	var app xApp
	if r.unseal(appLabel(r.c), g.App, &app) != nil {
		return channel.ErrTerminal
	}
	r.mu.Lock()
	r.bearerID = xDigest(app.Bearer)
	r.mu.Unlock()
	if app.Bearer == "" {
		return errXNoBearer
	}
	// A restart during a stream cooldown should go straight to polling.
	if s == nil {
		if err := r.checkRate(ctx, g, xStreamEndpoint); err != nil {
			return err
		}
	}
	id, pages, err := r.findSubscription(ctx, g, t)
	if err != nil {
		return err
	}
	charges := pages + 1 // Subscription lookups and one mention.
	if catchUp {
		charges++ // At least one request to check for missed mentions.
	}
	// Use the stream decision made at join time. If setup fails earlier,
	// estimate whether opening a stream would still be necessary.
	joined := false
	defer func() {
		if !joined {
			r.mu.Lock()
			if r.streams[r.c.Scope] == nil {
				charges++
			}
			r.mu.Unlock()
		}
		r.warnStreamCap(ctx, g, charges)
	}()
	if id == "" {
		charges++ // Create the subscription.
		body := map[string]any{"event_type": "post.mention.create", "filter": map[string]string{"user_id": r.c.Account}, "tag": "ov-" + r.c.ID}
		var created struct {
			Data struct{ Subscription xActivity }
		}
		err = r.request(ctx, g, t, "POST", "/activity/subscriptions", body, &created, func() error {
			return r.db.XSubscription(ctx, r.c, xSubscriptionPending)
		})
		if err != nil {
			return err
		}
		if !created.Data.Subscription.matches(r.c) || !xNumeric.MatchString(created.Data.Subscription.ID) {
			return channel.ErrTerminal
		}
		id = created.Data.Subscription.ID
	}
	if err := r.db.XSubscription(ctx, r.c, id); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s = r.streams[r.c.Scope]
	if s != nil && s.bearerID != r.bearerID {
		return errXTransport
	}
	if s == nil {
		charges++ // Open the shared stream.
		streamCtx, cancel := context.WithCancel(context.Background())
		s = &xStream{bearerID: r.bearerID, members: map[string]*xRuntime{}, cancel: cancel}
		r.streams[r.c.Scope] = s
		go r.XAccounts.listen(streamCtx, s, g, app.Bearer)
	}
	s.members[r.c.Account] = r
	joined = true
	if s.connected {
		r.signalConnected()
	}
	return nil
}
func (x *XAccounts) listen(ctx context.Context, s *xStream, g persistence.XGrant, bearer string) {
	failure := errXTransport
	defer func() {
		x.mu.Lock()
		for _, r := range s.members {
			select {
			case r.ended <- failure:
			default:
			}
		}
		defer x.mu.Unlock()
		if x.streams[g.C.Scope] == s {
			delete(x.streams, g.C.Scope)
		}
		s.cancel()
	}()
	if err := x.checkRate(ctx, g, xStreamEndpoint); err != nil {
		failure = err
		return
	}
	if err := x.reserve(ctx, g); err != nil {
		failure = err
		return
	}
	streamCtx, touch, stop := httpclient.WithActivityTimeout(ctx, httpclient.XStreamIdleTimeout)
	defer stop()
	req, _ := http.NewRequestWithContext(streamCtx, "GET", xAPIBaseURL+"/2/activity/stream", nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	client := *x.client
	client.Timeout = 0
	res, err := client.Do(req)
	if err != nil {
		if streamCtx.Err() == nil && !httpretry.IsRetryableNetworkError(err) {
			failure = channel.ErrTerminal
		}
		return
	}
	defer res.Body.Close()
	if err := x.recordRate(ctx, g, xStreamEndpoint, res); err != nil {
		failure = err
		return
	}
	if res.StatusCode >= 400 && !httpretry.IsRetryableStatus(res.StatusCode) {
		failure = channel.ErrTerminal
	}
	if res.StatusCode == 401 || res.StatusCode == 403 {
		failure = errXStreamDenied
	}
	if res.StatusCode != 200 {
		return
	}
	x.mu.Lock()
	s.connected = true
	for _, r := range s.members {
		r.signalConnected()
	}
	x.mu.Unlock()
	scan := bufio.NewScanner(res.Body)
	scan.Buffer(nil, 1<<20)
	for scan.Scan() {
		touch(httpclient.XStreamIdleTimeout)
		var line struct{ Data xActivity }
		if len(bytes.TrimSpace(scan.Bytes())) == 0 {
			continue
		}
		if json.Unmarshal(scan.Bytes(), &line) != nil || line.Data.Event == "" {
			return
		}
		a := line.Data
		x.mu.Lock()
		r := s.members[a.Filter.User]
		x.mu.Unlock()
		if r != nil && r.validMentionTime(a.Created) && a.Tag == "ov-"+r.c.ID && a.Event == "post.mention.create" && xNumeric.MatchString(a.Payload.ID) {
			// Apply backpressure outside the shared stream lock. Finish saving a
			// frame already read even if the stream is concurrently closing.
			save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			err := r.stageMention(save, a)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// X subscription IDs are numeric. A nonempty marker keeps the existing
// cleanup worker responsible until the creation outcome is known.
const xSubscriptionPending = "pending"

func (a xActivity) matches(c channel.Connection) bool {
	return a.Event == "post.mention.create" && a.Filter.User == c.Account && a.Tag == "ov-"+c.ID && a.Webhook == ""
}

func (x *XAccounts) findSubscription(ctx context.Context, g persistence.XGrant, t xToken) (string, int64, error) {
	q := url.Values{"user_id": {g.C.Account}}
	seen := map[string]bool{}
	for page := int64(1); ; page++ {
		var list struct {
			Data   []xActivity
			Errors []json.RawMessage
			Meta   struct {
				Next string `json:"next_token"`
			}
		}
		if err := x.request(ctx, g, t, "GET", "/activity/subscriptions?"+q.Encode(), nil, &list, nil); err != nil {
			return "", page, err
		}
		if len(list.Errors) > 0 || list.Data == nil {
			return "", page, errXTransport
		}
		for _, a := range list.Data {
			if a.matches(g.C) {
				if !xNumeric.MatchString(a.ID) {
					return "", page, errXTransport
				}
				return a.ID, page, nil
			}
		}
		next := list.Meta.Next
		if next == "" {
			return "", page, nil
		}
		if seen[next] {
			return "", page, errXTransport
		}
		seen[next] = true
		q.Set("pagination_token", next)
	}
}

var errXSubscriptionNotFound = errors.New("X subscription not found")

// Only remove the subscription recorded for this connection.
func (x *XAccounts) unsubscribe(ctx context.Context, g persistence.XGrant, t xToken, revision int64) error {
	if g.Subscription == "" {
		return nil
	}
	c := g.C
	c.Revision = revision
	// Explicit retirement has already fenced local dispatch.
	if !g.C.Enabled || revision != g.C.Revision {
		g.C.Revision = 0
	}
	lookup := func() (string, error) {
		probe := g
		probe.C.Revision = 0 // Cleanup may run after retirement or at the spending cap.
		probe.Subscription = xSubscriptionPending
		id, _, err := x.findSubscription(ctx, probe, t)
		if err == nil && id != g.Subscription {
			err = x.db.XSubscription(ctx, c, id)
		}
		return id, err
	}
	if g.Subscription == xSubscriptionPending {
		id, err := lookup()
		if err != nil || id == "" {
			return err
		}
		g.Subscription = id
	}
	if !xNumeric.MatchString(g.Subscription) {
		return channel.ErrConflict
	}
	var result struct{ Data struct{ Deleted bool } }
	if err := x.request(ctx, g, t, "DELETE", "/activity/subscriptions/"+g.Subscription, nil, &result, nil); err != nil {
		if !errors.Is(err, errXSubscriptionNotFound) {
			return err
		}
		// The previous DELETE may have succeeded without a response. Only a
		// complete listing can confirm absence. Retry a matching ID with backoff.
		id, lookupErr := lookup()
		if lookupErr != nil || id == "" {
			return lookupErr
		}
		return err
	}
	if !result.Data.Deleted {
		return channel.ErrConflict
	}
	return x.db.XSubscription(ctx, c, "")
}
