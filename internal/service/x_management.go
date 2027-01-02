package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type XStatus struct {
	CardProject                                           string `json:"-"`
	AppRevision, AssignmentSetRevision                    string
	Connection                                            channel.Connection
	Assignment                                            channel.Assignment
	Health                                                channel.Health
	Options                                               XOptions
	AppCap, Cap, Estimate, AppUsed, Used, LastGap, Paused int64
	Problem                                               string
	Streaming, Polling, PollHealthy                       bool
	StreamRetryAt                                         int64
	RateLimits                                            map[string]int64
}

func (s XStatus) RequiresReconnect() bool { return s.Problem == "reauthorize" }

func (a XStatus) Connected() bool {
	return !a.RequiresReconnect() && a.Connection.Enabled && a.Health.State == "ready" && (!a.Options.Intake || a.Streaming || a.PollHealthy)
}

// Keep disconnected records in the management API for reauthorization only.
func (x *XAccounts) ConfiguredAccounts(ctx context.Context, project string) ([]XStatus, error) {
	if x == nil {
		return nil, nil
	}
	accounts, err := x.list(ctx, project, project == models.AllProjectsID)
	return slices.DeleteFunc(accounts, func(a XStatus) bool { return a.Problem == "disconnected" }), err
}

// ProjectStatus summarizes active project assignments without requiring account management.
func (x *XAccounts) ProjectStatus(ctx context.Context, project string) XConnectionStatus {
	if x == nil {
		return XConnectionStatus{}
	}
	grants, err := x.db.XProjectStatus(x.router.projectContext(ctx), project)
	if err != nil || len(grants) == 0 {
		return XConnectionStatus{}
	}
	status := XConnectionStatus{Configured: true}
	if len(grants) == 1 {
		status.Username = grants[0].C.DisplayName
	}
	var problems []string
	for _, g := range grants {
		a, err := x.connectionStatus(ctx, g)
		if err != nil {
			return XConnectionStatus{}
		}
		status.Accounts = append(status.Accounts, ReplyAccountStatus{
			ConnectionID: a.Connection.ID, Name: a.Connection.DisplayName, Enabled: a.Connection.Enabled, SendResponses: new(a.Options.Responses),
		})
		status.SendResponses = status.SendResponses || a.Connection.Enabled && a.Options.Responses
		status.Connected = status.Connected || a.Connected()
		if a.RequiresReconnect() {
			problems = append(problems, "@"+a.Connection.DisplayName+" — Reconnect required")
		} else if a.Problem != "" {
			problems = append(problems, "@"+a.Connection.DisplayName+" — "+a.Problem)
		}
	}
	status.Running = status.Connected
	status.LastError = strings.Join(problems, " · ")
	return status
}

func (x *XAccounts) List(ctx context.Context, project string) ([]XStatus, error) {
	return x.list(ctx, project, project == models.AllProjectsID)
}

func (x *XAccounts) list(ctx context.Context, project string, allProjects bool) ([]XStatus, error) {
	var org string
	if !allProjects {
		var err error
		org, err = x.db.XAdmin(ctx, project, "")
		if err != nil {
			return nil, err
		}
	}
	all, err := x.db.Desired(ctx)
	if err != nil {
		return nil, err
	}
	out := []XStatus{}
	for _, c := range all {
		if c.Provider != "x" || c.Legacy || (!allProjects && c.OwnerID != org) || c.CredentialRef != "x_grants" {
			continue
		}
		source := project
		var a channel.Assignment
		if allProjects {
			if _, err := x.db.XAdmin(ctx, source, c.ID); err != nil {
				continue
			}
		} else {
			a, err = x.db.Assignment(ctx, source, c.ID)
			if err != nil || !a.Active {
				continue
			}
		}
		g, err := x.db.XLoad(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		v, err := x.connectionStatus(ctx, g)
		if err != nil {
			return nil, err
		}
		v.CardProject, v.AppRevision, v.Assignment = source, xAppRevision(g), a
		v.AppCap, v.Cap, v.Estimate, v.AppUsed, v.Used, v.LastGap = g.AppCap, g.Cap, g.Estimate, g.AppUsed, g.Used, g.LastGap
		if v.Problem == errXBudget.Error() {
			v.Paused, _ = x.db.XResumeAt(ctx, g)
		}
		v.AssignmentSetRevision, err = x.db.XAssignmentSetRevision(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		v.RateLimits, err = x.db.XLimits(ctx, c.Scope, c.Account)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// Both Chat and the connection cards use the same stream and polling health.
func (x *XAccounts) connectionStatus(ctx context.Context, g persistence.XGrant) (XStatus, error) {
	c := g.C
	v := XStatus{Connection: c, Health: x.router.manager.Status(c.ID, 2*time.Hour), Problem: g.Problem}
	if json.Unmarshal([]byte(g.C.Config), &v.Options) != nil {
		return XStatus{}, channel.ErrUnavailable
	}
	var fallbackReason string
	x.mu.Lock()
	if s := x.streams[c.Scope]; s != nil && s.connected && s.members[c.Account] != nil && s.members[c.Account].c.ID == c.ID && s.members[c.Account].c.Revision == g.C.Revision && g.C.Enabled {
		v.Streaming = true
	}
	if f, ok := x.fallbacks[c.ID]; ok && f.runtime.c.Revision == c.Revision && c.Enabled && !v.Streaming {
		v.Polling = true
		v.PollHealthy = f.healthy && !xBudgetExhausted(g) && g.Problem != "reauthorize"
		// No bearer is a supported polling configuration.
		if !v.PollHealthy || !f.retry.IsZero() || f.runtime.bearerID != xDigest("") {
			fallbackReason = f.reason
		}
		if !f.retry.IsZero() {
			v.StreamRetryAt = f.retry.Unix()
		}
	}
	x.mu.Unlock()
	if v.Problem == "" || v.Problem == errXBudget.Error() {
		v.Problem = ""
		if xBudgetExhausted(g) {
			v.Problem = errXBudget.Error()
		}
	}
	if v.Polling && v.Problem == "" {
		v.Problem = fallbackReason
	}
	if v.Options.Intake && v.Connection.Enabled && !v.Streaming && !v.Polling && v.Problem == "" {
		v.Problem = "X Activity HTTP stream unavailable"
		if on, e := x.db.XListening(ctx, c.ID); e == nil && !on {
			v.Problem = "Mention intake disabled by policy"
		}
	}
	return v, nil
}

func xAppRevision(g persistence.XGrant) string {
	return xDigest(strconv.FormatInt(g.AppCap, 10) + ":" + string(g.App))
}

type XManage struct {
	profile                              *channel.IdentityProfile
	Settings                             *persistence.XSettings
	Client                               string
	Project                              string
	AssignmentRevision                   int64
	AppCap                               int64
	AppRevision, AssignmentSetRevision   string
	Secret, AppBearer                    *string
	Attempt, Outcome                     string
	Connection, Operation, Handle, Field string
	Revision                             int64
	Default                              bool
}

func (x *XAccounts) Manage(ctx context.Context, project string, in XManage) (any, error) {
	// App credentials and limits are shared across projects. Only expose the
	// limit for the supplied client, without listing other projects' accounts.
	if in.Operation == "lookup_app" {
		org, err := x.db.XAdmin(ctx, project, "")
		if err != nil {
			return nil, err
		}
		if in.Client == "" || len(in.Client) > 256 {
			return nil, channel.ErrInvalidPolicy
		}
		_, limit, err := x.db.XApp(ctx, org, in.Client)
		return map[string]int64{"AppCap": limit}, err
	}
	if x.setupProblem != "" {
		return nil, channel.ErrUnavailable
	}
	id := in.Connection
	if id == "" {
		return nil, channel.ErrUnavailable
	}
	if _, err := x.db.XAdmin(ctx, project, id); err != nil {
		return nil, err
	}
	g, err := x.db.XLoad(ctx, id)
	if err != nil || g.C.Revision != in.Revision {
		return nil, channel.ErrConflict
	}
	switch in.Operation {
	case "save_settings":
		if in.Settings == nil || len(g.Token) == 0 || (in.Settings.Enabled == nil && len(in.Settings.Assignments) == 0 && len(in.Settings.AddAuthors) == 0 && len(in.Settings.RemoveAuthors) == 0) {
			return nil, channel.ErrInvalidPolicy
		}
		unlock := sync.OnceFunc(x.lock(id))
		defer unlock()
		g.Settings = in.Settings
		if in.AppRevision != "" || in.AppCap != 0 {
			if in.AppRevision != xAppRevision(g) || in.AppCap < 1 {
				return nil, channel.ErrConflict
			}
			g.PendingAppCap = in.AppCap
		}
		if err := x.db.XSaveSettings(ctx, project, g); err != nil {
			return nil, err
		}
		result := map[string]bool{"ReloadFailed": x.reloadSettings(ctx, project, g) != nil}
		if enabled := in.Settings.Enabled; enabled != nil && *enabled && !g.C.Enabled {
			// Verification can refresh the token and must not hold the account lock.
			unlock()
			result["VerificationFailed"] = x.router.verifyEnabledConnection(ctx, "x", id) != nil
		}
		return result, nil
	case "assignment":
		// A visible source grant and authority over the destination are both required.
		owner, err := x.db.XAdmin(ctx, in.Project, "")
		if err != nil || owner != g.C.OwnerID || len(g.Token) == 0 {
			return nil, channel.ErrUnavailable
		}
		a, err := x.db.Assignment(ctx, in.Project, id)
		if err != nil && !errors.Is(err, channel.ErrUnavailable) {
			return nil, err
		}
		return a, nil
	case "set_app_cap":
		if in.AppRevision != xAppRevision(g) {
			return nil, channel.ErrConflict
		}
		if in.Secret != nil || in.AppBearer != nil {
			return nil, channel.ErrInvalidPolicy
		}
		if err := x.db.XSetAppCap(ctx, project, g, in.AppCap); err != nil {
			return nil, err
		}
		g.AppCap = in.AppCap
		return map[string]any{"AppRevision": xAppRevision(g), "AppCap": g.AppCap}, nil
	case "rotate_app":
		return x.rotateApp(ctx, project, g, in)
	case "uncertain":
		return x.db.XUnconfirmedWrites(ctx, project, g.C)
	case "reconcile":
		if in.Attempt == "" || (in.Outcome != "not_sent" && !xNumeric.MatchString(in.Outcome)) {
			return nil, channel.ErrUnavailable
		}
		return nil, x.db.XReconcile(ctx, project, g.C, in.Attempt, in.Outcome)
	case "default":
		if in.Default && len(g.Token) == 0 {
			return nil, channel.ErrUnavailable
		}
		a, err := x.db.Assignment(ctx, project, id)
		if err != nil || !a.Active {
			return nil, channel.ErrUnavailable
		}
		if in.AssignmentRevision != 0 && a.Revision != in.AssignmentRevision {
			return nil, channel.ErrConflict
		}
		return nil, x.db.Assign(ctx, project, id, true, in.Default, a.Revision)
	case "reconnect":
		return nil, x.router.manager.Reconnect(id)
	case "enable", "disable", "disconnect":
		// Direct API calls can disconnect without a card. Pin the assignments
		// before refreshing credentials in that case.
		if in.Operation == "disconnect" && in.AssignmentSetRevision == "" {
			in.AssignmentSetRevision, err = x.db.XAssignmentSetRevision(ctx, id)
			if err != nil {
				return nil, err
			}
		}
		// Disconnect clears the grant locally. Refresh beforehand, then
		// reload under the lock so cleanup and revocation use the latest tokens.
		// Enabled refresh takes the lock itself. Disabled cleanup requires it held.
		if in.Operation == "disconnect" && g.C.Enabled && g.Subscription != "" {
			_, _, _ = x.token(ctx, g.C)
		}
		unlock := sync.OnceFunc(x.lock(id))
		defer unlock()
		if in.Operation == "disconnect" && !g.C.Enabled && g.Subscription != "" {
			_, _ = x.refreshCredential(ctx, g.C, "", time.Minute, true)
		}
		g, err = x.db.XLoad(ctx, id)
		if err != nil || g.C.Revision != in.Revision {
			return nil, channel.ErrConflict
		}
		if in.Operation == "disconnect" {
			err = x.db.XDisconnect(ctx, persistence.XDisconnect{
				Project: project, Connection: id, Version: g.Version,
				Revision: in.Revision, AssignmentSetRevision: in.AssignmentSetRevision,
			})
		} else {
			err = x.db.XSwitch(ctx, project, id, in.Revision, in.Operation)
		}
		if err != nil {
			return nil, err
		}
		if in.Operation == "enable" && g.C.Enabled {
			return nil, nil // XSwitch validated the revision and kept the current listener.
		}
		result, err := x.afterSwitch(ctx, project, g, in.Operation)
		if in.Operation == "enable" && err == nil {
			unlock()
			if x.router.verifyEnabledConnection(ctx, "x", id) != nil {
				result = map[string]bool{"VerificationFailed": true}
			}
		}
		return result, err
	case "test", "verify", "lookup_member":
		g, t, err := x.token(ctx, g.C)
		if err != nil {
			return nil, err
		}
		if in.Operation == "test" {
			me, err := x.me(ctx, g, t)
			if err != nil || me.ID != g.C.Account {
				return nil, channel.ErrTerminal
			}
			return me, nil
		}
		o, err := x.db.Resolve(ctx, project, "x", id)
		if err != nil || o.Revision != in.Revision {
			return nil, channel.ErrConflict
		}
		var found struct{ Data XUser }
		var m channel.Member
		switch in.Field {
		case "inbound.account", "outbound.account":
			m.ID = o.Account
			if in.Field == "outbound.account" {
				m.ID = "me"
			}
		case "inbound.sender", "outbound.user", "outbound.public":
			input := strings.TrimSpace(in.Handle)
			path := "/users/" + input
			numeric := in.Operation == "lookup_member" && xNumeric.MatchString(input)
			if !numeric {
				input = strings.TrimPrefix(input, "@")
				if !xHandle.MatchString(input) {
					return nil, channel.ErrInvalidPolicy
				}
				path = "/users/by/username/" + input
			}
			// Only numeric IDs can be reused. Resolve handles live on every Add.
			if numeric && in.profile == nil {
				known, err := x.db.KnownChannelIdentities(ctx, project, "x", []string{input})
				if err != nil {
					return nil, err
				}
				if known[channel.ExternalIdentity("x", "", input)] {
					m.ID = input
				}
			}
			if m.ID == "" {
				var identityOnly []channel.Changes
				if in.Operation == "lookup_member" && in.profile == nil {
					// Pin the assignment before the metered lookup. An empty edit set
					// saves only the identity if the policy is still current.
					identityOnly = []channel.Changes{{Provider: "x"}}
					rows, err := x.db.Permissions(ctx, project, identityOnly, false)
					if err != nil {
						return nil, err
					}
					if !slices.ContainsFunc(rows[0].Accounts, func(a channel.AccountPolicy) bool {
						return a.ID == id && a.Revision == in.Revision
					}) {
						return nil, channel.ErrConflict
					}
					identityOnly[0].Version = rows[0].Version
				}
				if err = x.request(ctx, g, t, "GET", path, nil, &found, nil); err != nil || !xHandle.MatchString(found.Data.Username) || !xNumeric.MatchString(found.Data.ID) || (numeric && input != found.Data.ID) || (!numeric && !strings.EqualFold(found.Data.Username, input)) {
					return nil, channel.ErrUnavailable
				}
				m.ID = found.Data.ID
				profile := channel.IdentityProfile{Username: found.Data.Username, DisplayName: found.Data.Name}
				if in.profile != nil {
					*in.profile = profile
				} else if identityOnly != nil {
					key := channel.ExternalIdentity("x", "", m.ID)
					verified := channel.WithVerifiedIdentities(ctx, map[channel.IdentityKey]channel.IdentityProfile{key: profile})
					if _, err := x.db.Permissions(verified, project, identityOnly, true); err != nil {
						return nil, err
					}
				}
			}
			if in.Field == "inbound.sender" {
				m.RunAs, err = x.base.authRepo.ResolveApplicationUser(ctx, project, m.ID)
				if err != nil && in.Operation == "lookup_member" && !errors.Is(err, persistence.ErrProjectDenied) {
					return nil, err
				}
				if err != nil && in.Operation == "verify" {
					return found.Data, nil
				}
			}
		default:
			return nil, channel.ErrInvalidPolicy
		}
		// Looking up an identity never grants project access or binds a sender.
		if in.Operation == "lookup_member" {
			return m, nil
		}
		return m, x.db.RecordMember(ctx, o, in.Field, m, false)
	}
	return nil, channel.ErrUnavailable
}

func (x *XAccounts) verifyPermissionMember(ctx context.Context, project string, a channel.AccountPolicy, proof channel.BotProof, save bool, proofs map[channel.BotProof]bool, known map[channel.IdentityKey]bool) error {
	if a.XAccount == "" || proofs[proof] {
		return nil
	}
	// Account fields are verified against the OAuth subject in the transaction.
	if proof.Field != "inbound.account" && proof.Field != "outbound.account" {
		if err := x.validatePermissionUser(ctx, project, a, proof.Field, proof.ID, save, known); err != nil {
			return err
		}
	}
	proofs[proof] = true
	return nil
}

func (x *XAccounts) validatePermissionUser(ctx context.Context, project string, a channel.AccountPolicy, field, id string, save bool, known map[channel.IdentityKey]bool) error {
	if !xNumeric.MatchString(id) {
		return channel.ErrInvalidPolicy
	}
	if save && !a.Enabled {
		return fmt.Errorf("%w. Enable the X account %s before verifying users.", channel.ErrInvalidPolicy, a.XAccount)
	}
	// The editor resolves handles live. Save verifies a new permanent ID once,
	// even when it occurs in several fields or on several accounts.
	key := channel.ExternalIdentity("x", "", id)
	if save && !known[key] {
		var profile channel.IdentityProfile
		_, err := x.Manage(ctx, project, XManage{profile: &profile, Operation: "lookup_member", Connection: a.ID, Revision: a.Revision, Field: field, Handle: id})
		if errors.Is(err, channel.ErrConflict) {
			return err
		}
		if err != nil {
			return fmt.Errorf("%w. Could not verify X user %s. Check the account and its request limits.", channel.ErrInvalidPolicy, id)
		}
		known[key] = true
		channel.VerifiedIdentities(ctx)[key] = profile
	}
	return nil
}

// Rotation is explicit. Connecting a new account must never silently change
// the credentials used by other projects and accounts.
func (x *XAccounts) rotateApp(ctx context.Context, project string, g persistence.XGrant, in XManage) (any, error) {
	if in.AppRevision != xAppRevision(g) {
		return nil, channel.ErrConflict
	}
	var app xApp
	if err := x.unseal(appLabel(g.C), g.App, &app); err != nil {
		return nil, err
	}
	next := app
	for _, field := range []*string{in.Secret, in.AppBearer} {
		if field == nil {
			continue
		}
		if *field == "" || len(*field) > 4096 || strings.IndexFunc(*field, func(r rune) bool { return r <= 32 || r >= 127 }) >= 0 {
			return nil, channel.ErrInvalidPolicy
		}
	}
	if in.Secret != nil {
		next.Secret = *in.Secret
	}
	if in.AppBearer != nil {
		next.Bearer = *in.AppBearer
	}
	if next == app {
		return nil, channel.ErrInvalidPolicy
	}
	next.Initial = false
	sealed := x.seal(appLabel(g.C), next)
	if err := x.db.XRotateApp(ctx, project, g, sealed); err != nil {
		return nil, err
	}
	if app.Bearer != next.Bearer {
		x.resetBearer(g.C, xDigest(app.Bearer))
	}
	if app.Secret != next.Secret {
		// Healthy runtimes reload the secret on each token exchange. Wake any
		// that exhausted their startup retries with an invalid client secret.
		all, _ := x.db.Desired(ctx)
		for _, c := range all {
			if c.Provider == "x" && c.Enabled && !c.Legacy && c.Scope == g.C.Scope && c.OwnerID == g.C.OwnerID {
				switch x.router.manager.Status(c.ID, time.Hour).State {
				case "disconnected", "backoff":
					_ = x.router.manager.Reconnect(c.ID)
				}
			}
		}
	}
	g.App = sealed
	return map[string]string{"AppRevision": xAppRevision(g)}, nil
}

// Called under the connection lock with the grant from before the switch.
func (x *XAccounts) afterSwitch(ctx context.Context, project string, g persistence.XGrant, op string) (any, error) {
	id := g.C.ID
	x.cleanupRetries.Delete(id)
	x.router.manager.Stop(id)
	err := x.router.ReloadConnections(ctx)
	if op == "enable" && x.alerts != nil {
		save := context.WithoutCancel(ctx)
		// Disabled cleanup reports invalid grants through the subscription warning only.
		if g.Problem == "reauthorize" {
			x.reconnectAlert(save, g.C, true)
		}
		_ = x.alerts.xAccountAlert(save, project, g.C, xStreamBudget, false)
	}
	if op != "enable" {
		if op == "disable" {
			if g.Problem == "reauthorize" {
				x.alerts.notifyConnectionAccess(ctx)
			}
			if x.alerts != nil {
				_ = x.alerts.xAccountAlert(ctx, project, g.C, xStreamAuth, false)
			}
			cleaned := true
			// A combined OAuth save may have replaced the token and subscription state.
			saved, loadErr := x.db.XLoad(ctx, id)
			if loadErr != nil {
				return nil, loadErr
			}
			if saved.Subscription != "" && !saved.C.Enabled && saved.C.Revision == g.C.Revision+1 {
				g = saved
				_, cleaned = x.removeDisabledSubscription(ctx, project, g, xRemovalRetry{revision: g.C.Revision})
				if !cleaned {
					select {
					case x.cleanupWake <- struct{}{}:
					default:
					}
				}
			}
			return map[string]bool{"disabled": true, "unsubscribed": cleaned}, err
		}
		result, cleanupErr := x.finishDisconnect(ctx, g)
		if cleanupErr != nil {
			return nil, cleanupErr
		}
		return result, err
	}
	return nil, err
}

func (x *XAccounts) reloadSettings(ctx context.Context, project string, g persistence.XGrant) error {
	if enabled := g.Settings.Enabled; enabled != nil && *enabled != g.C.Enabled {
		op := "disable"
		if *enabled {
			op = "enable"
		}
		_, err := x.afterSwitch(ctx, project, g, op)
		return err
	}
	return x.router.ReloadConnections(ctx)
}

func (x *XAccounts) finishDisconnect(ctx context.Context, g persistence.XGrant) (map[string]bool, error) {
	// The local grant is already gone. Give each account its own cleanup
	// deadline so closing the browser cannot interrupt revocation.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if g.Problem == "reauthorize" {
		x.alerts.notifyConnectionAccess(ctx)
	}
	x.assignedAlerts(ctx, g.C, false, xStreamAuth)
	var t xToken
	if x.unseal(grantLabel(g.C), g.Token, &t) != nil {
		return nil, channel.ErrTerminal
	}
	// A failed refresh must not prevent local removal or best-effort revocation.
	cleaned := g.Subscription == "" || (t.Until > time.Now().Unix() && x.unsubscribe(ctx, g, t, g.C.Revision+1) == nil)
	if cleaned {
		x.assignedAlerts(ctx, g.C, false, xStreamBudget)
	}
	revoked := x.oauth(ctx, g, "revoke", map[string][]string{"token": {t.Refresh}, "token_type_hint": {"refresh_token"}}, nil) == nil
	return map[string]bool{"disconnected": true, "revoked": revoked, "unsubscribed": cleaned}, nil
}

// ErrXDisconnectCleanup signals a committed local deletion with incomplete provider cleanup.
var ErrXDisconnectCleanup = errors.New("local deletion completed but X cleanup failed")

// Disconnect grants in the same local transaction as the other selected cards.
// Keep the latest tokens for revocation, but never call X inside the transaction.
func (x *XAccounts) disconnectSelection(ctx context.Context, ops []XManage, commit func([]persistence.XDisconnect) error) error {
	if x == nil || x.setupProblem != "" {
		return channel.ErrUnavailable
	}
	// Overlapping selections must take account locks in the same order.
	slices.SortFunc(ops, func(a, b XManage) int { return strings.Compare(a.Connection, b.Connection) })
	grants := make([]persistence.XGrant, len(ops))
	for i, op := range ops {
		if op.Operation != "disconnect" || op.Connection == "" || (i > 0 && ops[i-1].Connection == op.Connection) {
			return channel.ErrConflict
		}
		if _, err := x.db.XAdmin(ctx, op.Project, op.Connection); err != nil {
			return err
		}
		g, err := x.db.XLoad(ctx, op.Connection)
		if err != nil || g.C.Revision != op.Revision || len(g.Token) == 0 {
			return channel.ErrConflict
		}
		if g.Subscription != "" {
			if g.C.Enabled {
				_, _, _ = x.token(ctx, g.C)
			} else {
				unlock := x.lock(op.Connection)
				_, _ = x.refreshCredential(ctx, g.C, "", time.Minute, true)
				unlock()
			}
		}
	}
	disconnects := make([]persistence.XDisconnect, len(ops))
	for i, op := range ops {
		defer x.lock(op.Connection)()
		g, err := x.db.XLoad(ctx, op.Connection)
		if err != nil || g.C.Revision != op.Revision {
			return channel.ErrConflict
		}
		grants[i] = g
		disconnects[i] = persistence.XDisconnect{
			Project: op.Project, Connection: op.Connection, Version: g.Version,
			Revision: op.Revision, AssignmentSetRevision: op.AssignmentSetRevision,
		}
	}
	if err := commit(disconnects); err != nil {
		return err
	}
	for _, op := range ops {
		x.cleanupRetries.Delete(op.Connection)
		x.router.manager.Stop(op.Connection)
	}
	var cleanupErr error
	for _, g := range grants {
		result, err := x.finishDisconnect(ctx, g)
		if err != nil || !result["unsubscribed"] || !result["revoked"] {
			cleanupErr = ErrXDisconnectCleanup
		}
	}
	return cleanupErr
}

// Only activate missing verifications for the final, effective inbound policy.
// Account overrides and senders already verified on this grant stay untouched.
func inheritedXChecks(a channel.AccountPolicy, receiver, senders channel.Effective) []channel.Edit {
	if !a.Enabled || a.XAccount == "" || !senders.InheritsList || senders.Mode == "off" {
		return nil
	}
	if receiver.Mode != "all" && (receiver.Mode != "list" || !slices.Contains(receiver.Members, channel.Member{ID: a.XAccount})) {
		return nil
	}
	var pending []channel.Member
	for _, m := range senders.Members {
		if m.ID != a.XAccount && slices.Contains(a.Values["inbound.sender"].UnverifiedIDs, m.ID) {
			pending = append(pending, m)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	edits := []channel.Edit{{IDs: []string{a.ID}, Field: "inbound.sender", Op: "add", Members: pending}}
	if receiver.Mode == "list" && slices.Contains(a.Values["inbound.account"].UnverifiedIDs, a.XAccount) {
		edits = append(edits, channel.Edit{IDs: []string{a.ID}, Field: "inbound.account", Op: "add", Members: []channel.Member{{ID: a.XAccount}}})
	}
	return edits
}

var ErrXSenderVerification = errors.New("X connected but some access list entries could not be verified")

// Both inbound fields may already be enabled by project defaults at OAuth time.
// Adding existing IDs reuses the normal verification transaction without creating
// an account override. The snapshot version fences concurrent permission changes.
func (x *XAccounts) verifyInheritedSenders(ctx context.Context, project, id string) error {
	change := channel.Changes{Provider: "x"}
	rows, err := x.db.Permissions(ctx, project, []channel.Changes{change}, false)
	if err != nil {
		return err
	}
	for _, a := range rows[0].Accounts {
		if a.ID != id {
			continue
		}
		change.Edits = inheritedXChecks(a, a.Values["inbound.account"], a.Values["inbound.sender"])
		if len(change.Edits) == 0 {
			return nil
		}
		change.Version = rows[0].Version
		return x.router.verifySavedMembers(ctx, project, a, change)
	}
	return nil
}
