package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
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
func (r *xRuntime) joinStream(ctx context.Context, g persistence.XGrant, t xToken) error {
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
	// Only subscribe when the user-context listing confirms no existing match.
	var list struct {
		Data []xActivity
		Meta struct {
			Next string `json:"next_token"`
		}
	}
	err := r.request(ctx, g, t, "GET", "/activity/subscriptions?user_id="+r.c.Account, nil, &list, nil)

	if err != nil {
		return err
	}
	tag := "ov-" + r.c.ID
	matches := func(a xActivity) bool {
		return a.Event == "post.mention.create" && a.Filter.User == r.c.Account && a.Tag == tag && xNumeric.MatchString(a.ID) && a.Webhook == ""
	}
	found := false
	for _, a := range list.Data {
		if matches(a) {
			found = true
			r.subscription = a.ID
		}
	}
	if !found {
		if list.Meta.Next != "" {
			return channel.ErrTerminal
		}
		body := map[string]any{"event_type": "post.mention.create", "filter": map[string]string{"user_id": r.c.Account}, "tag": tag}
		var created struct {
			Data struct{ Subscription xActivity }
		}
		err = r.request(ctx, g, t, "POST", "/activity/subscriptions", body, &created, nil)
		if err != nil {
			return err
		}
		if !matches(created.Data.Subscription) {
			return channel.ErrTerminal
		}
		r.subscription = created.Data.Subscription.ID
	}
	if err := r.db.XSubscription(ctx, r.c, r.subscription); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s = r.streams[r.c.Scope]
	if s != nil && s.bearerID != r.bearerID {
		return errXTransport
	}
	if s == nil {
		streamCtx, cancel := context.WithCancel(context.Background())
		s = &xStream{bearerID: r.bearerID, members: map[string]*xRuntime{}, cancel: cancel}
		r.streams[r.c.Scope] = s
		go r.XAccounts.listen(streamCtx, s, g, app.Bearer)
	}
	s.members[r.c.Account] = r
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
	req, _ := http.NewRequestWithContext(ctx, "GET", xAPIBaseURL+"/2/activity/stream", nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	client := *x.client
	client.Timeout = 0
	watch := time.AfterFunc(90*time.Second, s.cancel)
	defer watch.Stop()
	res, err := client.Do(req)
	if err != nil {
		return
	}
	defer res.Body.Close()
	if err := x.recordRate(ctx, g, xStreamEndpoint, res); err != nil {
		failure = err
		return
	}
	if res.StatusCode >= 400 && res.StatusCode < 500 && res.StatusCode != 429 && res.StatusCode != 408 {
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
		watch.Reset(90 * time.Second)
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
		if r != nil && !a.Created.Before(time.Now().Add(-5*time.Minute)) && !a.Created.After(time.Now().Add(time.Minute)) && a.Tag == "ov-"+r.c.ID && a.Event == "post.mention.create" && xNumeric.MatchString(a.Payload.ID) {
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

// Only remove the subscription recorded for this connection.
func (x *XAccounts) unsubscribe(ctx context.Context, g persistence.XGrant, t xToken, revision int64) error {
	if g.Subscription == "" {
		return nil
	}
	if !xNumeric.MatchString(g.Subscription) {
		return channel.ErrConflict
	}
	c := g.C
	c.Revision = revision
	// Explicit retirement has already fenced local dispatch.
	if !g.C.Enabled || revision != g.C.Revision {
		g.C.Revision = 0
	}
	var result struct{ Data struct{ Deleted bool } }
	if err := x.request(ctx, g, t, "DELETE", "/activity/subscriptions/"+g.Subscription, nil, &result, nil); err != nil {
		return err
	}
	if !result.Data.Deleted {
		return channel.ErrConflict
	}
	return x.db.XSubscription(ctx, c, "")
}
