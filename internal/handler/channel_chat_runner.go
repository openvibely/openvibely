package handler

import (
	"context"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
)

// StartChannelChatRun hands a channel-origin chat turn to the same streaming
// processor used by web/API Chat so pending steering and queued promotion are
// applied consistently across all chat surfaces.
func (h *Handler) StartChannelChatRun(ctx context.Context, req service.ChannelChatRunRequest) {
	if req.ExecID == "" || req.TaskID == "" || req.ProjectID == "" {
		return
	}
	h.startStreamingResponse(streamingResponseParams{
		ExecID:                      req.ExecID,
		PrincipalID:                 channelRunPrincipalID(ctx),
		TaskID:                      req.TaskID,
		Message:                     req.Message,
		Agent:                       req.Agent,
		ChatHistory:                 filterChatHistory(req.ChatHistory, req.ExecID),
		ProjectID:                   req.ProjectID,
		SystemContext:               req.SystemContext,
		AttachmentContext:           req.AttachmentContext,
		WorkDir:                     req.WorkDir,
		ImageAttachments:            req.ImageAttachments,
		IsTaskFollowup:              false,
		ChatMode:                    models.ChatModeOrchestrate,
		Surface:                     req.Surface,
		TelegramInitialAckMessageID: req.InitialAckMessageID,
		ChannelReply:                req.ReplyContext,
		InputOrigin:                 req.ReplyContext.Source,
		RuntimeTools:                req.RuntimeTools,
	})
}

func (h *Handler) StartChannelTaskRun(ctx context.Context, req service.ChannelTaskRunRequest) {
	if req.ExecID == "" || req.TaskID == "" || req.ProjectID == "" {
		return
	}
	// Reject revoked channel identities before worktree or goal side effects.
	accessParams := streamingResponseParams{ExecID: req.ExecID, TaskID: req.TaskID, ProjectID: req.ProjectID, ChannelReply: req.ReplyContext, Surface: req.Surface}
	if h.projectAccessSvc != nil && isVerifiedChannelRun(accessParams) {
		authorized, err := h.followupUserContext(ctx, strings.TrimPrefix(channelRunPrincipalID(ctx), "user:"))
		if err == nil {
			err = h.requireFollowupAccess(authorized, accessParams)
		}
		if err != nil {
			h.completeWithFailure(context.WithoutCancel(ctx), req.ExecID, req.TaskID, "channel authorization failed", 0, req.ReplyContext)
			return
		}
		ctx = authorized
	}
	task, err := h.taskRepo.GetByID(ctx, req.TaskID)
	if err != nil || task == nil {
		msg := "task not found"
		if err != nil {
			msg = err.Error()
		}
		h.completeWithFailure(context.Background(), req.ExecID, req.TaskID, msg, 0, req.ReplyContext)
		return
	}
	if h.workerSvc != nil {
		h.workerSvc.ClearCancellationRequested(req.TaskID)
	}
	if err := h.applySwarmChildFollowupStart(ctx, task, req.Message); err != nil {
		h.completeWithFailure(context.Background(), req.ExecID, req.TaskID, err.Error(), 0, req.ReplyContext)
		return
	}
	workDir, worktreeContext, republishOpenPR, workDirErr := h.resolveWorktreeWorkDir(ctx, task)
	if workDirErr != nil {
		h.completeWithFailure(context.Background(), req.ExecID, req.TaskID, workDirErr.Error(), 0, req.ReplyContext)
		h.goStartNextQueuedTurnAfter(streamingResponseParams{ProjectID: req.ProjectID, TaskID: req.TaskID, IsTaskFollowup: true}, req.ExecID)
		return
	}
	h.resumeUserStoppedGoalForManualStart(ctx, req.TaskID, req.ReplyContext.Source, "")
	h.reactivateAchievedGoalForManualFollowup(ctx, req.TaskID, req.ReplyContext.Source, "")
	agentDef := h.resolveTaskAgentDefinitionForTask(ctx, req.TaskID, req.AgentDefinition)
	systemContext := combineContexts(combineContexts(req.SystemContext, h.taskGoalContext(ctx, req.TaskID, agentDef)), worktreeContext)
	h.startDirectTaskFollowup(task, streamingResponseParams{
		ExecID:                          req.ExecID,
		PrincipalID:                     channelRunPrincipalID(ctx),
		TaskID:                          req.TaskID,
		Message:                         req.Message,
		Agent:                           req.Agent,
		AgentDefinition:                 agentDef,
		ChatHistory:                     filterChatHistory(req.ChatHistory, req.ExecID),
		ProjectID:                       req.ProjectID,
		SystemContext:                   systemContext,
		WorkDir:                         workDir,
		IsTaskFollowup:                  true,
		ChatMode:                        models.ChatModeOrchestrate,
		Surface:                         req.Surface,
		ChannelReply:                    req.ReplyContext,
		InputOrigin:                     req.ReplyContext.Source,
		RuntimeTools:                    req.RuntimeTools,
		RepublishOpenPRAfterStartupSync: republishOpenPR,
	})
}

func channelRunPrincipalID(ctx context.Context) string {
	if principal, ok := models.PrincipalFromContext(ctx); ok && principal.UserID != "" {
		return "user:" + principal.UserID
	}
	return ""
}
