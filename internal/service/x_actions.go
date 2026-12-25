package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/pkg/attachment"
)

// Public post interactions carry both the reviewed author (Target) and post
// (Thread). Never use the claimed author without an authenticated lookup.
type XAction struct {
	OperationID string   `json:"operation_id,omitempty"`
	Connection  string   `json:"connection_id"`
	Operation   string   `json:"operation"`
	User        string   `json:"user_id"`
	Post        string   `json:"post_id"`
	Text        string   `json:"text"`
	Parts       []string `json:"parts"`
	Media       string   `json:"media"`
}

func (r *ChannelMessageRouter) XAction(ctx context.Context, project string, in XAction) channel.Result {
	fail := channel.Result{Blocked: true}
	if r == nil || r.connections == nil || r.requireProject(ctx, project, authz.Edit) != nil {
		return fail
	}
	work, err := r.workOrigin(ctx)
	if err != nil || work.ConnectionID != "" && work.Project != project {
		return fail
	}
	if work.Provider == "x" {
		if in.Connection != "" && work.ConnectionID != in.Connection {
			return fail
		}
		in.Connection = work.ConnectionID
	}
	o, err := r.connections.Resolve(ctx, project, "x", in.Connection)
	if err != nil || o.Assignment == 0 {
		return fail
	}
	p, _ := models.PrincipalFromContext(ctx)
	o.Principal = p.UserID
	if o.Principal == "" && r.authOff {
		o.Principal = models.BootstrapUserID
	}
	if work.Provider == "x" {
		saved, ok := work.WithCurrentRevision(o)
		if !ok || saved.Principal != o.Principal {
			return fail
		}
		o = saved
	}
	a := channel.Action{Origin: o, OperationID: in.OperationID, Operation: in.Operation, Kind: "account", Target: "me", Body: in.Text}
	switch in.Operation {
	case "timeline", "search", "bookmarks":
	case "bookmark", "unbookmark", "quote", "repost", "follow", "unfollow":
		a.Kind = "public"
		a.Target = in.User
		a.Thread = in.Post
	case "media":
		a.Media = []string{in.Media}
	case "thread":
		b, _ := json.Marshal(in.Parts)
		a.Body = string(b)
	case "reply":
		if in.Post != o.Parent || o.Parent == "" {
			return fail
		}
		a.Target = o.Conversation
		a.Thread = o.Parent
	default:
		return fail
	}
	return r.sendBound(ctx, a, nil)
}
func ExecuteXTool(ctx context.Context, r *ChannelMessageRouter, project, name string, raw json.RawMessage) (string, error) {
	var in XAction
	if json.Unmarshal(raw, &in) != nil {
		return "", channel.ErrUnavailable
	}
	allowed := map[string][]string{"x_read": {"timeline", "bookmarks"}, "x_search": {"search"}, "x_relationship": {"follow", "unfollow"}, "x_post_action": {"thread", "quote", "repost", "bookmark", "unbookmark"}}
	if !slices.Contains(allowed[name], in.Operation) {
		return "", channel.ErrUnavailable
	}
	result := r.XAction(ctx, project, in)
	if result.PendingReview {
		return "", channel.ErrReview
	}
	if !result.OK {
		if len(result.Thread) > 0 {
			_, report := result.ThreadReport()
			return "", errors.New(report)
		}
		return "", errors.New("X operation blocked or unconfirmed. Do not retry a write without reconciliation")
	}
	if len(result.Data) > 0 {
		return string(result.Data), nil
	}
	return result.MessageID, nil
}
func xDigest(v string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(v))) }

func xRejected(err error) bool {
	var retry channel.RetryAfter
	return errors.Is(err, errXUnauthorized) || errors.Is(err, channel.ErrTerminal) || errors.Is(err, errXRejected) || errors.As(err, &retry)
}

// Only a queued send with no possible side effect may be rescheduled.
func xSendFailure(ctx context.Context, a channel.Action, err error) channel.Result {
	var retry channel.RetryAfter
	if id, _ := persistence.DeliveryClaim(ctx); id != "" && a.Operation == "send" && errors.As(err, &retry) {
		return channel.Result{SafeToRetry: true, RetryAfter: retry.Delay}
	}
	return channel.Result{Blocked: true}
}

func xValidPost(text string) bool {
	return strings.TrimSpace(text) != "" && !strings.ContainsAny(text, "@＠") && xWeightedPostLength(text) <= xMaxWeightedPostLength
}
func (r *xRuntime) Send(ctx context.Context, a channel.Action) channel.Result {
	fail := channel.Result{Blocked: true}
	o := a.Origin
	if len(a.OperationID) > 128 || o.Account != r.c.Account || o.ConnectionID != r.c.ID || o.Revision != r.c.Revision || !channel.Supports("x", a.Operation, a.Kind) {
		return fail
	}
	g, t, err := r.token(ctx, r.c)
	if err != nil {
		return xSendFailure(ctx, a, err)
	}
	has := func(scope string) bool {
		return slices.Contains(r.opts.Scopes, scope) && slices.Contains(strings.Fields(t.Scope), scope)
	}
	check := func() error { return r.db.XCheck(ctx, a) }
	if check() != nil {
		return fail
	}
	user := "/users/" + o.Account
	op := a.Operation
	if op == "timeline" || op == "search" || op == "bookmarks" {
		path := user + "/timelines/reverse_chronological?max_results=10"
		if op == "search" {
			if len(a.Body) > 512 || a.Body == "" {
				return fail
			}
			path = "/tweets/search/recent?max_results=10&query=" + url.QueryEscape(a.Body)
		}
		if op == "bookmarks" {
			if !has("bookmark.read") {
				return fail
			}
			path = user + "/bookmarks?max_results=10"
		}
		var raw json.RawMessage
		if r.request(ctx, g, t, "GET", path, nil, &raw, check) != nil || check() != nil {
			return fail
		}
		return channel.Result{OK: true, Data: raw}
	}
	if !r.opts.AutomationConsent {
		return fail
	}
	method, path := "POST", "/tweets"
	var body any
	parts := []string{a.Body}
	parent := ""
	if a.Kind == "public" && !xNumeric.MatchString(a.Target) {
		return fail
	}
	switch op {
	case "send":
		if a.Thread != "" {
			return fail
		}
		if a.Kind == "user" {
			if outboundContentError("x", a.Kind, a.Body) != "" || !has("dm.write") || !has("dm.read") || !slices.Contains(r.opts.DMOptIn, a.Target) || !xNumeric.MatchString(a.Target) || strings.TrimSpace(a.Body) == "" {
				return fail
			}
			path = "/dm_conversations/with/" + a.Target + "/messages"
			body = map[string]string{"text": a.Body}
		} else if a.Target != "me" {
			return fail
		}
	case "thread":
		if json.Unmarshal([]byte(a.Body), &parts) != nil || len(parts) < 2 || len(parts) > 25 {
			return fail
		}
	case "media":
		if !has("media") || len(a.Media) != 1 || (a.ReviewedMedia != nil && (persistence.ChannelReview(ctx) == "" || attachment.ReviewDigest(a.ReviewedMedia) != a.Media[0])) {
			return fail
		}
	case "reply":
		if !r.opts.WrittenApproval || !r.opts.Responses || !slices.Contains(r.opts.ReplyOptIn, o.Sender) || !xNumeric.MatchString(o.Sender) || a.Target != o.Conversation || a.Thread != o.Parent {
			return fail
		}
		parts = splitXReply(a.Body)
		if len(parts) == 0 {
			return fail
		}
		parent = o.Parent
	case "follow", "unfollow":
		if !has("follows.write") || a.Thread != "" {
			return fail
		}
		path = user + "/following"
		body = map[string]string{"target_user_id": a.Target}
		if op == "unfollow" {
			method = "DELETE"
			path += "/" + a.Target
			body = nil
		}
	case "bookmark", "unbookmark":
		if !has("bookmark.write") {
			return fail
		}
		path = user + "/bookmarks"
		body = map[string]string{"tweet_id": a.Thread}
		if op == "unbookmark" {
			method = "DELETE"
			path += "/" + a.Thread
			body = nil
		}
	case "repost":
		if !has("tweet.write") {
			return fail
		}
		path = user + "/retweets"
		body = map[string]string{"tweet_id": a.Thread}
	case "quote":
	default:
		return fail
	}
	if path == "/tweets" {
		if !has("tweet.write") {
			return fail
		}
		for _, text := range parts {
			if !xValidPost(text) {
				return fail
			}
		}
	}
	if slices.Contains([]string{"reply", "quote", "bookmark", "unbookmark", "repost"}, op) {
		if !xNumeric.MatchString(a.Thread) {
			return fail
		}
		var lookup struct{ Data XTweet }
		if r.request(ctx, g, t, "GET", "/tweets/"+a.Thread+"?tweet.fields=author_id,conversation_id", nil, &lookup, check) != nil || lookup.Data.ID != a.Thread {
			return fail
		}
		if op == "reply" {
			if lookup.Data.AuthorID != o.Sender || lookup.Data.ConversationID != o.Conversation {
				return fail
			}
		} else if lookup.Data.AuthorID != a.Target {
			return fail
		}
	}
	// Bound the lifetime of an active write below the reconciliation delay.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	// The queue and approval system claim their own work. Each dispatch
	// gets a fresh identity, even when a caller repeats operation_id.
	operationID := "attempt/" + rand.Text()
	result := fail
	if len(parts) > 1 {
		result.Thread = make([]channel.PostOutcome, len(parts))
		for i := range result.Thread {
			result.Thread[i] = channel.PostSkipped
		}
	}
	for i, text := range parts {
		w := persistence.XWrite{Project: o.Project, Operation: op, ID: fmt.Sprintf("%s/part/%d", operationID, i)}
		content := ""
		if a.Kind == "user" {
			content = text
		}
		w.Fingerprint = xDigest(o.Account + "/" + op + "/" + a.Target + "/" + a.Thread + "/" + content)
		if path == "/tweets" {
			w.Fingerprint = xDigest("post/" + strings.ToLower(strings.Join(strings.Fields(text), " ")))
		}
		// Reserve before spending on the write or uploading its media. A
		// conflicting attempt may have reached X, so never signal safe retry.
		if len(result.Thread) > 0 {
			w.Thread = result.Thread
			w.Thread[i] = channel.PostUnknown
		}
		if err := r.db.XReserveWrite(ctx, r.c, w); err != nil {
			if len(w.Thread) > 0 {
				w.Thread[i] = channel.PostSkipped
			}
			result.Blocked = false
			return result
		}
		if path == "/tweets" {
			payload := map[string]any{"text": text}
			if parent != "" {
				payload["reply"] = map[string]string{"in_reply_to_tweet_id": parent}
			}
			if op == "quote" {
				payload["quote_tweet_id"] = a.Thread
			}
			if op == "media" {
				media, err := r.upload(ctx, g, t, a, o.Project, check)
				if err != nil {
					// Only the upload may be uncertain. No public post was attempted.
					_ = r.db.XFinishWrite(context.WithoutCancel(ctx), r.c.ID, w, "")
					return channel.Result{Blocked: true, MediaUploadFailed: true}
				}
				payload["media"] = map[string][]string{"media_ids": {media}}
			}
			body = payload
		}
		var response struct {
			Data struct {
				ID                               string
				DM                               string `json:"dm_event_id"`
				Following, Bookmarked, Retweeted *bool
				PendingFollow                    bool `json:"pending_follow"`
			} `json:"data"`
		}
		attempted := false
		err = r.request(ctx, g, t, method, path, body, &response, func() error {
			if err := check(); err != nil {
				return err
			}
			attempted = true
			return nil
		})
		if err != nil {
			if len(w.Thread) > 0 {
				if !attempted {
					w.Thread[i] = channel.PostSkipped
				} else if xRejected(err) {
					w.Thread[i] = channel.PostRejected
				}
			}
			if attempted && !xRejected(err) {
				result.Blocked = false
			} else if r.db.XFinishWrite(context.WithoutCancel(ctx), r.c.ID, w, "") != nil {
				result.Blocked = false
			} else if len(result.Thread) == 0 {
				return xSendFailure(ctx, a, err)
			}
			return result
		}
		d := response.Data
		id := d.ID
		switch op {
		case "follow", "unfollow":
			pending := op == "follow" && d.PendingFollow
			if !pending && (d.Following == nil || *d.Following != (op == "follow")) {
				return channel.Result{}
			}
			id = a.Target
		case "bookmark", "unbookmark":
			if d.Bookmarked == nil || *d.Bookmarked != (op == "bookmark") {
				return channel.Result{}
			}
			id = a.Thread
		case "repost":
			if d.Retweeted == nil || !*d.Retweeted {
				return channel.Result{}
			}
			id = a.Thread
		}
		if a.Kind == "user" {
			id = d.DM
		}
		if !xNumeric.MatchString(id) {
			result.Blocked = false
			return result
		}
		result.Blocked = false
		result.MessageID = id
		if len(result.Thread) > 0 {
			result.Thread[i] = channel.PostPublished
		}
		if r.db.XFinishWrite(context.WithoutCancel(ctx), r.c.ID, w, id) != nil {
			return result
		}
		result.PendingFollow = op == "follow" && d.PendingFollow
		parent = id
	}
	result.OK = true
	return result
}
func (r *xRuntime) upload(ctx context.Context, g persistence.XGrant, t xToken, a channel.Action, project string, check func() error) (string, error) {
	var media attachment.Prepared
	var err error
	if a.ReviewedMedia != nil {
		media, err = attachment.PrepareReviewMedia(a.ReviewedMedia)
	} else {
		media, err = attachment.DecodeReviewMedia(a.Media[0])
	}
	if err != nil {
		return "", channel.ErrUnavailable
	}
	data, mime := media.Data, media.MediaType
	category := "tweet_image"
	if mime == "video/mp4" {
		category = "tweet_video"
	}
	// Preserve the original upload fingerprint without building a second
	// base64 copy of a reviewed video in memory.
	hash := sha256.New()
	hash.Write([]byte("upload/" + r.c.ID))
	encoder := base64.NewEncoder(base64.StdEncoding, hash)
	_, _ = encoder.Write(data)
	_ = encoder.Close()
	w := persistence.XWrite{Project: project, Operation: "upload", ID: "upload/" + rand.Text(), Fingerprint: fmt.Sprintf("%x", hash.Sum(nil))}
	var response struct {
		Data struct {
			ID   string
			Info struct {
				State string
				After int `json:"check_after_secs"`
			} `json:"processing_info"`
		}
	}
	call := func(method, path string, body, out any) error {
		attempted := false
		err := r.request(ctx, g, t, method, "/media/upload"+path, body, out, func() error {
			if err := check(); err != nil {
				return err
			}
			if path == "/initialize" {
				if err := r.db.XReserveWrite(ctx, r.c, w); err != nil {
					return err
				}
			}
			attempted = true
			return nil
		})
		if method == "POST" && ((attempted && xRejected(err)) || (!attempted && path != "/initialize")) {
			_ = r.db.XFinishWrite(context.WithoutCancel(ctx), r.c.ID, w, "")
		}
		return err
	}
	if err = call("POST", "/initialize", map[string]any{"media_type": mime, "media_category": category, "total_bytes": len(data)}, &response); err != nil || !xNumeric.MatchString(response.Data.ID) {
		return "", errXTransport
	}
	id := response.Data.ID
	i := 0
	for chunk := range slices.Chunk(data, 4<<20) {
		if err = call("POST", "/"+id+"/append", map[string]any{"segment_index": i, "media": chunk}, nil); err != nil {
			return "", err
		}
		i++
	}
	if err = call("POST", "/"+id+"/finalize", nil, &response); err != nil {
		return "", err
	}
	if err := r.db.XFinishWrite(context.WithoutCancel(ctx), r.c.ID, w, id); err != nil {
		return "", err
	}
	for n := 0; n < 12; n++ {
		info := response.Data.Info
		if info.State == "succeeded" || info.State == "" && category == "tweet_image" {
			return id, nil
		}
		if info.State != "pending" && info.State != "in_progress" {
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second * time.Duration(1+info.After)):
		}
		if err = call("GET", "?command=STATUS&media_id="+id, nil, &response); err != nil {
			return "", err
		}
	}
	return "", channel.ErrUnavailable
}
