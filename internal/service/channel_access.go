package service

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
)

type projectChannels interface {
	ProjectChannels(context.Context, string, []models.ChannelAccess, bool) ([]models.ChannelAccess, error)
	IncomingRule(context.Context, channel.Origin) (models.ChannelRule, models.ChannelAccess, error)
	AcceptRoute(context.Context, persistence.Tx, channel.Event, models.ChannelRule, string) error
}

func (r *ChannelMessageRouter) ProjectChannels(ctx context.Context, project string, changes []models.ChannelAccess, routing bool) ([]models.ChannelAccess, string, error) {
	if r == nil || r.requireProject(ctx, project, authz.Manage) != nil {
		return nil, "", authz.ErrDenied
	}
	store, ok := r.connections.(projectChannels)
	if !ok {
		return nil, "", channel.ErrUnavailable
	}
	accounts, err := store.ProjectChannels(ctx, project, changes, routing)
	if err != nil || len(changes) == 0 || routing {
		return accounts, "", err
	}
	r.alerts.notifyConnectionAccess(ctx)
	warning := ""
	changed := make(map[string]bool, len(changes))
	for _, a := range changes {
		changed[a.ID] = true
	}
	for _, a := range accounts {
		if changed[a.ID] && a.Enabled && a.Active && (a.Provider == "x" || channel.IsBot(a.Provider)) {
			if err := r.verifyAssignedLists(ctx, project, a.Provider, a.ID); err != nil {
				warning = "Access saved. Some access list entries could not be verified. Review Inbound and Outbound."
			}
		}
	}
	if r.manager != nil && r.ReloadConnections(ctx) != nil {
		warning = "Access saved. Could not reload all connections."
	}
	return accounts, warning, nil
}

// Global enable restores only missing verifications. A failed lookup in one
// project must not prevent the others from resuming.
func (r *ChannelMessageRouter) verifyEnabledConnection(ctx context.Context, provider, id string) error {
	projects, err := r.connections.AssignedProjects(ctx, id, true)
	if err != nil {
		return err
	}
	for _, project := range projects {
		if e := r.verifyAssignedLists(ctx, project, provider, id); e != nil {
			err = errors.Join(err, e)
		}
	}
	return err
}

// A new project grant invalidates both custom and inherited list verification.
// Re-adding existing members refreshes their proofs without changing the lists.
func (r *ChannelMessageRouter) verifyAssignedLists(ctx context.Context, project, provider, id string) error {
	change := channel.Changes{Provider: provider}
	rows, err := r.connections.Permissions(ctx, project, []channel.Changes{change}, false)
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return channel.ErrUnavailable
	}
	change.Version = rows[0].Version
	for _, a := range rows[0].Accounts {
		if a.ID != id || !a.Enabled {
			continue
		}
		for field, value := range a.Values {
			// Bind dormant lists too. Changing the mode later requires no lookups.
			var missing []channel.Member
			for _, m := range value.Members {
				for _, key := range value.UnverifiedIDs {
					if key == m.ID && !(provider == "x" && field == "inbound.account" && m.ID != a.XAccount) {
						missing = append(missing, m)
						break
					}
				}
			}
			if len(missing) > 0 {
				change.Edits = append(change.Edits, channel.Edit{Field: field, IDs: []string{id}, Op: "add", Members: missing})
			}
		}
		return r.verifySavedMembers(ctx, project, a, change)
	}
	return nil
}

// Automatic checks only rebind existing entries. Keep failed members on their
// saved lists without granting them a proof. Commit the successes together
// against the original policy version so a concurrent edit wins.
func (r *ChannelMessageRouter) verifySavedMembers(ctx context.Context, project string, a channel.AccountPolicy, change channel.Changes) error {
	if len(change.Edits) == 0 {
		return nil
	}
	if r.requireProject(ctx, project, authz.Manage) != nil {
		return authz.ErrDenied
	}
	ctx = channel.WithVerifiedIdentities(ctx, map[channel.IdentityKey]channel.IdentityProfile{})
	ctx, err := r.validatePermissionMembers(ctx, project, []channel.Changes{change}, true, true)
	if err != nil {
		return err
	}
	var warning error
	for i := range change.Edits {
		e := &change.Edits[i]
		e.Members = slices.DeleteFunc(e.Members, func(m channel.Member) bool {
			if channel.HasBotProof(ctx, channel.BotProof{Connection: a.ID, Field: e.Field, ID: m.ID, Revision: a.Revision}) {
				return false
			}
			warning = channel.ErrInvalidPolicy
			return true
		})
	}
	change.Edits = slices.DeleteFunc(change.Edits, func(e channel.Edit) bool { return len(e.Members) == 0 })
	if len(change.Edits) > 0 {
		if _, err := r.connections.Permissions(ctx, project, []channel.Changes{change}, true); err != nil {
			return err
		}
	}
	return warning
}

// Only explicit denials and validation failures are permanent. Unknown errors,
// including concurrent route changes, must remain eligible for retry.
func taskRouteRejection(err error) string {
	switch {
	case errors.Is(err, ErrRouteModelUnavailable):
		return ErrRouteModelUnavailable.Error()
	case errors.Is(err, persistence.ErrProjectDenied):
		return "access denied for the project or a configured resource"
	case errors.Is(err, ErrTaskTitleRequired), errors.Is(err, ErrTaskPromptRequired), errors.Is(err, ErrInvalidTaskPriority),
		errors.Is(err, ErrTaskGoalTooLong), errors.Is(err, models.ErrInvalidTaskTag), errors.Is(err, channel.ErrInvalidPolicy):
		return "invalid task settings"
	default:
		return ""
	}
}

// ValidateChannelRouteSource checks the ID used for inbound matching without
// contacting the provider. An empty source is the account's fallback rule.
func ValidateChannelRouteSource(provider, source string) error {
	if source == "" {
		return nil
	}
	switch provider {
	case "slack":
		// Direct messages match the sender, not the D-prefixed conversation.
		isChannel := slackNativeTargetPattern.MatchString(source) && !strings.HasPrefix(source, "D")
		if !isChannel && !slackUserTargetPattern.MatchString(source) {
			return errors.New("Enter a Slack channel ID (C or G) or a user ID (U) for direct messages.")
		}
	case "discord":
		if !discordID(source) {
			return errors.New("Enter a numeric Discord channel or user ID.")
		}
	case "telegram":
		chat, topic, hasTopic := strings.Cut(source, ":")
		if _, _, err := telegramDestination(chat, topic); err != nil || hasTopic && topic == "" {
			return errors.New("Enter a numeric Telegram chat ID, optionally followed by a topic ID (e.g. -1001234567890:42).")
		}
	default:
		return errors.New("This connection only supports the default routing source.")
	}
	return nil
}

// Return handled separately from successful handoff. A refused Task route
// must never fall through to Chat.
func routeIncoming(ctx context.Context, opts channelChatIngressOptions, e channel.Event) (bool, bool) {
	r := opts.Router
	store, ok := r.connections.(projectChannels)
	if !ok || e.Origin.Assignment == 0 {
		return false, false
	}
	rule, account, err := store.IncomingRule(ctx, e.Origin)
	if err != nil {
		return true, false
	}
	if rule.Destination == "" || rule.Destination == "chat" {
		return false, false
	}
	if channel.IsBot(e.Origin.Provider) {
		release, err := r.leaseBotEvent(ctx, &e)
		if err != nil {
			return true, false
		}
		defer release()
	}
	if rule.Destination == "off" {
		e.WorkKind = "skip"
		_, err = r.connections.Accept(ctx, e, func(persistence.Tx) (string, error) { return "ignored", nil })
	} else {
		if rule.Destination != "task" || opts.TaskSvc == nil {
			return true, false
		}
		failed := func(err error) (bool, bool) {
			if e.Claim != "" && channel.IsBot(e.Origin.Provider) {
				if reason := taskRouteRejection(err); reason != "" {
					failInbound(ctx, reason, true)
				} else {
					failInbound(ctx, "task creation failed", false)
				}
			}
			if opts.OnTaskRouteError != nil {
				opts.OnTaskRouteError(err)
			}
			return true, false
		}
		if err := r.requireProject(ctx, opts.ProjectID, authz.Edit); err != nil {
			return failed(err)
		}
		text := strings.TrimSpace(opts.Message)
		if text == "" {
			return failed(ErrTaskPromptRequired)
		}
		title := strings.ReplaceAll(rule.Title, "{{message}}", text)
		if title == "" && e.Origin.Provider == "email" {
			title = strings.TrimSpace(e.Origin.EmailSubject)
		}
		if title == "" {
			title = strings.SplitN(text, "\n", 2)[0]
		}
		if chars := []rune(title); len(chars) > 120 {
			title = string(chars[:120])
		}
		prompt := strings.ReplaceAll(rule.Prompt, "{{message}}", text)
		if prompt == "" {
			prompt = text
		}
		d := rule.Defaults
		if err := r.alerts.CheckRouteModelForDelivery(ctx, opts.LLMConfigRepo, opts.ProjectID, account, rule.Source, d.AgentID); err != nil {
			return failed(err)
		}
		task := &models.Task{Title: title, Prompt: prompt, ProjectID: opts.ProjectID, Priority: rule.Priority, Category: d.Category, Tag: d.Tag, CreatedVia: opts.Source, GitAutoAction: rule.Auto, GitAutoTrigger: d.GitAutoTrigger, MergeTargetBranch: rule.Branch}
		if rule.Auto == models.GitCreatePR {
			task.AutoPRTargetURL = d.AutoPRTargetURL
		}
		if rule.Agent != "" {
			task.AgentDefinitionID = &rule.Agent
		}
		switch d.AgentID {
		case "", models.TaskModelDefault:
			task.ModelSelection = models.TaskModelDefault
		case models.TaskModelAuto:
			task.ModelSelection = models.TaskModelAuto
		default:
			task.AgentID = &d.AgentID
			task.ModelSelection = models.TaskModelExplicit
		}
		if task.NormalizeGitSettings() != nil {
			return failed(channel.ErrInvalidPolicy)
		}
		e.WorkKind = "task"
		for i := 0; i < 2; i++ {
			err = opts.TaskSvc.CreateWithGoalAndCallback(ctx, task, d.Goal, func(tx persistence.Tx) error {
				if err := store.AcceptRoute(ctx, tx, e, rule, task.ID); err != nil {
					return err
				}
				if opts.RouteContext != nil {
					return opts.RouteContext(ctx, tx, task.ID)
				}
				return nil
			})
			if !errors.Is(err, ErrDuplicateTask) {
				break
			}
			task.Title = title + " (" + persistence.NewID()[:8] + ")"
		}
		if err != nil && !errors.Is(err, channel.ErrAlreadyReceived) {
			return failed(err)
		}
	}
	if errors.Is(err, channel.ErrAlreadyReceived) {
		err = nil
	}
	if err == nil {
		if rule.Destination == "off" && opts.OnRouteSkipped != nil {
			opts.OnRouteSkipped()
		} else if opts.OnDurableHandoff != nil {
			opts.OnDurableHandoff()
		}
	}
	return true, err == nil
}

// WebhookConnections is local to the server that owns the URL and OAuth inventory.
type WebhookConnections interface {
	Deliveries(context.Context, *models.WebhookEndpoint) ([]*models.WebhookEndpoint, error)
	GlobalWebhook(context.Context, string, *models.WebhookEndpoint) (*models.WebhookEndpoint, error)
	GlobalWebhookCards(context.Context, int, int, persistence.WebhookCardFilter) ([]models.WebhookEndpoint, error)
}

func (r *ChannelMessageRouter) WebhookConnections() WebhookConnections {
	if r == nil {
		return nil
	}
	db, _ := r.connections.(WebhookConnections)
	return db
}
