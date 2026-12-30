// Package xfixture provides an offline OAuth and X API transport. Unknown
// endpoints fail closed, including on a malformed test request.
package xfixture

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

const Redirect = "http://127.0.0.1:9111/channels/x/oauth/callback"
const Scopes = "tweet.read users.read offline.access tweet.write dm.read dm.write bookmark.read bookmark.write follows.write media"

func LoadKey(bool) (string, error) { return "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", nil }

type API struct {
	mu            sync.Mutex
	streamBearer  string
	Challenge     map[string]string
	Writes        []string
	ReplyParents  []string
	Refresh       int
	Streams       chan *io.PipeWriter
	Subscriptions map[string]map[string]any
	Hook          func(*http.Request) (int, string)
}

func (f *API) SetStreamBearer(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streamBearer = token
}

func (f *API) Bind(code, challenge string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Challenge == nil {
		f.Challenge = map[string]string{}
	}
	f.Challenge[code] = challenge
}
func (f *API) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.URL.Host != "api.x.com" {
		return nil, errors.New("unexpected host")
	}
	respond := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
	if f.Hook != nil {
		if code, body := f.Hook(req); code != 0 {
			return respond(code, body)
		}
	}
	account := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer access-")
	switch req.URL.Path {
	case "/2/activity/subscriptions/" + account:
		if req.Method != "DELETE" {
			return respond(400, "{}")
		}
		delete(f.Subscriptions, account)
		return respond(200, `{"data":{"deleted":true}}`)
	case "/2/activity/subscriptions":
		if f.Subscriptions == nil {
			f.Subscriptions = map[string]map[string]any{}
		}
		if req.Method == "POST" {
			var m map[string]any
			_ = json.NewDecoder(req.Body).Decode(&m)
			m["subscription_id"] = account
			f.Subscriptions[account] = m
			raw, _ := json.Marshal(map[string]any{"data": map[string]any{"subscription": m}})
			return respond(200, string(raw))
		}
		data := []map[string]any{}
		if entry := f.Subscriptions[account]; entry != nil {
			data = append(data, entry)
		}
		raw, _ := json.Marshal(map[string]any{"data": data})
		return respond(200, string(raw))
	case "/2/activity/stream":
		bearer := f.streamBearer
		if bearer == "" {
			bearer = "app-bearer"
		}
		if f.Streams == nil || req.Header.Get("Authorization") != "Bearer "+bearer {
			return respond(403, "{}")
		}
		reader, writer := io.Pipe()
		context.AfterFunc(req.Context(), func() { reader.Close() })
		select {
		case f.Streams <- writer:
		default:
			return respond(429, "{}")
		}
		return &http.Response{StatusCode: 200, Body: reader, Request: req}, nil
	case "/2/users/" + account + "/following/77":
		if req.Method != "DELETE" {
			return respond(405, "{}")
		}
		return respond(200, `{"data":{"following":false}}`)
	case "/2/users/" + account + "/bookmarks/101":
		if req.Method != "DELETE" {
			return respond(405, "{}")
		}
		return respond(200, `{"data":{"bookmarked":false}}`)
	case "/2/users/" + account + "/following":
		return respond(200, `{"data":{"following":true}}`)
	case "/2/users/" + account + "/bookmarks":
		return respond(200, `{"data":{"bookmarked":true}}`)
	case "/2/users/" + account + "/retweets":
		return respond(200, `{"data":{"retweeted":true}}`)
	case "/2/dm_conversations/with/77/messages":
		return respond(201, `{"data":{"dm_event_id":"90"}}`)
	case "/2/users/" + account + "/timelines/reverse_chronological":
		return respond(200, `{"data":[{"text":"home"}]}`)
	case "/2/tweets/search/recent":
		return respond(200, `{"data":[{"text":"fixture"}]}`)
	case "/2/media/upload/initialize":
		return respond(200, `{"data":{"id":"81"}}`)
	case "/2/media/upload/81/append":
		return respond(204, "")
	case "/2/media/upload/81/finalize":
		return respond(200, `{"data":{"id":"81","processing_info":{"state":"succeeded"}}}`)
	case "/2/oauth2/token":
		if req.FormValue("grant_type") == "refresh_token" {
			account = strings.TrimPrefix(req.FormValue("refresh_token"), "refresh-")
			f.Refresh++
		} else {
			account = req.FormValue("code")
			sum := sha256.Sum256([]byte(req.FormValue("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != f.Challenge[account] {
				return respond(400, "{}")
			}
			delete(f.Challenge, account)
		}
		return respond(200, fmt.Sprintf(`{"access_token":"access-%s","refresh_token":"refresh-%s","scope":%q,"expires_in":7200}`, account, account, Scopes))
	case "/2/oauth2/revoke":
		return respond(200, "{}")
	case "/2/users/me":
		return respond(200, fmt.Sprintf(`{"data":{"id":%q,"username":"user%s"}}`, account, account))
	case "/2/users/by/username/jimbob", "/2/users/77":
		return respond(200, `{"data":{"id":"77","username":"jimbob"}}`)
	case "/2/tweets/101":
		return respond(200, `{"data":{"id":"101","conversation_id":"99","author_id":"77"}}`)
	case "/2/tweets":
		var payload struct {
			Text  string
			Reply struct {
				Parent string `json:"in_reply_to_tweet_id"`
			}
		}
		_ = json.NewDecoder(req.Body).Decode(&payload)
		if payload.Reply.Parent != "" {
			f.ReplyParents = append(f.ReplyParents, payload.Reply.Parent)
		}
		f.Writes = append(f.Writes, account+":"+payload.Text)
		if payload.Text == "uncertain" {
			return nil, io.ErrUnexpectedEOF
		}
		return respond(201, `{"data":{"id":"901"}}`)

	}
	return respond(404, "{}")
}
