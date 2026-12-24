package handler

import (
	"context"
	"net/url"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/pages"
)

// Project Chat uses the authenticated viewer's history, never an arbitrary
// task ID. Resolve the project before reading questions, inputs or executions.
func (h *Handler) readChatSnapshot(ctx context.Context, cmd liveCommand) (taskSnapshot, error) {
	var result taskSnapshot
	pid := cmd.ProjectID
	if pid == "" || (models.IsAggregateProject(pid) && pid != models.AllProjectsID) || cmd.TaskID != "" || cmd.InstanceID != "" {
		return result, authz.ErrDenied
	}
	server, _ := remoteid.ServerOf(pid)
	ctx = remote.WithServer(ctx, server)
	if err := h.requireChatInputProject(ctx, pid, authz.View); err != nil {
		return result, err
	}
	var component templ.Component
	var pending []models.ThreadInput
	if cmd.Mode == "queue" || cmd.Mode == "thread" {
		if h.threadInputRepo != nil {
			inputs, err := h.threadInputRepo.ListPendingForChat(ctx, pid)
			if err != nil {
				return result, err
			}
			pending = inputs
		}
	}
	switch cmd.Mode {
	case "queue":
		component = components.ChatComposerQueuedInputRows(pending, components.ChatQueuedSteerEndpoint)
	case "questions":
		questions, err := h.chatInputRequestEvents(ctx, pid)
		if err != nil {
			return result, err
		}
		component = pages.ChatInputRequestCards(questions)
	case "composer":
		active, err := h.execRepo.FindLatestActiveChatExecution(ctx, pid)
		if err != nil {
			return result, err
		}
		if active != nil {
			result.TurnID = active.ID
		}
		component = components.ChatComposerActionButtonOOB("chat-form-primary-action", "/chat/stop?project_id="+url.QueryEscape(pid), active != nil, result.TurnID)
	case "revision", "execution", "thread":
		limit := cmd.Limit
		if limit < 1 || limit > chatUIWindowLimitMax {
			limit = chatUIWindowLimitDefault
		}
		runs, earlier, err := h.loadChatExecutionWindow(ctx, pid, "", limit)
		if err != nil {
			return result, err
		}
		result.State = &taskTranscriptState{Revision: components.ChatTranscriptRevision(runs, nil, pid), Earlier: earlier}
		result.State.setExecutionRevisions(runs, cmd.ExecID)
		switch cmd.Mode {
		case "revision":
			return result, nil
		case "execution":
			// The live notification already supplied the plain text message.
			return h.renderLiveSnapshot(ctx, pages.ChatSocketAction(runs, pid), result)
		}
		questions, err := h.chatInputRequestEvents(ctx, pid)
		if err != nil {
			return result, err
		}
		attachments := h.loadChatAttachmentsForExecutions(ctx, runs, "Chat")
		component = pages.ChatSocketTranscript(runs, attachments, pid, pending, questions, earlier, limit)
	default:
		return result, authz.ErrDenied
	}
	return h.renderLiveSnapshot(ctx, component, result)
}
