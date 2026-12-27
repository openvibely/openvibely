package handler

import (
	"context"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// A completion can drain the queue while a chat message is still being saved.
// Only the normal queue dispatcher may claim it, including on a concurrent drain.
func (h *Handler) promoteChatIfIdleAfterInsert(ctx context.Context, input *models.ThreadInput) {
	active, err := h.execRepo.FindLatestActiveChatExecution(ctx, input.ProjectID)
	if err != nil {
		applog.Infof("[handler] rechecking chat after queue insert input=%s: %v", input.ID, err)
		return
	}
	if active == nil {
		params := streamingResponseParams{ProjectID: input.ProjectID, PrincipalID: principalIDFromContext(ctx)}
		if input.ProjectID == models.AllProjectsID {
			params.queueScopeInputID = input.ID
			params.PrincipalID = "user:" + input.AuthorUserID
		}
		h.goStartNextQueuedTurnAfter(params, "")
	}
}

// PromoteQueuedChatInput starts the next pending queued chat input for a project
// if no chat response is currently running. Channel services call this after
// completing their own chat-origin runs so channel/web/API follow-ups queued
// behind that run are delivered by the shared chat runner.
func (h *Handler) PromoteQueuedChatInput(projectID string) {
	if projectID == "" {
		return
	}
	params := streamingResponseParams{
		ProjectID: projectID,
		ChatMode:  models.ChatModeOrchestrate,
	}
	defer h.trackQueuedPromotion(params)()
	if projectID == models.AllProjectsID && h.projectAccessSvc != nil && h.threadInputRepo != nil {
		inputs, err := h.threadInputRepo.ListPendingForChat(persistence.WithServerMaintenance(context.Background()), projectID)
		if err != nil {
			return
		}
		seen := make(map[models.Principal]bool)
		for _, input := range inputs {
			userID := h.followupUserID(input.AuthorUserID)
			scoped, err := h.projectAccessSvc.ResourceActor(context.Background(), "input", input.ID, projectID, userID)
			if err != nil {
				continue
			}
			actor, ok := models.PrincipalFromContext(scoped)
			if !ok || seen[actor] {
				continue
			}
			seen[actor] = true
			ctx, err := h.followupUserContext(scoped, userID)
			if err != nil {
				continue
			}
			h.startNextQueuedTurnAfter(ctx, params, "")
		}
		return
	}
	h.startNextQueuedTurnAfter(context.Background(), params, "")
}

// PromoteQueuedTaskThreadInput starts the next pending queued task-thread input
// after a worker-managed task execution reaches a terminal state.
func (h *Handler) PromoteQueuedTaskThreadInput(taskID string) {
	if taskID == "" || h.taskRepo == nil {
		return
	}
	defer h.trackQueuedPromotion(streamingResponseParams{TaskID: taskID, IsTaskFollowup: true})()
	h.startNextQueuedTurnAfter(context.Background(), streamingResponseParams{
		TaskID:         taskID,
		IsTaskFollowup: true,
	}, "")
}

func recoverQueuedInputIDs(
	ctx context.Context,
	load func(context.Context, string, int) ([]string, error),
	promote func(string),
) error {
	const batchSize = 100
	afterID := ""
	for {
		ids, err := load(ctx, afterID, batchSize)
		if err != nil {
			return err
		}
		for _, id := range ids {
			promote(id)
		}
		if len(ids) < batchSize {
			return nil
		}
		afterID = ids[len(ids)-1]
	}
}

func (h *Handler) RecoverQueuedInputs(ctx context.Context) {
	if h.localServicesAllowed != nil && !h.localServicesAllowed() {
		return
	}
	if h.chatInputRequestRepo != nil && h.chatInputRequests != nil {
		// Use the normal recovered-question handler for answers committed before
		// a restart but never delivered to the old broker. The fixed TTL gives
		// the original creation time without SQLite timestamp precision loss.
		records, err := h.chatInputRequestRepo.ListInstallationAnswersAwaitingChatRecovery(persistence.WithServerMaintenance(ctx), h.chatInputRequests.startedAt.Add(chatInputRequestTTL))
		if err != nil {
			applog.Infof("[handler] RecoverQueuedInputs answered question recovery: %v", err)
		} else {
			for _, record := range records {
				if request, err := chatInputRequestFromRecord(record); err == nil {
					h.completeRecoveredChatInputExecution(ctx, request)
				}
			}
		}
	}
	h.startInstallationContinuations(ctx, "", "")
	if h.threadInputRepo == nil {
		return
	}
	if err := recoverQueuedInputIDs(
		persistence.WithServerMaintenance(ctx),
		h.threadInputRepo.ListRecoverableQueuedChatProjectIDsAfter,
		func(projectID string) {
			applog.Infof("[handler] RecoverQueuedInputs promoting stranded queued Chat input project=%s", projectID)
			h.PromoteQueuedChatInput(projectID)
		},
	); err != nil {
		applog.Infof("[handler] RecoverQueuedInputs chat list error: %v", err)
	}
	h.RecoverQueuedTaskThreadInputs(ctx)
}

func (h *Handler) RecoverQueuedTaskThreadInputs(ctx context.Context) {
	if h.threadInputRepo == nil {
		return
	}
	if err := recoverQueuedInputIDs(
		persistence.WithServerMaintenance(ctx),
		h.threadInputRepo.ListRecoverableQueuedTaskIDsAfter,
		func(taskID string) {
			applog.Infof("[handler] RecoverQueuedTaskThreadInputs promoting stranded queued input task=%s", taskID)
			h.PromoteQueuedTaskThreadInput(taskID)
		},
	); err != nil {
		applog.Infof("[handler] RecoverQueuedTaskThreadInputs list error: %v", err)
	}
}
