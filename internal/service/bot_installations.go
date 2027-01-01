package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/persistence"
)

// Adapters get a private copy of their installation's settings, never the global settings store.
type botSettings struct {
	mu         sync.Mutex
	values     map[string]string
	checkpoint func(context.Context, string) error
}

func (b *botSettings) Get(_ context.Context, k string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.values[k], nil
}
func (b *botSettings) GetMany(_ context.Context, keys []string) (map[string]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v := map[string]string{}
	for _, k := range keys {
		v[k] = b.values[k]
	}
	return v, nil
}
func (b *botSettings) Set(ctx context.Context, k, v string) error {
	return b.SetMany(ctx, map[string]string{k: v})
}
func (b *botSettings) SetMany(ctx context.Context, v map[string]string) error {
	_, err := b.CompareAndSetMany(ctx, nil, v, nil)
	return err
}
func (b *botSettings) CompareAndSet(ctx context.Context, key, expected, value string, guards map[string]string) (bool, error) {
	return b.CompareAndSetMany(ctx, map[string]string{key: expected}, map[string]string{key: value}, guards)
}
func (b *botSettings) CompareAndSetMany(ctx context.Context, expected, values, guards map[string]string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, set := range []map[string]string{expected, guards} {
		for k, v := range set {
			if b.values[k] != v {
				return false, nil
			}
		}
	}
	if v, ok := values["telegram_offset"]; ok && b.checkpoint != nil {
		if err := b.checkpoint(ctx, v); err != nil {
			return false, err
		}
	}
	maps.Copy(b.values, values)
	return true, nil
}
func (*botSettings) RemoveChannelsBulk(context.Context, string, map[string]string, []string, bool) error {
	return channel.ErrUnavailable
}
func (*botSettings) RemoveDiscordChannel(context.Context, string, map[string]string) error {
	return channel.ErrUnavailable
}

type botInstallation interface {
	VerifyInstallation(context.Context) (string, string, error)
	StartInstallation() error
	StopInstallation()
	IsRunning() bool
	ValidateMember(context.Context, string, string) error
	DeliverInstallation(context.Context, channel.Action) error
}
type botFactory func(context.Context, persistence.SettingsStore) (botInstallation, error)
type botRuntime struct {
	botInstallation
	c         channel.Connection
	settings  *botSettings
	db        nativeStore
	responses bool
}

func (r *ChannelMessageRouter) OpenBots(slack *SlackService, discord *DiscordService, telegram *TelegramService) {
	if r == nil || r.native == nil || r.manager == nil {
		return
	}
	n := r.native
	n.bots = map[string]botFactory{
		"slack": func(ctx context.Context, b persistence.SettingsStore) (botInstallation, error) {
			return slack.NewInstallation(ctx, b)
		},
		"discord": func(ctx context.Context, b persistence.SettingsStore) (botInstallation, error) {
			return discord.NewInstallation(ctx, b)
		},
		"telegram": func(ctx context.Context, b persistence.SettingsStore) (botInstallation, error) {
			return telegram.NewInstallation(ctx, b)
		},
	}
	for provider := range n.bots {
		r.manager.Register(provider, n.openBot)
	}
}
func (r *ChannelMessageRouter) ManagedBots() bool {
	return r != nil && r.native != nil && r.native.bots != nil
}

// ManagedBotExecution identifies the sender bound at admission. Legacy adapters
// retain their own sender lookup even when managed installations are enabled.
func (r *ChannelMessageRouter) ManagedBotExecution(ctx context.Context, execution, connection string) (channel.Origin, bool, error) {
	if !r.ManagedBots() || connection == "" || strings.HasPrefix(connection, "legacy:") {
		return channel.Origin{}, false, nil
	}
	if execution == "" {
		return channel.Origin{}, false, channel.ErrUnavailable
	}
	o, managed, err := r.native.db.BotExecutionOrigin(ctx, execution)
	if err != nil {
		return channel.Origin{}, false, err
	}
	if o.ConnectionID != connection || o.Conversation == "" {
		return channel.Origin{}, false, channel.ErrUnavailable
	}
	return o, managed, nil
}

func botLabel(c channel.Connection) []byte {
	return []byte("bot/" + c.Provider + "/" + c.ID + "/" + c.Scope + "/" + c.Account)
}
func (n *NativeAccounts) sealBotSettings(c channel.Connection, values map[string]string) ([]byte, error) {
	raw, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	return n.vault.Seal(nil, nil, raw, botLabel(c)), nil
}
func (n *NativeAccounts) decryptBotSettings(c channel.Connection, sealed []byte) (map[string]string, error) {
	if n.vault == nil {
		return nil, channel.ErrUnavailable
	}
	raw, err := n.vault.Open(nil, nil, sealed, botLabel(c))
	var values map[string]string
	if err != nil || json.Unmarshal(raw, &values) != nil || values == nil {
		return nil, channel.ErrTerminal
	}
	return values, nil
}
func (n *NativeAccounts) botConfig(ctx context.Context, c channel.Connection) (*botSettings, error) {
	if n.vault == nil || n.bots[c.Provider] == nil {
		return nil, channel.ErrUnavailable
	}
	v := map[string]string{}
	if c.Revision != 0 {
		if c.CredentialRef != "channel_bots" {
			return nil, channel.ErrUnavailable
		}
		b, err := n.db.Mailbox(ctx, c)
		if err != nil {
			return nil, err
		}
		v, err = n.decryptBotSettings(c, b)
		if err != nil {
			return nil, err
		}
	}
	v["connection_id"] = c.ID
	return &botSettings{values: v}, nil
}
func (n *NativeAccounts) verifiedBot(ctx context.Context, c *channel.Connection, b *botSettings) (botInstallation, error) {
	bot, err := n.bots[c.Provider](ctx, b)
	if err != nil {
		return nil, err
	}
	var profile channel.IdentityProfile
	scope, id, err := bot.VerifyInstallation(channel.WithIdentityProfile(ctx, &profile))
	if err != nil || id == "" || scope == "" || c.Account != "" && (scope != c.Scope || id != c.Account) {
		bot.StopInstallation()
		if err != nil {
			return nil, err
		}
		return nil, channel.ErrAuthentication
	}
	c.Scope, c.Account = scope, id
	if name := strings.TrimSpace(profile.Username); name != "" {
		c.BotUsername = name
	}
	return bot, nil
}
func (n *NativeAccounts) openBot(ctx context.Context, c channel.Connection) (channel.Runtime, error) {
	ctx = persistence.WithServerMaintenance(ctx)
	b, err := n.botConfig(ctx, c)
	if err != nil {
		return nil, err
	}
	previous := c.BotUsername
	bot, err := n.verifiedBot(ctx, &c, b)
	if err != nil {
		return nil, err
	}
	if c.BotUsername != previous {
		// A label refresh must not block the connection or invalidate approvals.
		_ = n.db.RefreshBotUsername(ctx, c)
	}
	return &botRuntime{bot, c, b, n.db, botFlag(b.values[c.Provider+"_send_responses"])}, nil
}
func (b *botRuntime) Identity() (string, string)    { return b.c.Scope, b.c.Account }
func (b *botRuntime) Close()                        { b.StopInstallation() }
func (b *botRuntime) ReadyOnPulse() bool            { return true }
func (b *botRuntime) AutomaticRepliesEnabled() bool { return b.responses }
func (b *botRuntime) Run(ctx context.Context, g channel.Generation) error {
	_ = b.settings.Set(ctx, "lease", g.Lease)
	if b.c.Provider == "telegram" {
		offset, _, err := b.db.Checkpoint(persistence.WithServerMaintenance(ctx), b.c.ID)
		if err != nil {
			return err
		}
		b.settings.mu.Lock()
		b.settings.values["telegram_offset"] = offset
		b.settings.checkpoint = func(ctx context.Context, v string) error { return b.db.(botStore).BotCheckpoint(ctx, b.c, g.Lease, v) }
		b.settings.mu.Unlock()
	}
	start := b.StartInstallation
	if contextual, ok := b.botInstallation.(interface{ StartInstallationContext(context.Context) error }); ok {
		start = func() error { return contextual.StartInstallationContext(ctx) }
	}
	if err := start(); err != nil {
		return err
	}
	var warning string
	if b.c.Provider == "slack" {
		values, _ := b.settings.GetMany(ctx, []string{slackSettingScopes, SlackSettingBotTokenSource})
		warning = slackScopeWarning(values[slackSettingScopes], values[SlackSettingBotTokenSource])
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	var lastPoll time.Time
	for {
		if !b.IsRunning() {
			if e, ok := b.botInstallation.(interface{ InstallationError() error }); ok {
				return e.InstallationError()
			}
			return channel.ErrUnavailable
		}
		poll, polling := b.botInstallation.(interface{ LastTelegramPoll() time.Time })
		if polling {
			if latest := poll.LastTelegramPoll(); latest.After(lastPoll) {
				if !g.Pulse() {
					return channel.ErrConflict
				}
				lastPoll = latest
			}
		} else if !g.PulseWithWarning(warning) {
			return channel.ErrConflict
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
func (b *botRuntime) DiscordDMRecipient(ctx context.Context, id string) (string, error) {
	return b.botInstallation.(channel.DiscordDestinationResolver).DiscordDMRecipient(ctx, id)
}
func (b *botRuntime) DiscordThreadParent(ctx context.Context, id string) (string, error) {
	return b.botInstallation.(channel.DiscordThreadResolver).DiscordThreadParent(ctx, id)
}

var errBotMessageRejected = errors.New("bot message rejected by provider")

// A timeout is ambiguous and a rate limit has its own retry path.
func botPostRejected(status int) bool {
	return status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
}

// Discord and Telegram previously marked an initial 4xx as blocked. Preserve
// that retry policy without ever treating a partial message as unsent.
func chunkedPostFailure(status, accepted, total int) error {
	if accepted > 0 {
		return partialBotDelivery{nextPart: accepted, totalParts: total, rejected: botPostRejected(status)}
	}
	if botPostRejected(status) {
		return errors.Join(channel.ErrUnavailable, errBotMessageRejected)
	}
	if status >= 400 && status < 500 {
		return channel.ErrUnavailable
	}
	return errors.New("bot delivery unconfirmed")
}

// A partial send must never match RetryAfter. Only an explicit throttle
// supplies a delay and lets the queue resume instead of stopping.
type partialBotDelivery struct {
	nextPart, totalParts int
	delay                time.Duration
	rejected             bool
}

func (partialBotDelivery) Error() string { return "partial bot delivery" }

func (b *botRuntime) Send(ctx context.Context, a channel.Action) channel.Result {
	err := b.DeliverInstallation(ctx, a)
	var partial partialBotDelivery
	if errors.As(err, &partial) {
		result := channel.Result{NextPart: partial.nextPart, TotalParts: partial.totalParts, RetryAfter: partial.delay}
		if partial.rejected {
			result.RejectedBy = a.Origin.Provider
		}
		return result
	}
	var retry channel.RetryAfter
	if errors.As(err, &retry) {
		return channel.Result{SafeToRetry: true, RetryAfter: retry.Delay}
	}
	result := channel.Result{OK: err == nil, Blocked: errors.Is(err, channel.ErrUnavailable) || errors.Is(err, channel.ErrAuthentication)}
	if errors.Is(err, errBotMessageRejected) {
		result.RejectedBy = a.Origin.Provider
	}
	return result
}

type BotFields struct {
	ScopeWarning                                 string
	Name, ClientID, Mode, Team                   string
	Responses, Rich, HasToken, HasSecret, HasApp bool
}

func botFlag(value string) bool { return !strings.EqualFold(strings.TrimSpace(value), "false") }
func botFields(c channel.Connection, v map[string]string) *BotFields {
	return &BotFields{ScopeWarning: slackScopeWarning(v[slackSettingScopes], v[SlackSettingBotTokenSource]), Name: c.DisplayName, ClientID: v[SlackSettingClientID], Mode: v[SlackSettingBotTokenSource], Team: v[SlackSettingTeamName], Responses: botFlag(v[c.Provider+"_send_responses"]), Rich: botFlag(v[TelegramSettingRichMessagesV2]), HasToken: v[c.Provider+"_bot_token"] != "" || v[SlackSettingBotTokenOverride] != "", HasSecret: v[SlackSettingClientSecret] != "", HasApp: v[SlackSettingAppToken] != ""}
}

// The edit form submits defaults explicitly, even on older installations that
// have no stored value for those settings.
func effectiveBotSettings(provider string, values map[string]string) map[string]string {
	settings := maps.Clone(values)
	responses := provider + "_send_responses"
	settings[responses] = strconv.FormatBool(botFlag(values[responses]))
	if provider == "telegram" {
		settings[TelegramSettingRichMessagesV2] = strconv.FormatBool(botFlag(values[TelegramSettingRichMessagesV2]))
	}
	if provider == "slack" {
		if settings[SlackSettingBotTokenSource] == "" {
			settings[SlackSettingBotTokenSource] = SlackBotTokenSourceOAuth
		}
		// The team ID identifies the workspace. Slack may return the same grant in any order.
		delete(settings, SlackSettingTeamName)
		scopes := slackScopes(settings[slackSettingScopes])
		slices.Sort(scopes)
		settings[slackSettingScopes] = strings.Join(slices.Compact(scopes), ",")
	}
	return settings
}

var ErrBotListVerification = errors.New("Connection enabled, but some access list entries could not be verified. Review Inbound and Outbound in Permissions.")

func (r *ChannelMessageRouter) manageBot(ctx context.Context, project string, c channel.Connection, op NativeChange) error {
	n := r.native
	b, err := n.botConfig(ctx, c)
	if err != nil {
		return err
	}
	v := b.values
	originalName := c.DisplayName
	if op.Operation == "save" && op.OriginalName != nil && strings.TrimSpace(op.Installation) != "" {
		originalName = *op.OriginalName
	}
	resuming := !c.Enabled && op.Operation == "enable"
	reconnect := c.Revision != 0 && !botFields(c, v).HasToken
	var validate func(context.Context, string, string) error
	switch op.Operation {
	case "disable":
		c.Enabled = false
	case "disconnect":
		c.Enabled = false
		for _, key := range []string{c.Provider + "_bot_token", SlackSettingClientSecret, SlackSettingAppToken, SlackSettingBotTokenOverride, slackSettingScopes} {
			delete(v, key)
		}
	case "enable", "save", "test":
		before := c
		previousTeam := v[SlackSettingTeamName]
		var original map[string]string
		if op.Operation == "save" && c.Revision != 0 && !reconnect && !op.slackCallback && op.consent == nil {
			original = effectiveBotSettings(c.Provider, v)
		}
		if op.Operation == "enable" || op.Operation == "save" && !botFields(c, v).HasToken {
			c.Enabled = true
		}
		if op.Operation != "enable" {
			if c.Provider == "slack" && (op.slackCallback || op.BotValues[SlackSettingBotTokenOverride] != "" || op.BotValues[SlackSettingBotTokenSource] != "" && op.BotValues[SlackSettingBotTokenSource] != v[SlackSettingBotTokenSource]) {
				delete(v, slackSettingScopes)
			}
			for k, value := range op.BotValues {
				if value != "" && strings.HasPrefix(k, c.Provider+"_") {
					v[k] = value
				}
			}
			if name := strings.TrimSpace(op.Installation); name != "" {
				c.DisplayName = name
			}
		}
		if op.consent != nil {
			staged, err := n.bots["slack"](ctx, b)
			if err != nil {
				return err
			}
			slack := staged.(*SlackService)
			dest, err := slack.ConnectURL(ctx, op.redirect)
			if err != nil {
				return err
			}
			op.consent.URL = dest
			op.consent.finish = func(ctx context.Context, code, state string) error {
				if err := slack.HandleOAuthCallback(ctx, code, state, op.redirect); err != nil {
					return err
				}
				op.consent = nil
				op.slackCallback = true
				op.BotValues = b.values
				return r.ManageNative(ctx, project, op)
			}
			return nil
		}
		bot, err := n.verifiedBot(ctx, &c, b)
		if err != nil {
			if manualConnectionTest(ctx) {
				var retry channel.RetryAfter
				switch {
				case errors.As(err, &retry):
					return retry
				case errors.Is(err, ErrSlackAppScope):
					return ErrSlackAppScope
				case errors.Is(err, ErrSlackMissingScope):
					return ErrSlackMissingScope
				case errors.Is(err, channel.ErrAuthentication):
					return channel.ErrAuthentication
				case errors.Is(err, ErrConnectionTestNetwork), errors.Is(err, context.DeadlineExceeded):
					return ErrConnectionTestNetwork
				case errors.Is(err, channel.ErrConflict):
					return channel.ErrConflict
				default:
					return ErrConnectionTestTemporary
				}
			}
			return channel.ErrAuthentication
		}
		defer bot.StopInstallation()
		if op.slackCallback && len(missingSlackPermissionScopes(v[slackSettingScopes])) != 0 {
			return ErrSlackReadScopes
		}
		if reconnect {
			validate = bot.ValidateMember
		}
		if op.Operation == "test" {
			return nil
		}
		if c.DisplayName == "" {
			c.DisplayName = c.Account
		}
		c.CredentialRef = "channel_bots"
		// Unchanged forms and label-only edits preserve the approval revision
		// unless SaveBotLabels detects a project assignment change.
		if original != nil && maps.Equal(original, effectiveBotSettings(c.Provider, v)) {
			// The workspace label lives inside the sealed Slack settings.
			var sealed []byte
			if c.Provider == "slack" && v[SlackSettingTeamName] != previousTeam {
				sealed, err = n.sealBotSettings(c, v)
				if err != nil {
					return err
				}
			}
			saved, err := n.db.SaveBotLabels(ctx, project, c, op.Assignment, originalName, sealed)
			if err != nil {
				return err
			}
			if saved {
				labelsChanged := before.DisplayName != c.DisplayName || before.BotUsername != c.BotUsername
				return r.finishUnchangedSave(ctx, c, labelsChanged)
			}
		}
	default:
		return channel.ErrUnavailable
	}
	sealed, err := n.sealBotSettings(c, v)
	if err != nil {
		return err
	}
	// The sealed settings survive disconnect. Expose only credential presence
	// to policy selection, preserving review metadata and connection identity.
	var metadata map[string]json.RawMessage
	if json.Unmarshal([]byte(c.Config), &metadata) != nil || metadata == nil {
		return channel.ErrUnavailable
	}
	if botFields(c, v).HasToken {
		delete(metadata, "disconnected")
	} else {
		metadata["disconnected"] = json.RawMessage("true")
	}
	config, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	c.Config = string(config)
	if err := n.db.SaveBot(ctx, project, c, op.Assignment, sealed, originalName, validate); err != nil {
		return err
	}
	if !c.Enabled {
		r.alerts.notifyConnectionAccess(ctx)
	}
	if n.mail != nil && n.mail.startAllowed() {
		if err := r.ReloadConnections(ctx); err != nil {
			return err
		}
	}
	if resuming && r.verifyEnabledConnection(ctx, c.Provider, c.ID) != nil {
		return ErrBotListVerification
	}
	return nil
}

// Validate outside the SQLite writer. The transaction checks the snapshot
// version and installation revision before consuming the results.
func (r *ChannelMessageRouter) validatePermissionMembers(ctx context.Context, project string, changes []channel.Changes, save, restoring bool) (context.Context, error) {
	proofs := map[channel.BotProof]bool{}
	for _, change := range changes {
		isX := change.Provider == "x" && r.xAccounts != nil
		if len(change.Edits) == 0 || (!isX && (!r.ManagedBots() || !channel.IsBot(change.Provider))) {
			continue
		}
		snaps, err := r.connections.Permissions(ctx, project, []channel.Changes{{Provider: change.Provider}}, false)
		if err != nil {
			return ctx, err
		}
		s := snaps[0]
		if s.Version != change.Version {
			return ctx, channel.ErrConflict
		}
		known, err := r.knownMembers(ctx, project, s, change.Edits)
		if err != nil {
			return ctx, err
		}
		byID := map[string]channel.Connection{}
		if !isX {
			all, err := r.connections.Desired(ctx)
			if err != nil {
				return ctx, err
			}
			for _, c := range all {
				byID[c.ID] = c
			}
		}
		inherited := make([]bool, len(change.Edits))
		for _, a := range s.Accounts {
			var bot botInstallation
			// Open the adapter lazily. Rebinding a known person only needs the
			// current installation and grant revisions from the database.
			validate := func(ctx context.Context, field, id string) error {
				if bot == nil {
					c := byID[a.ID]
					b, err := r.native.botConfig(ctx, c)
					if err != nil {
						return err
					}
					bot, err = r.native.verifiedBot(ctx, &c, b)
					if err != nil {
						return err
					}
				}
				return bot.ValidateMember(ctx, field, id)
			}
			defer func() {
				if bot != nil {
					bot.StopInstallation()
				}
			}()
			// Replay list edits in save order. A reset may inherit a default
			// changed earlier in this same request, or affect a later edit.
			staged := channel.Document{"": {}, a.ID: {}}
			for field, v := range s.Defaults {
				staged[""][field] = v.Rule
			}
			for field, v := range a.Values {
				if !s.Fields[field].List {
					continue
				}
				var own channel.Rule
				if !v.InheritsList {
					own.Members = append([]channel.Member{}, v.Members...)
				}
				if !v.InheritsMode {
					own.Mode = v.Mode
				}
				staged[a.ID][field] = own
			}
			failedUsers := map[string]bool{}
			checkInbound := false
			for i, e := range change.Edits {
				f := s.Fields[e.Field]
				if !f.List || (e.Op == "mode" && !isX) {
					continue
				}
				id := a.ID
				before := staged.Resolve(a.ID, e.Field, f)
				if slices.Contains(e.IDs, "") && s.CanEditDefaults {
					id = ""
					inherited[i] = inherited[i] || before.InheritsList
				} else if !slices.Contains(e.IDs, a.ID) {
					continue
				}
				if err := staged.Apply(id, e, f); err != nil {
					return ctx, err
				}
				// Enabling a receiver or switching modes can activate an unchanged sender list.
				if isX && (e.Field == "inbound.account" || e.Field == "inbound.sender") {
					switch e.Op {
					case "mode", "defaults":
						checkInbound = checkInbound || id != "" || before.InheritsMode
					case "add", "replace", "reset_list":
						if e.Field == "inbound.account" && (id != "" || before.InheritsList) {
							checkInbound = true
						}
					}
				}
				if e.Op == "mode" || e.Op == "remove" || (id == "" && !before.InheritsList) {
					continue
				}
				members := e.Members
				reset := e.Op == "reset_list" || e.Op == "defaults"
				if reset {
					if before.InheritsList {
						continue
					}
					members = staged.Resolve(a.ID, e.Field, f).Members
				}
				for _, m := range members {
					if e.Op == "add" && slices.Contains(before.Members, m) && !slices.Contains(a.Values[e.Field].UnverifiedIDs, m.ID) && !slices.Contains(e.RefreshIDs, m.ID) {
						continue
					}
					proof := channel.BotProof{Connection: a.ID, Field: e.Field, ID: m.ID, Revision: a.Revision}
					if proofs[proof] {
						continue
					}
					if err := ctx.Err(); err != nil {
						return ctx, err
					}
					// A saved user can appear in multiple lists. Avoid repeating a
					// failed identity lookup, especially for metered X requests.
					user := channel.UserIdentityField(change.Provider, e.Field, m.ID)
					if restoring && (user && failedUsers[m.ID] || slices.Contains(a.Values[e.Field].IneligibleSenderIDs, m.ID)) {
						continue
					}
					var err error
					if isX {
						err = r.xAccounts.verifyPermissionMember(ctx, project, a, proof, save, proofs, known)
					} else {
						c := byID[a.ID]
						if c.Revision != a.Revision {
							return ctx, channel.ErrConflict
						}
						var check destinationCheck
						if !user && !restoring && validDestinationDraft(change.Draft) && !slices.Contains(e.RefreshIDs, m.ID) {
							check = draftDestination(ctx, project, change, proof)
							if r.native.destinations.valid(ctx, check) {
								proofs[proof] = true
								continue
							}
						}
						if channel.VerifyBotMember(ctx, known, c, e.Field, m.ID, validate) != nil {
							err = channel.ErrInvalidPolicy
						} else {
							proofs[proof] = true
							// Reset has no Add step. Its first preview verifies the inherited destination.
							if reset && !save && check.draft != "" {
								r.native.destinations.record(ctx, []destinationCheck{check}, true)
							}
						}
					}
					if err != nil {
						if !restoring || !errors.Is(err, channel.ErrInvalidPolicy) {
							return ctx, err
						}
						if user {
							failedUsers[m.ID] = true
						}
					}
				}
			}
			// Automatic verification already includes the pending senders.
			if checkInbound && !restoring {
				receiver := staged.Resolve(a.ID, "inbound.account", s.Fields["inbound.account"])
				senders := staged.Resolve(a.ID, "inbound.sender", s.Fields["inbound.sender"])
				for _, e := range inheritedXChecks(a, receiver, senders) {
					for _, m := range e.Members {
						proof := channel.BotProof{Connection: a.ID, Field: e.Field, ID: m.ID, Revision: a.Revision}
						if err := r.xAccounts.verifyPermissionMember(ctx, project, a, proof, save, proofs, known); err != nil {
							return ctx, err
						}
					}
				}
			}
		}
		if !isX || !s.CanEditDefaults {
			continue
		}
		// When every account overrides a default list, verify through one
		// enabled account without granting that account a member proof.
		for i, e := range change.Edits {
			if inherited[i] || !slices.Equal(e.IDs, []string{""}) || len(e.Members) == 0 || (e.Op != "add" && e.Op != "replace") {
				continue
			}
			switch e.Field {
			case "inbound.sender", "outbound.user", "outbound.public":
			default:
				continue
			}
			idx := slices.IndexFunc(s.Accounts, func(a channel.AccountPolicy) bool { return a.Enabled && a.XAccount != "" })
			if idx < 0 {
				return ctx, fmt.Errorf("%w. Enable an X account to verify this list.", channel.ErrInvalidPolicy)
			}
			a := s.Accounts[idx]
			for _, m := range e.Members {
				proof := channel.BotProof{Field: e.Field, ID: m.ID, Revision: s.Revision}
				accountProof := channel.BotProof{Connection: a.ID, Field: e.Field, ID: m.ID, Revision: a.Revision}
				if !proofs[proof] && !proofs[accountProof] {
					if err := r.xAccounts.validatePermissionUser(ctx, project, a, e.Field, m.ID, save, known); err != nil {
						return ctx, err
					}
				}
				proofs[proof] = true
			}
		}
	}
	return channel.WithBotProofs(ctx, proofs), nil
}

var ErrSlackReadScopes = errors.New("Slack did not confirm the read scopes needed for Permissions. Check the Slack app’s bot scopes and reconnect.")

// SlackConsent holds a private staged configuration until the one-time
// callback has been authenticated by the existing Channels OAuth handler.
type SlackConsent struct {
	URL    string
	finish func(context.Context, string, string) error
}

func (r *ChannelMessageRouter) BeginSlackConsent(ctx context.Context, project, redirect string, op NativeChange) (SlackConsent, error) {
	var out SlackConsent
	if op.Provider != "slack" || op.BotValues[SlackSettingBotTokenSource] != SlackBotTokenSourceOAuth {
		return out, channel.ErrUnavailable
	}
	op.Operation = "save"
	op.consent = &out
	op.redirect = redirect
	err := r.ManageNative(ctx, project, op)
	return out, err
}
func (c SlackConsent) Finish(ctx context.Context, code, state string) error {
	if c.finish == nil {
		return channel.ErrUnavailable
	}
	return c.finish(ctx, code, state)
}

// BotWorkTools reconstructs the original adapter on queue promotion. Always
// verify the saved principal before exposing tools or starting a model run.
func (r *ChannelMessageRouter) BotWorkTools(ctx context.Context, reply ChannelReplyContext) (*llmcontracts.RuntimeTools, error) {
	if !r.ManagedBots() {
		return nil, nil
	}
	o, err := r.workOrigin(ctx)
	if err != nil {
		return nil, err
	}
	if !channel.IsBot(o.Provider) || o.Assignment == 0 || o.Sender == "" {
		if reply.ConnectionID != "" && channel.IsBot(reply.Source) && !strings.HasPrefix(reply.ConnectionID, "legacy:") {
			return nil, channel.ErrUnavailable
		}
		return nil, nil
	}
	p, ok := models.PrincipalFromContext(ctx)
	if !ok || o.Principal != p.UserID || reply.ConnectionID != "" && reply.ConnectionID != o.ConnectionID {
		return nil, channel.ErrUnavailable
	}
	live, err := r.connections.Resolve(ctx, o.Project, o.Provider, o.ConnectionID)
	o, ok = o.WithCurrentRevision(live)
	if err != nil || !ok {
		return nil, channel.ErrUnavailable
	}
	var tools *llmcontracts.RuntimeTools
	err = r.manager.WithBot(ctx, o, func(ctx context.Context, rt channel.Runtime) error {
		b, ok := rt.(*botRuntime)
		if !ok {
			return channel.ErrUnavailable
		}
		switch s := b.botInstallation.(type) {
		case *DiscordService:
			if err := s.ValidateDiscordOrigin(ctx, o); err != nil {
				return err
			}
			thread := ""
			if o.TargetKind == "channel" && o.AdmissionTarget != o.Conversation {
				thread = o.Conversation
			}
			tools = s.buildDiscordActionToolRuntimeForTask(o.Project, r.task, discordActionContext{origin: o, ChannelID: o.Conversation, ThreadID: thread, MessageID: o.Parent, UserID: o.Sender}, nil)
		case *SlackService:
			tools = s.InstallationTools(o, r.task)
		case *TelegramService:
			chat, err := strconv.ParseInt(o.Conversation, 10, 64)
			if err != nil {
				return channel.ErrUnavailable
			}
			sender, err := strconv.ParseInt(o.Sender, 10, 64)
			if err != nil {
				return channel.ErrUnavailable
			}
			tools = s.buildTelegramActionToolRuntimeForTask(o.Project, r.task, chat, sender, nil, o)
		default:
			return channel.ErrUnavailable
		}
		_, err := r.authorizeBotAction(ctx, o)
		return err
	})
	return tools, err
}
