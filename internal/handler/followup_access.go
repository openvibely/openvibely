package handler

import (
	"context"
	"errors"
	"strconv"

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
)

func (h *Handler) followupUserID(userID string) string {
	if userID == "" && h.authMode == auth.AuthModeDisabled {
		return models.BootstrapUserID
	}
	return userID
}

func (h *Handler) followupUserContext(ctx context.Context, userID string) (context.Context, error) {
	ctx = h.followupAuthorizationContext(ctx)
	if h.projectAccessSvc == nil {
		return ctx, nil
	}
	userID = h.followupUserID(userID)
	if userID == "" || h.organizationSvc == nil {
		return ctx, authz.ErrDenied
	}
	user, err := h.organizationSvc.Store.UserByID(ctx, userID)
	if err != nil {
		return ctx, err
	}
	if user == nil || user.Disabled || user.Role == "" {
		return ctx, authz.ErrDenied
	}
	return models.WithPrincipal(ctx, user.Principal), nil
}

func (h *Handler) requireBotSender(ctx context.Context, params streamingResponseParams) error {
	reply := params.ChannelReply
	principal, ok := models.PrincipalFromContext(ctx)
	if !ok || principal.UserID == "" {
		return authz.ErrDenied
	}
	provider := reply.Source
	if channel.IsBot(string(params.Surface)) {
		if provider != "" && provider != string(params.Surface) {
			return authz.ErrDenied
		}
		provider = string(params.Surface)
	}
	o, managed, err := h.channelMessageRouter.ManagedBotExecution(ctx, params.ExecID, reply.ConnectionID)
	if errors.Is(err, channel.ErrUnavailable) {
		return authz.ErrDenied
	}
	if err != nil {
		return err
	}
	if managed {
		// CheckExecutionGoal below revalidates the grant and current inbound rules.
		if o.Assignment == 0 || o.Provider != provider || o.Project != params.ProjectID || o.Principal != principal.UserID || o.Sender == "" {
			return authz.ErrDenied
		}
		switch provider {
		case models.TaskOriginTelegram:
			// Queued managed messages store the sender only in the origin.
			if reply.TelegramUserID != 0 && strconv.FormatInt(reply.TelegramUserID, 10) != o.Sender {
				return authz.ErrDenied
			}
		case models.TaskOriginDiscord:
			if reply.DiscordUserID != o.Sender {
				return authz.ErrDenied
			}
		case models.TaskOriginSlack:
			if reply.SlackTeamID != o.Scope || reply.SlackUserID != o.Sender {
				return authz.ErrDenied
			}
		}
		return nil
	}

	// Historical turns depend on the original provider-specific sender binding.
	var mapped string
	switch provider {
	case models.TaskOriginTelegram:
		sender := reply.TelegramUserID
		if identity, found := models.TelegramIngressIdentityFromContext(ctx); found && sender == 0 {
			sender = identity.ExternalUserID
		}
		resolver, supported := h.telegramAuthRepo.(interface {
			ResolveApplicationUser(context.Context, int64) (string, error)
		})
		if sender == 0 || !supported {
			return authz.ErrDenied
		}
		mapped, err = resolver.ResolveApplicationUser(ctx, sender)
	case models.TaskOriginDiscord:
		if h.discordAuthRepo == nil || reply.DiscordUserID == "" {
			return authz.ErrDenied
		}
		mapped, err = h.discordAuthRepo.ResolveApplicationUser(ctx, params.ProjectID, reply.DiscordUserID)
	case models.TaskOriginSlack:
		if h.slackAuthRepo == nil || reply.SlackTeamID == "" || reply.SlackUserID == "" {
			return authz.ErrDenied
		}
		mapped, err = h.slackAuthRepo.ResolveApplicationUser(ctx, params.ProjectID, reply.SlackTeamID, reply.SlackUserID)
	}
	if err != nil {
		return err
	}
	if mapped != principal.UserID {
		return authz.ErrDenied
	}
	return nil
}

func (h *Handler) requireFollowupAccess(ctx context.Context, params streamingResponseParams) error {
	ctx = h.followupAuthorizationContext(ctx)
	if h.projectAccessSvc == nil {
		return nil
	}
	if h.authMode != auth.AuthModeDisabled && isBotChannelRun(params) {
		if err := h.requireBotSender(ctx, params); err != nil {
			return err
		}
	}
	if h.taskRepo == nil {
		return authz.ErrDenied
	}
	task, err := h.taskRepo.GetByID(ctx, params.TaskID)
	if err != nil {
		return err
	}
	if task == nil || task.ProjectID != params.ProjectID {
		return authz.ErrDenied
	}
	if h.authMode != auth.AuthModeDisabled && isEmailChannelRun(params) {
		if _, err := h.emailTaskContext(ctx, params.ExecID, params.ProjectID, params.ChannelReply); err != nil {
			return err
		}
	}
	if h.authMode != auth.AuthModeDisabled && authz.VerifiedChannelOrigin(task.CreatedVia) {
		if h.runIdentities == nil {
			return authz.ErrDenied
		}
		check := persistence.FollowupCheck{ExecutionID: params.ExecID, InputID: params.queueScopeInputID}
		if params.IsTaskFollowup && persistence.WebFollowupSource(params.InputOrigin, params.InputOriginAgent) &&
			(params.Surface == "" || params.Surface == chatcontrol.SurfaceWeb) && params.ChannelReply.ConnectionID == "" &&
			(params.ChannelReply.Source == "" || params.ChannelReply.Source == models.TaskOriginWeb) {
			check.AllowWeb = true
			check.ExecutionID = firstNonEmpty(params.ExecID, params.RetrySourceExecutionID)
		}
		if err := h.runIdentities.RequireChannelTaskProvenance(persistence.WithFollowupCheck(ctx, check), task.ID); err != nil {
			return err
		}
	}
	if params.ExecID != "" {
		if h.runIdentities == nil {
			return authz.ErrDenied
		}
		userID, found, err := h.runIdentities.ExecutionUser(ctx, params.ExecID)
		if err != nil {
			return err
		}
		if found {
			if userID == "" && h.authMode == auth.AuthModeDisabled {
				userID = models.BootstrapUserID
			}
			principal, ok := models.PrincipalFromContext(ctx)
			if !ok || userID == "" || principal.UserID != userID {
				return authz.ErrDenied
			}
		} else if h.authMode != auth.AuthModeDisabled {
			return authz.ErrDenied
		}
		// Scope and provenance checks also apply to auth-off legacy runs that
		// have no saved executor; absence is never permission to borrow a run.
		if err := h.runIdentities.CheckExecutionGoal(ctx, params.ExecID, params.TaskID); err != nil {
			return err
		}
	}
	if err := h.projectAccessSvc.Require(ctx, task.ProjectID, authz.Edit); err != nil {
		return err
	}
	if isGoalContinuation(params.InputOrigin, params.InputOriginAgent) {
		p, _ := models.PrincipalFromContext(ctx)
		_, err := h.queuedGoalContinuationContext(ctx, models.ThreadInput{TaskID: params.TaskID, GoalID: params.GoalID, AuthorUserID: p.UserID, Source: params.InputOrigin, OriginAgent: params.InputOriginAgent})
		return err
	}
	return nil
}

func (h *Handler) rejectUnauthorizedQueuedFollowup(ctx context.Context, input models.ThreadInput, cause error) error {
	if !errors.Is(cause, authz.ErrDenied) || h.threadInputRepo == nil || input.ID == "" {
		return cause
	}
	// Database outages remain retryable. Only an explicit authorization denial
	// cancels the row; CancelPending cannot alter an already-applied input.
	if _, err := h.threadInputRepo.CancelPending(persistence.WithServerMaintenance(context.WithoutCancel(ctx)), input.ID); err != nil {
		return cause
	}
	if h.broadcaster != nil {
		h.broadcaster.Publish(events.TaskEvent{Type: events.TaskThreadInputCancelled, ProjectID: input.ProjectID, TaskID: input.TaskID, PendingInputID: input.ID, Message: "Queued follow-up cancelled because access is no longer available"})
	}
	h.recheckSwarmAfterInputCancellation(context.WithoutCancel(ctx), &input)
	go h.PromoteQueuedTaskThreadInput(input.TaskID)
	return cause
}

func isBotChannelRun(params streamingResponseParams) bool {
	return channel.IsBot(params.ChannelReply.Source) || channel.IsBot(string(params.Surface))
}

func isVerifiedChannelRun(params streamingResponseParams) bool {
	return isEmailChannelRun(params) || isBotChannelRun(params)
}

func isEmailChannelRun(params streamingResponseParams) bool {
	return params.ChannelReply.Source == models.TaskOriginEmail || params.Surface == chatcontrol.SurfaceEmail
}

func (h *Handler) followupAuthorizationContext(ctx context.Context) context.Context {
	if h.projectAccessSvc != nil && h.authMode != auth.AuthModeDisabled {
		return models.WithRequiredReviewerIdentity(ctx)
	}
	return ctx
}

// Only a verified execution may carry an email sender into another task.
func (h *Handler) emailTaskContext(ctx context.Context, execution, project string, reply service.ChannelReplyContext) (context.Context, error) {
	if execution == "" || reply.Source != models.TaskOriginEmail || reply.ConnectionID == "" {
		return ctx, authz.ErrDenied
	}
	bound, err := h.channelMessageRouter.ForWork("", execution).FollowupContext(ctx, reply)
	if errors.Is(err, channel.ErrUnavailable) {
		return ctx, authz.ErrDenied
	}
	if err != nil {
		return ctx, err
	}
	o, ok := persistence.FollowupOrigin(bound)
	actor, hasActor := models.PrincipalFromContext(ctx)
	if !ok || !hasActor || !o.EmailVerified || o.Principal != actor.UserID || o.Project != project || o.Sender != reply.EmailFrom || o.ConnectionID != reply.ConnectionID {
		return ctx, authz.ErrDenied
	}
	return bound, nil
}
