package service

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
)

type nativeStore interface {
	ProjectMailboxes(context.Context, string) ([]persistence.ProjectMailbox, error)
	ProjectBotConnections(context.Context, string) ([]persistence.ProjectBotConnection, error)
	GitHubCredential(context.Context, string) (persistence.GitHubCredential, error)
	SaveGitHubCredential(context.Context, persistence.GitHubCredential) error
	PrivateGitHubOwner(context.Context, string, string) (string, error)
	SelectedGitHub(context.Context, string) (string, error)
	GitHubSelectionForReplacement(context.Context, string) (string, error)
	GitHubTaskProject(context.Context, string) (string, error)
	persistence.ChannelStore
	CheckNativeOwner(context.Context, string, channel.Connection) error
	RemoveNativeChannels(context.Context, string, []channel.Connection, map[string]string, []string, bool, ...persistence.XDisconnect) error
	SaveBotLabels(context.Context, string, channel.Connection, channel.Assignment, string, []byte) (bool, error)
	RefreshBotUsername(context.Context, channel.Connection) error
	MarkBotDisconnected(context.Context, channel.Connection) error
	SaveBot(context.Context, string, channel.Connection, channel.Assignment, []byte, string, func(context.Context, string, string) error) error
	SaveNative(context.Context, string, channel.Connection, channel.Assignment, []byte, bool) error
	SaveMailbox(context.Context, string, channel.Connection, channel.Assignment, []byte, bool, string) error
	MailboxAssigned(context.Context, channel.Connection) (bool, error)
	Mailbox(context.Context, channel.Connection) ([]byte, error)
	SetEmailAuthOff(bool)
	EmailActor(context.Context, channel.Origin, string) (models.Principal, error)
	ResolveGitHub(context.Context, string, string, string) (channel.Origin, string, error)
	GitHubCurrent(context.Context, channel.Action) error
}
type NativeAccounts struct {
	destinations destinationChecks
	bots         map[string]botFactory
	db           nativeStore
	mail         *EmailService
	github       *GitHubService
	vault        cipher.AEAD
	mailStarts   sync.Map // connection ID -> mailboxStartup, across transient reconnects
}

// MailboxSettings is the non-secret subset used by the account editor.
type MailboxSettings struct {
	Provider, IMAPHost, SMTPHost             string
	IMAPPort, SMTPPort                       int
	PollSeconds                              int64
	SendResponses                            bool
	SkipAttachments, MarkExistingSeenOnStart bool
}

type NativeAccount struct {
	Bot        *BotFields
	Mailbox    *MailboxSettings
	GitHub     *GitHubChannel
	Connection channel.Connection
	Assignment channel.Assignment
	Running    bool
	Status     string
	Warning    string
}

func (r *ChannelMessageRouter) OpenNative(mail *EmailService, github *GitHubService, key string) {
	db, ok := r.connections.(nativeStore)
	if !ok {
		return
	}
	db.SetEmailAuthOff(r.authOff)
	n := &NativeAccounts{db: db, mail: mail, github: github}
	r.native = n
	if alerts := r.alerts; alerts != nil && r.manager != nil {
		r.manager.SetAuthenticationHandler(func(ctx context.Context, c channel.Connection, failed bool) {
			alerts.connectionAuthentication(ctx, c, failed)
		})
	}
	if raw, err := base64.StdEncoding.DecodeString(key); err == nil && len(raw) == 32 && mail != nil && r.manager != nil {
		block, _ := aes.NewCipher(raw)
		n.vault, _ = cipher.NewGCMWithRandomNonce(block)
		r.manager.Register("email", n.openMailbox)
	}
}

// ConnectionHealthLabel leaves the normal connected and configured badges to the card.
func ConnectionHealthLabel(health channel.Health) string {
	switch health.State {
	case "authentication_failed":
		return "Authentication failed"
	case "starting":
		if health.Retries == 0 {
			return "Connecting"
		}
		return "Reconnecting"
	case "backoff":
		return "Reconnecting"
	case "stalled":
		return "Stalled"
	case "disconnected":
		return "Disconnected"
	}
	return ""
}

func (r *ChannelMessageRouter) NativeAccounts(ctx context.Context, project string) []NativeAccount {
	if r == nil || r.native == nil {
		return nil
	}
	all, err := r.connections.Desired(ctx)
	if err != nil {
		return nil
	}
	canManage := project != "" && !models.IsAggregateProject(project) && r.requireProject(ctx, project, authz.Manage) == nil
	var out []NativeAccount
	var app *githubAppIdentity
	for _, c := range all {
		if c.Legacy || c.Provider != "email" && c.Provider != "github" && !channel.IsBot(c.Provider) {
			continue
		}
		collection := project == models.AllProjectsID && (c.Provider == "email" || channel.IsBot(c.Provider))
		if !canManage && !collection && c.CredentialRef != "native:named" {
			continue
		}
		var a channel.Assignment
		err := channel.ErrUnavailable
		if canManage {
			a, err = r.connections.Assignment(ctx, project, c.ID)
		}
		if err == channel.ErrUnavailable {
			ownerProject := project
			if collection || c.CredentialRef == "native:named" {
				ownerProject = ""
			}
			err = r.native.db.CheckNativeOwner(ctx, ownerProject, c)
		}
		if err != nil {
			continue
		}
		running := c.Enabled && (a.Active || collection && r.manager != nil)
		var status string
		if channel.IsBot(c.Provider) {
			var review struct{ Review int }
			_ = json.Unmarshal([]byte(c.Config), &review)
			var warning string
			if review.Review > 0 {
				warning = "Unresolved legacy mappings. Review assignments and Permissions."
			}
			b, err := r.native.botConfig(ctx, c)
			var fields *BotFields
			if err != nil {
				status = "Credentials unavailable"
				running = false
			} else {
				fields = botFields(c, b.values)
				if running {
					health := r.manager.Status(c.ID, 2*time.Minute)
					running = health.State == "ready"
					if running && c.Provider == "slack" {
						fields.ScopeWarning = health.Warning
					}
					if !running {
						status = ConnectionHealthLabel(health)
					}
				}
			}
			c.Config = ""
			c.CredentialRef = ""
			out = append(out, NativeAccount{Connection: c, Assignment: a, Bot: fields, Warning: warning, Running: running, Status: status})
			continue
		}
		if c.CredentialRef == "native:named" {
			n, e := r.native.github.namedCredential(ctx, c.ID)
			if e != nil {
				continue
			}
			fields := n.fields()
			if !fields.Enabled {
				status = "Disconnected"
			} else if fields.Mode == GitHubAuthModePAT {
				status = r.native.github.personalStatus(context.WithValue(ctx, namedGitHubKey{}, n), &models.GitHubConnection{PAT: n.Secret, Revision: c.Revision})
			}
			c.Config = ""
			c.CredentialRef = ""
			out = append(out, NativeAccount{Connection: c, Assignment: a, Running: fields.Enabled && status == "", Status: status, GitHub: &fields})
			continue
		}
		if c.Provider == "github" && c.Enabled {
			if c.OwnerKind == "user" {
				status = r.native.personalGitHubStatus(ctx, c)
			} else {
				if app == nil {
					app = r.native.github.localAppIdentity(ctx)
				}
				var b gitBinding
				if app.appID == "" {
					status = "Disconnected"
				} else if json.Unmarshal([]byte(c.Config), &b) != nil || !app.matches(b, c.Account) {
					status = "Unverified"
				}
			}
			running = running && status == ""
		}
		var warning string
		var mailbox *MailboxSettings
		if c.Provider == "email" && r.native.vault != nil {
			if data, err := r.native.db.Mailbox(ctx, c); err == nil {
				if cfg, err := r.native.decrypt(c, data); err == nil {
					mailbox = &MailboxSettings{Provider: NormalizeEmailProvider(cfg.Provider), IMAPHost: cfg.IMAPHost, IMAPPort: cfg.IMAPPort, SMTPHost: cfg.SMTPHost, SMTPPort: cfg.SMTPPort, PollSeconds: int64(cfg.PollInterval / time.Second), SendResponses: cfg.SendResponses, SkipAttachments: cfg.SkipAttachments, MarkExistingSeenOnStart: cfg.MarkExistingSeenOnStart}
				}
			}
		}
		if c.Provider == "email" && running {
			health := r.manager.Status(c.ID, 0)
			running = health.State == "ready"
			status = ConnectionHealthLabel(health)
			if running {
				warning = health.Warning
			}
		}
		c.Config = ""
		c.CredentialRef = ""
		out = append(out, NativeAccount{Connection: c, Assignment: a, Running: running, Status: status, Warning: warning, Mailbox: mailbox})
	}
	return out
}

func SendingMailboxes(accounts []NativeAccount) []channel.Connection {
	var mailboxes []channel.Connection
	for _, a := range accounts {
		if a.Connection.Provider == "email" && a.Assignment.Active && a.Connection.Enabled {
			mailboxes = append(mailboxes, a.Connection)
		}
	}
	return mailboxes
}

var ErrMailboxSettingsUnreadable = errors.New("Cannot decrypt mailbox settings. Restore the original mail-grant.key and restart OpenVibely before disconnecting. You can still disable this mailbox.")

type NativeChange struct {
	OriginalName                          *string // Bot name shown when the edit form opened.
	Global                                bool
	consent                               *SlackConsent
	slackCallback                         bool
	redirect                              string
	BotValues                             map[string]string
	ID, Provider, Installation, Operation string
	Revision                              int64
	Assignment                            channel.Assignment
	Email                                 EmailRuntimeConfig
	EmailSendResponses                    *bool
	EmailIntakePresent                    bool
}

func (r *ChannelMessageRouter) ManageNative(ctx context.Context, project string, op NativeChange) error {
	if op.Global {
		project = ""
		op.Assignment = channel.Assignment{}
	}
	if r == nil || r.native == nil || !op.Global && (project == "" || models.IsAggregateProject(project) || r.requireProject(ctx, project, authz.Manage) != nil) {
		return channel.ErrUnavailable
	}
	n := r.native
	p, ok := models.PrincipalFromContext(ctx)
	if !ok || p.UserID == "" {
		return channel.ErrUnavailable
	}
	org := p.OrgID
	if org == "" {
		org = models.DefaultOrgID
	}
	c := channel.Connection{ID: persistence.NewID(), Provider: op.Provider, Enabled: true, OwnerKind: "organization", OwnerID: org, Config: "{}"}
	if op.ID != "" {
		all, err := n.db.Desired(ctx)
		if err != nil {
			return err
		}
		var found bool
		for _, v := range all {
			if v.ID == op.ID && v.Provider == op.Provider && !v.Legacy && v.Revision == op.Revision {
				c = v
				found = true
				break
			}
		}
		if !found {
			return channel.ErrConflict
		}
	} else if op.Revision != 0 || op.Operation != "save" {
		return channel.ErrConflict
	}
	if c.CredentialRef == "native:named" {
		return channel.ErrUnavailable
	}
	if c.Provider != "email" && c.Provider != "github" && !channel.IsBot(c.Provider) {
		return channel.ErrUnavailable
	}
	if c.Provider == "github" && op.ID == "" && op.Installation == "" {
		c.OwnerKind = "user"
		c.OwnerID = p.UserID
	}
	if err := n.db.CheckNativeOwner(ctx, project, c); err != nil {
		return err
	}
	if c.Provider == "email" && n.mail == nil || c.Provider == "github" && n.github == nil {
		return channel.ErrUnavailable
	}
	if op.Operation == "test" || op.Operation == "save" {
		ctx = withManualConnectionTest(ctx)
	}
	if channel.IsBot(c.Provider) {
		return r.manageBot(ctx, project, c, op)
	}
	var sealed []byte
	var resetScope string
	if c.Provider == "email" && c.Revision > 0 {
		var err error
		sealed, err = n.db.Mailbox(ctx, c)
		if err != nil {
			return err
		}
	}
	switch op.Operation {
	case "disconnect":
		c.Enabled = false
		// Keep non-secret server settings so the same identity can reconnect.
		if c.Provider == "email" {
			if n.vault == nil {
				return ErrMailboxSettingsUnreadable
			}
			cfg, err := n.decrypt(c, sealed)
			if err != nil {
				return ErrMailboxSettingsUnreadable
			}
			cfg.Password = ""
			raw, err := json.Marshal(cfg)
			if err != nil {
				return err
			}
			sealed = n.vault.Seal(nil, nil, raw, mailLabel(c))
		}
		op.Assignment.Active = false
		op.Assignment.Default = false
	case "disable":
		c.Enabled = false
	case "save", "enable", "test":
		if op.Operation == "enable" {
			c.Enabled = true
		}
		verify := c.Enabled && (c.Revision == 0 || op.Assignment.Active || op.Operation == "enable") || op.Operation == "test"
		if c.Provider == "email" {
			if n.vault == nil {
				return channel.ErrUnavailable
			}
			var current EmailRuntimeConfig
			if c.Revision > 0 {
				var err error
				current, err = n.decrypt(c, sealed)
				if err != nil {
					return err
				}
				current.Provider = NormalizeEmailProvider(current.Provider)
			}
			cfg, changed, checkServers, err := mailboxChange(current, op)
			if err != nil {
				return err
			}
			if changed {
				resetScope = c.Scope
			}
			c.Account, c.DisplayName, c.Scope, c.CredentialRef = cfg.Address, cfg.Address, cfg.IMAPHost, "channel_mailboxes"
			if checkServers {
				client, err := n.mail.connectIMAP(ctx, cfg)
				if err != nil {
					if manualConnectionTest(ctx) {
						return mailboxTestError(err, channel.ErrUnavailable)
					}
					return channel.ErrUnavailable
				}
				logoutEmailIMAP(ctx, client)
				if err := n.mail.verifySMTP(ctx, cfg); err != nil {
					if manualConnectionTest(ctx) {
						return mailboxTestError(err, ErrMailboxSMTP)
					}
					return ErrMailboxSMTP
				}
			}
			// Leave the runtime lease and pending approvals intact on an unchanged save.
			if op.Operation == "save" && c.Revision > 0 && cfg == current {
				if op.Global {
					return r.finishUnchangedSave(ctx, c, false)
				}
				assignment, err := n.db.Assignment(ctx, project, c.ID)
				if err != nil && !errors.Is(err, channel.ErrUnavailable) {
					return err
				}
				if assignment == op.Assignment {
					return r.finishUnchangedSave(ctx, c, false)
				}
			}
			raw, _ := json.Marshal(cfg)
			sealed = n.vault.Seal(nil, nil, raw, mailLabel(c))
		} else if verify {
			if err := n.verifyGitHub(ctx, &c, op.Installation); err != nil {
				return err
			}
		}
		if op.Operation == "test" {
			return nil
		}
	default:
		return channel.ErrUnavailable
	}
	var err error
	if resetScope != "" {
		err = n.db.SaveMailbox(ctx, project, c, op.Assignment, sealed, false, resetScope)
	} else {
		err = n.db.SaveNative(ctx, project, c, op.Assignment, sealed, op.Operation == "disconnect")
	}
	if err != nil {
		return err
	}
	if !c.Enabled {
		r.alerts.notifyConnectionAccess(ctx)
	}
	if c.Provider == "email" && n.mail.startAllowed() {
		return r.ReloadConnections(ctx)
	}
	return nil
}

// A save that preserves the approval revision can still recover a failed listener.
func (r *ChannelMessageRouter) finishUnchangedSave(ctx context.Context, c channel.Connection, labelsChanged bool) error {
	if r.native.mail == nil || !r.native.mail.startAllowed() || r.manager == nil {
		return nil
	}
	if labelsChanged {
		if err := r.ReloadConnections(ctx); err != nil {
			return err
		}
	}
	r.manager.ReconnectFailed(c)
	return nil
}

type gitBinding struct {
	Named                           int `json:",omitempty"`
	API, Installation, AppID, Login string
	Revision                        int64
}

func (n *NativeAccounts) verifyGitHub(ctx context.Context, c *channel.Connection, id string) error {
	g := n.github
	var b gitBinding
	if c.Revision > 0 {
		if json.Unmarshal([]byte(c.Config), &b) != nil {
			return channel.ErrUnavailable
		}
		id = b.Installation
	}
	if c.OwnerKind == "user" {
		grant, err := g.PersonalConnection(ctx)
		if err != nil || grant == nil || grant.PAT == "" {
			return channel.ErrUnavailable
		}
		api, err := personalGitHubAPIEndpoint(grant.APIEndpoint)
		if err != nil {
			return err
		}
		identity, err := g.LookupPersonalGitHubIdentity(ctx, grant.PAT, api)
		if err != nil && manualConnectionTest(ctx) {
			return err
		}
		if err != nil || identity == nil || identity.Login == "" || grant.Login != "" && !strings.EqualFold(identity.Login, grant.Login) {
			return channel.ErrUnavailable
		}
		b = gitBinding{API: api, Login: identity.Login, Revision: grant.Revision}
		c.Account = "pat:" + c.OwnerID + ":" + strings.ToLower(b.Login)
		c.CredentialRef = "native:personal"
	} else {
		num, err := strconv.ParseUint(id, 10, 63)
		if err != nil || num == 0 || strconv.FormatUint(num, 10) != id {
			return channel.ErrUnavailable
		}
		cfg, err := g.getAppConfig(ctx)
		if err != nil || !cfg.isConfigured() {
			return channel.ErrUnavailable
		}
		endpoint, err := g.settingsRepo.Get(ctx, GitHubSettingAPIEndpoint)
		if err != nil {
			return err
		}
		api, err := personalGitHubAPIEndpoint(endpoint)
		if err != nil {
			return err
		}
		login, _, err := g.fetchInstallationAccountMetadataAt(ctx, api, id)
		if err != nil && manualConnectionTest(ctx) {
			return githubTestError(err)
		}
		if err != nil || login == "" {
			return channel.ErrUnavailable
		}
		b = gitBinding{API: api, Installation: id, AppID: cfg.AppID, Login: login}
		c.Account = "app:" + id
		c.CredentialRef = "native:app"
	}
	u, _ := url.Parse(b.API)
	c.Scope = strings.ToLower(u.Host)
	if c.Scope == "api.github.com" {
		c.Scope = "github.com"
	}
	c.DisplayName = b.Login + " · " + c.Scope
	if b.Installation != "" {
		c.DisplayName += " · App #" + b.Installation
	} else {
		c.DisplayName += " · Personal"
	}
	raw, _ := json.Marshal(b)
	c.Config = string(raw)
	return nil
}
func (r *ChannelMessageRouter) NativeAvailable() bool { return r != nil && r.native != nil }

func (r *ChannelMessageRouter) CheckWebhook(ctx context.Context, tx persistence.Tx, endpoint *models.WebhookEndpoint) error {
	if r == nil || r.connections == nil {
		return nil
	}
	db, ok := r.connections.(interface {
		CheckWebhook(context.Context, persistence.Tx, *models.WebhookEndpoint) error
	})
	if !ok {
		return channel.ErrUnavailable
	}
	return db.CheckWebhook(ctx, tx, endpoint)
}

func (n *NativeAccounts) personalGitHubStatus(ctx context.Context, c channel.Connection) string {
	if n.github == nil {
		return "Disconnected"
	}
	grant, err := n.github.PersonalConnection(ctx)
	if err != nil || grant == nil || grant.PAT == "" {
		return "Disconnected"
	}
	var b gitBinding
	api, err := personalGitHubAPIEndpoint(grant.APIEndpoint)
	if err != nil || json.Unmarshal([]byte(c.Config), &b) != nil || api != b.API || grant.Login != "" && !strings.EqualFold(b.Login, grant.Login) {
		return "Unverified"
	}
	status := n.github.personalStatus(ctx, grant)
	// A successful preview does not rebind the account. Save must still verify
	// and persist the replacement revision before operations can use it.
	if status == "" && b.Revision != grant.Revision {
		return "Unverified"
	}
	return status
}

// DeleteNativeChannels removes credentials and fences delivery before stopping
// the listeners. Reloading the entire inventory could start unrelated accounts.
func (r *ChannelMessageRouter) DeleteNativeChannels(ctx context.Context, project string, accounts []channel.Connection, resets map[string]string, webhooks []string, discord bool, xOps ...XManage) error {
	if !r.NativeAvailable() || r.requireProject(ctx, project, authz.Manage) != nil {
		return channel.ErrUnavailable
	}
	commit := func(disconnects []persistence.XDisconnect) error {
		if err := r.native.db.RemoveNativeChannels(ctx, project, accounts, resets, webhooks, discord, disconnects...); err != nil {
			return err
		}
		if len(accounts) > 0 {
			r.alerts.notifyConnectionAccess(ctx)
		}
		for _, c := range accounts {
			if r.manager != nil {
				r.manager.Stop(c.ID)
			}
			r.native.mailStarts.Delete(c.ID)
		}
		return nil
	}
	if len(xOps) == 0 {
		return commit(nil)
	}
	return r.xAccounts.disconnectSelection(ctx, xOps, commit)
}
