package service

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/httpclient"
	"github.com/openvibely/openvibely/internal/httpretry"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/oauthrefresh"
	"github.com/openvibely/openvibely/internal/persistence"
)

var xNumeric = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
var xHandle = regexp.MustCompile(`^[a-zA-Z0-9_]{1,15}$`)
var errXBudget = errors.New("X estimated spending cap reached")
var errXTransport = errors.New("X request unconfirmed")

type XOptions = channel.XOptions

// The account's initial intake boundary is server-owned, outside editable options.
type xAccountConfig struct {
	XOptions
	ConnectedAt time.Time
}
type XConnect struct {
	Settings                              *persistence.XSettings
	AppRevision                           string // Present only when changing the shared limit with the grant.
	Client, Secret, AppBearer, Connection string
	Revision, AppCap, Cap, Estimate       int64
	Default, Migrate                      bool
	XOptions
}
type xApp struct {
	Secret, Bearer string
	Initial        bool `json:",omitempty"` // Only the first credential set may be shared by overlapping setups.
}
type xToken struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Expires int64  `json:"expires_in"`
	Scope   string `json:"scope"`
	Until   int64
}
type xConsent struct {
	probeCap, probeEstimate                int64
	actor, org, project, browser, verifier string
	expires                                time.Time
	grant                                  persistence.XGrant
	options                                XOptions
	def, migrate                           bool
}
type XAccounts struct {
	db             persistence.XStore
	router         *ChannelMessageRouter
	base           *XService
	vault          cipher.AEAD
	redirect       string
	setupProblem   string
	client         *http.Client
	slots          chan struct{}
	locks          sync.Map
	cleanupWake    chan struct{}
	cleanupRetries sync.Map // connection ID -> xRemovalRetry
	refresh        oauthrefresh.Manager[xCredential]
	mu             sync.Mutex
	pending        map[string]xConsent
	streams        map[string]*xStream
	fallbacks      map[string]xFallback
	alerts         *AlertService
}

func validXCallback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.HasSuffix(u.Host, ":") || strings.ContainsAny(raw, "?#") || u.EscapedPath() != "/channels/x/oauth/callback" {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	return u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")
}

// OpenXAccounts keeps authorized metadata reads available on configuration
// errors. Register the runtime only after checking the original encryption key.
func OpenXAccounts(ctx context.Context, db persistence.XStore, s *XService, redirect string, loadKey func(bool) (string, error), transport http.RoundTripper) *XAccounts {
	x := &XAccounts{db: db, base: s, router: s.channelMessageRouter}
	if validXCallback(redirect) {
		x.redirect = redirect
	} else {
		x.setupProblem = "Set APP_BASE_URL to your HTTPS origin or set OV_X_REDIRECT_URI to an HTTPS or HTTP loopback URL ending in /channels/x/oauth/callback and restart."
		return x
	}
	probe, err := db.XKeyProbe(ctx)
	if err != nil {
		x.setupProblem = "Cannot check stored X credentials. Check the local database and restart before connecting X."
		return x
	}
	key, err := loadKey(probe != nil)
	if err != nil {
		x.setupProblem = err.Error()
		return x
	}
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(raw) != 32 {
		x.setupProblem = "Invalid X encryption key. Restore the original base64-encoded 32-byte key in OV_X_GRANT_KEY or x-grant.key and restart."
		return x
	}
	block, _ := aes.NewCipher(raw)
	x.vault, _ = cipher.NewGCMWithRandomNonce(block)
	if probe != nil && (x.unseal(appLabel(probe.C), probe.App, &xApp{}) != nil || len(probe.Token) > 0 && x.unseal(grantLabel(probe.C), probe.Token, &xToken{}) != nil) {
		x.setupProblem = "Cannot decrypt stored X credentials. Restore the original OV_X_GRANT_KEY or x-grant.key and restart."
		return x
	}
	x.cleanupWake = make(chan struct{}, 1)
	x.client = httpclient.New(httpclient.XTimeout)
	x.slots = make(chan struct{}, 8)
	x.pending = map[string]xConsent{}
	x.streams = map[string]*xStream{}
	x.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if transport != nil {
		x.client.Transport = transport
	}
	x.router.manager.Register("x", x.open)
	x.router.xAccounts = x
	return x
}

func (x *XAccounts) SetupProblem() string {
	if x == nil {
		return "X requires local SQLite storage. Open Channels on the server hosting this project."
	}
	return x.setupProblem
}

func (x *XAccounts) CallbackURL() string { return x.redirect }

func (x *XAccounts) seal(label string, v any) []byte {
	raw, _ := json.Marshal(v)
	return x.vault.Seal(nil, nil, raw, []byte(label))
}
func (x *XAccounts) unseal(label string, b []byte, v any) error {
	raw, err := x.vault.Open(nil, nil, b, []byte(label))
	if err != nil || json.Unmarshal(raw, v) != nil {
		return channel.ErrTerminal
	}
	return nil
}
func appLabel(c channel.Connection) string   { return "app/" + c.OwnerID + "/" + c.Scope }
func grantLabel(c channel.Connection) string { return appLabel(c) + "/" + c.ID + "/" + c.Account }
func (x *XAccounts) lock(id string) func() {
	v, _ := x.locks.LoadOrStore(id, new(sync.Mutex))
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}
func (x *XAccounts) Begin(ctx context.Context, project, browser string, in XConnect) (string, error) {
	if x.setupProblem != "" {
		return "", channel.ErrUnavailable
	}
	org, err := x.db.XAdmin(ctx, project, in.Connection)
	if err != nil {
		return "", err
	}
	actor, _ := models.PrincipalFromContext(ctx)
	if browser == "" || in.Client == "" || len(in.Client) > 256 || strings.ContainsAny(in.Client, "/: \t\n") || in.Estimate < 1 || in.Cap < in.Estimate || in.Cap > 1e12 || in.Migrate && in.Connection != "" {
		return "", channel.ErrInvalidPolicy
	}
	scopes := []string{"tweet.read", "users.read", "offline.access"}
	for _, scope := range in.Scopes {
		if slices.Contains(scopes, scope) {
			continue
		}
		switch scope {
		case "tweet.write", "bookmark.read", "bookmark.write", "follows.read", "follows.write", "dm.read", "dm.write", "media":
			scopes = append(scopes, scope)
		default:
			return "", channel.ErrInvalidPolicy
		}
	}
	if !in.AutomationConsent && (len(scopes) > 3 || in.Intake) || in.Responses && (!in.WrittenApproval || !in.Intake || !slices.Contains(scopes, "tweet.write")) {
		return "", channel.ErrInvalidPolicy
	}
	for _, id := range slices.Concat(in.DMOptIn, in.ReplyOptIn) {
		if !xNumeric.MatchString(id) {
			return "", channel.ErrInvalidPolicy
		}
	}
	in.Scopes = scopes
	c := channel.Connection{ID: persistence.NewID(), Provider: "x", OwnerKind: "organization", OwnerID: org, Scope: in.Client, Enabled: true}
	probeCap, probeEstimate := in.Cap, in.Estimate
	if in.Connection != "" {
		old, err := x.db.XLoad(ctx, in.Connection)
		if err != nil || old.C.Revision != in.Revision || old.C.Scope != in.Client || (in.Settings != nil || in.AppRevision != "") && len(old.Token) == 0 {
			return "", channel.ErrConflict
		}
		c = old.C
		if in.AppRevision != "" {
			// A combined save takes effect only after /users/me. Charge that
			// request against the account settings still in force.
			probeCap, probeEstimate = old.Cap, old.Estimate
		}
	}
	app, cap, err := x.db.XApp(ctx, org, in.Client)
	if err != nil {
		return "", err
	}
	creds := xApp{Secret: in.Secret, Bearer: in.AppBearer, Initial: true}
	if app == nil {
		cap = in.AppCap
		app = x.seal(appLabel(c), creds)
	} else if x.unseal(appLabel(c), app, &creds) != nil || in.Secret != "" && in.Secret != creds.Secret || in.AppBearer != "" && in.AppBearer != creds.Bearer {
		return "", channel.ErrConflict
	}
	if cap < probeEstimate || cap > 1e12 {
		return "", channel.ErrInvalidPolicy
	}
	if in.Settings != nil && in.Connection == "" {
		return "", channel.ErrInvalidPolicy
	}
	g := persistence.XGrant{C: c, App: app, AppCap: cap, Cap: in.Cap, Estimate: in.Estimate, Settings: in.Settings}
	if in.AppRevision != "" {
		if in.Connection == "" || in.AppRevision != xAppRevision(g) {
			return "", channel.ErrConflict
		}
		if in.AppCap < in.Estimate || in.AppCap > 1e12 {
			return "", channel.ErrInvalidPolicy
		}
		g.PendingAppCap = in.AppCap
	}
	state := rand.Text()
	verifier := rand.Text() + rand.Text()
	sum := sha256.Sum256([]byte(verifier))
	x.mu.Lock()
	defer x.mu.Unlock()
	for k, v := range x.pending {
		if time.Now().After(v.expires) {
			delete(x.pending, k)
		}
	}
	if len(x.pending) >= 128 {
		return "", channel.ErrUnavailable
	}
	x.pending[state] = xConsent{
		actor: actor.UserID, org: org, project: project, browser: browser, verifier: verifier,
		expires: time.Now().Add(10 * time.Minute), grant: g, options: in.XOptions,
		def: in.Default, migrate: in.Migrate, probeCap: probeCap, probeEstimate: probeEstimate,
	}
	q := url.Values{"response_type": {"code"}, "client_id": {in.Client}, "redirect_uri": {x.redirect}, "scope": {strings.Join(scopes, " ")}, "state": {state}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}}
	return "https://x.com/i/oauth2/authorize?" + q.Encode(), nil
}
func (x *XAccounts) CallbackOrigin(scheme, host string) bool {
	u, err := url.Parse(x.redirect)
	return err == nil && scheme == u.Scheme && xCallbackHost(u, host)
}

// Browsers omit default ports. Compare only the two equivalent host forms
// without rewriting the registered redirect_uri sent to X.
func xCallbackHost(u *url.URL, host string) bool {
	port := ":443"
	if u.Scheme == "http" {
		port = ":80"
	}
	if u.Port() != "" && !strings.HasSuffix(u.Host, port) {
		return strings.EqualFold(host, u.Host)
	}
	base := strings.TrimSuffix(u.Host, port)
	return strings.EqualFold(host, base) || strings.EqualFold(host, base+port)
}

// Concurrent first-time setups independently seal the same credentials with random
// nonces. Reuse the winner's ciphertext so XCommit can still fence later rotations.
func (x *XAccounts) reuseInitialApp(g *persistence.XGrant, current []byte, cap int64) bool {
	var proposed, saved xApp
	label := appLabel(g.C)
	if g.C.Revision != 0 || cap != g.AppCap || x.unseal(label, g.App, &proposed) != nil ||
		x.unseal(label, current, &saved) != nil || !saved.Initial || saved != proposed {
		return false
	}
	g.App = current
	return true
}

func (x *XAccounts) Callback(ctx context.Context, browser, host, state, code string) (string, error) {
	actor, _ := models.PrincipalFromContext(ctx)
	if x.setupProblem != "" {
		return "", channel.ErrUnavailable
	}
	u, _ := url.Parse(x.redirect)
	x.mu.Lock()
	p, ok := x.pending[state]
	if !ok || actor.UserID != p.actor || p.browser != browser || !xCallbackHost(u, host) {
		x.mu.Unlock()
		return "", channel.ErrUnavailable
	}
	delete(x.pending, state)
	x.mu.Unlock()
	if code == "" || time.Now().After(p.expires) {
		return "", channel.ErrUnavailable
	}
	g := p.grant
	c := &g.C
	unlock := sync.OnceFunc(x.lock(c.ID))
	defer unlock()
	id := ""
	if c.Revision != 0 {
		id = c.ID
	}
	if org, err := x.db.XAdmin(ctx, p.project, id); err != nil || org != p.org {
		return "", channel.ErrUnavailable
	}
	// A cap edit is independent of consent. Keep the credential fence even
	// when the cap changes while X is answering the callback requests.
	syncApp := func() (bool, error) {
		current, limit, err := x.db.XApp(ctx, p.org, c.Scope)
		if err != nil || current == nil {
			return false, err
		}
		changed := !bytes.Equal(current, g.App)
		if g.PendingAppCap != 0 && (changed || limit != g.AppCap) {
			return false, channel.ErrConflict
		}
		if changed && !x.reuseInitialApp(&g, current, limit) {
			return false, channel.ErrConflict
		}
		if limit < p.probeEstimate {
			return false, channel.ErrInvalidPolicy
		}
		changed = changed || limit != g.AppCap
		g.AppCap = limit
		return changed, nil
	}
	if _, err := syncApp(); err != nil {
		return "", err
	}
	var t xToken
	if err := x.oauth(ctx, g, "token", url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {x.redirect}, "code_verifier": {p.verifier}}, &t); err != nil {
		return "", err
	}
	if !t.valid(p.options.Scopes) {
		return "", channel.ErrTerminal
	}
	// A disabled connection can still be reauthorized. The commit fences its revision.
	probe := g
	probe.C.Revision = 0
	probe.Cap, probe.Estimate = p.probeCap, p.probeEstimate
	me, err := x.me(ctx, probe, t)
	if errors.Is(err, channel.ErrConflict) {
		// The local spending reservation failed before sending /users/me.
		if changed, e := syncApp(); e != nil {
			return "", e
		} else if changed {
			probe.App, probe.AppCap = g.App, g.AppCap
			me, err = x.me(ctx, probe, t)
		}
	}
	if err != nil || c.Account != "" && c.Account != me.ID {
		return "", channel.ErrUnavailable
	}
	c.Account = me.ID
	c.DisplayName = me.Username
	config := xAccountConfig{}
	if c.Revision != 0 && json.Unmarshal([]byte(c.Config), &config) != nil {
		return "", channel.ErrInvalidPolicy
	}
	if c.Revision == 0 && !p.migrate {
		config.ConnectedAt = time.Now().UTC().Truncate(time.Second)
	}
	enablingIntake := p.options.Intake && !config.Intake
	config.XOptions = p.options
	raw, _ := json.Marshal(config)
	c.Config = string(raw)
	g.Token = x.seal(grantLabel(*c), t)
	if !x.base.startAllowed() {
		return "", channel.ErrUnavailable
	}
	err = x.db.XCommit(ctx, p.project, g, p.def, p.migrate)
	if errors.Is(err, channel.ErrConflict) {
		// Retry only the local commit if another callback created the app or
		// an administrator edited its spending limit during the identity read.
		if changed, e := syncApp(); e != nil {
			return "", e
		} else if changed {
			err = x.db.XCommit(ctx, p.project, g, p.def, p.migrate)
		}
	}
	if err != nil {
		return "", err
	}
	if c.Revision != 0 {
		x.reconnectAlert(context.WithoutCancel(ctx), *c, false)
	}
	if g.Settings != nil {
		err = x.reloadSettings(ctx, p.project, g)
	} else {
		err = x.router.ReloadConnections(ctx)
	}
	if err == nil && p.project == models.AllProjectsID && c.Revision != 0 {
		unlock()
		projects, e := x.db.XAssignedProjects(ctx, c.ID)
		if e != nil {
			return c.ID, errors.Join(ErrXSenderVerification, e)
		}
		for _, pid := range projects {
			if e := x.router.verifyAssignedLists(ctx, pid, "x", c.ID); e != nil {
				err = errors.Join(ErrXSenderVerification, e)
			}
		}
	} else if err == nil && enablingIntake && p.project != models.AllProjectsID {
		// Verification uses the committed account and may need the token refresh lock.
		unlock()
		if err = x.verifyInheritedSenders(ctx, p.project, c.ID); err != nil {
			err = errors.Join(ErrXSenderVerification, err)
		}
	}
	return c.ID, err
}
func (t xToken) valid(scopes []string) bool {
	if t.Access == "" || t.Refresh == "" || t.Until <= time.Now().Unix() {
		return false
	}
	for _, v := range scopes {
		if !slices.Contains(strings.Fields(t.Scope), v) {
			return false
		}
	}
	return true
}
func (x *XAccounts) oauth(ctx context.Context, g persistence.XGrant, op string, q url.Values, t *xToken) error {
	endpoint := "POST /oauth2/" + op
	if err := x.checkRate(ctx, g, endpoint); err != nil {
		return err
	}
	var app xApp
	if x.unseal(appLabel(g.C), g.App, &app) != nil {
		return channel.ErrTerminal
	}
	if app.Secret == "" {
		q.Set("client_id", g.C.Scope)
	}
	req, _ := http.NewRequestWithContext(ctx, "POST", xAPIBaseURL+"/2/oauth2/"+op, strings.NewReader(q.Encode()))
	if app.Secret != "" {
		req.SetBasicAuth(g.C.Scope, app.Secret)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := x.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errXTransport
	}
	defer res.Body.Close()
	if err := x.recordRate(ctx, g, endpoint, res); err != nil {
		return err
	}
	if res.StatusCode != 200 {
		if q.Get("grant_type") == "refresh_token" {
			if res.StatusCode >= 500 || res.StatusCode == 408 {
				return errXTransport
			}
			var failure struct{ Error string }
			if (res.StatusCode == 400 || res.StatusCode == 401 || res.StatusCode == 403) && json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&failure) == nil && failure.Error == "invalid_grant" {
				return oauthrefresh.ErrReauthenticationRequired
			}
			return fmt.Errorf("X OAuth refresh failed (%d)", res.StatusCode)
		}
		return channel.ErrTerminal
	}
	if t == nil {
		return nil
	}
	if json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(t) != nil {
		return errXTransport
	}
	t.Until = time.Now().Unix() + t.Expires
	return nil
}
func (x *XAccounts) me(ctx context.Context, g persistence.XGrant, t xToken) (XUser, error) {
	var v struct{ Data XUser }
	err := x.request(ctx, g, t, "GET", "/users/me", nil, &v, nil)
	if err != nil {
		return XUser{}, err
	}
	if !xNumeric.MatchString(v.Data.ID) || !xHandle.MatchString(v.Data.Username) {
		return XUser{}, channel.ErrTerminal
	}
	return v.Data, nil
}

var errXRejected = errors.New("X confirmed request rejection")
var errXUnauthorized = errors.New("X rejected access token")

func (x *XAccounts) request(ctx context.Context, g persistence.XGrant, t xToken, method, path string, body, out any, check func() error) error {
	// A preceding read in a multi-step action may have rotated the token.
	if method != http.MethodGet && g.C.Revision != 0 {
		var err error
		g, t, err = x.token(ctx, g.C)
		if err != nil {
			return err
		}
	}
	err := x.requestOnce(ctx, g, t, method, path, body, out, check)
	if !errors.Is(err, errXUnauthorized) || g.C.Revision == 0 {
		return err
	}
	fresh, e := x.ensureToken(ctx, g.C, t.Access, 0)
	if e != nil && method != http.MethodGet {
		return errors.Join(errXUnauthorized, e)
	}
	if e != nil {
		return e
	}
	// Never replay a write, even when the provider returned 401.
	if method != http.MethodGet || fresh.t.Access == t.Access {
		return err
	}
	return x.requestOnce(ctx, fresh.g, fresh.t, method, path, body, out, check)
}
func (x *XAccounts) requestOnce(ctx context.Context, g persistence.XGrant, t xToken, method, path string, body, out any, check func() error) error {
	// A concurrent disable must not check for absence while creation is in flight.
	if method == http.MethodPost && path == "/activity/subscriptions" {
		defer x.lock(g.C.ID)()
	}
	select {
	case x.slots <- struct{}{}:
		defer func() { <-x.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, xAPIBaseURL+"/2"+path, &buf)
	if err != nil {
		return channel.ErrUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+t.Access)
	req.Header.Set("Content-Type", "application/json")
	endpoint := xEndpoint(method, path)
	if err = x.checkRate(ctx, g, endpoint); err != nil {
		return err
	}
	// At the cap allow only cleanup of a recorded subscription, including
	// verifying an unconfirmed creation or removal.
	cleanup := method == http.MethodDelete && strings.HasPrefix(path, "/activity/subscriptions/")
	lookup := method == http.MethodGet && req.URL.Path == "/2/activity/subscriptions" && g.C.Revision == 0 && g.Subscription == xSubscriptionPending && req.URL.Query().Get("user_id") == g.C.Account
	if cleanup {
		if !xNumeric.MatchString(g.Subscription) || path != "/activity/subscriptions/"+g.Subscription {
			return channel.ErrConflict
		}
	} else if !lookup {
		if err = x.reserve(ctx, g); err != nil {
			return err
		}
	}
	if check != nil {
		if err = check(); err != nil {
			return err
		}
	}
	res, err := x.client.Do(req)
	if err != nil {
		if method == http.MethodGet && !httpretry.IsRetryableNetworkError(err) {
			return channel.ErrTerminal
		}
		return errXTransport
	}
	defer res.Body.Close()
	if err = x.recordRate(ctx, g, endpoint, res); err != nil {
		return err
	}
	if res.StatusCode == 401 {
		return errXUnauthorized
	}
	if res.StatusCode == 403 {
		if req.URL.Path == "/2/activity/subscriptions" {
			return errXStreamDenied
		}
		return channel.ErrTerminal
	}
	if cleanup && res.StatusCode == http.StatusNotFound {
		return errXSubscriptionNotFound
	}
	// A failed write may already have reached X, even on a server error
	// that the shared read policy would not retry.
	if httpretry.IsRetryableStatus(res.StatusCode) || res.StatusCode == http.StatusConflict || (method != http.MethodGet && res.StatusCode >= 500) {
		return errXTransport
	}
	if res.StatusCode == http.StatusBadRequest && req.URL.Query().Has("pagination_token") && strings.HasSuffix(req.URL.Path, "/mentions") {
		return errXInvalidPage
	}
	if res.StatusCode >= 400 {
		return fmt.Errorf("%w (%d)", errXRejected, res.StatusCode)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("X rejected request (%d)", res.StatusCode)
	}
	if g.Problem == errXBudget.Error() {
		_ = x.db.XProblem(ctx, g, "")
	}
	if out != nil && json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out) != nil {
		return errXTransport
	}
	return nil
}

func (x *XAccounts) reserve(ctx context.Context, g persistence.XGrant) error {
	if err := x.db.XReserve(ctx, g, g.Estimate); err != nil {
		if at, e := x.db.XResumeAt(ctx, g); e == nil && at > time.Now().Unix() {
			_ = x.db.XProblem(ctx, g, errXBudget.Error())
			return channel.RetryAfter{Delay: time.Until(time.Unix(at, 0))}
		}
		return err
	}
	x.wakeBudget(g)
	return nil
}
