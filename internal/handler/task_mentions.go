package handler

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/taskmention"
)

// Called inside project-authorized send/edit actions, before enqueue or execution.
// Resolve every distinct ID on the owning server. Don't disclose foreign titles.
func (h *Handler) canonicalTaskMentions(ctx context.Context, projectID, message string) (string, error) {
	return h.resolveTaskMentions(ctx, projectID, message, "")
}

// During a move the incoming task keeps its ID but has not been imported yet.
func (h *Handler) resolveTaskMentions(ctx context.Context, projectID, message, incomingID string) (string, error) {
	if !strings.Contains(message, "](ov://task/") {
		return message, nil
	}
	parts, bad := taskmention.Parse(message)
	if bad {
		return "", statusErr(http.StatusBadRequest, "Invalid task reference")
	}
	links := make(map[string]string)
	var b strings.Builder
	for _, p := range parts {
		if p.ID == "" {
			b.WriteString(p.Text)
			continue
		}
		if _, ok := links[p.ID]; !ok {
			if len(links) >= 100 {
				return "", statusErr(http.StatusBadRequest, "Too many distinct task references")
			}
			if _, remote := remoteid.ServerOf(p.ID); projectID == "" || remote {
				return "", statusErr(http.StatusBadRequest, "Task unavailable in this project")
			}
			if p.ID == incomingID {
				links[p.ID] = taskmention.Link(p.Text, p.ID)
			} else {
				id := p.ID
				if server, remote := remoteid.ServerOf(projectID); remote {
					id = remoteid.ID(server, id)
				}
				task, err := h.taskRepo.GetByIDForProject(ctx, projectID, id)
				if err != nil || task == nil || task.ProjectID != projectID || task.Category == models.CategoryPageChat || task.Category == models.CategoryChat {
					return "", statusErr(http.StatusBadRequest, "Task unavailable in this project")
				}
				links[p.ID] = taskmention.Link(task.Title, p.ID)
			}
		}
		b.WriteString(links[p.ID])
	}
	return b.String(), nil
}

func historyForModel(history []models.Execution) []models.Execution {
	result := history
	copied := false
	for i := range history {
		turn := &history[i]
		prompt := taskmention.Prompt(turn.PromptSent)
		var replay []models.ExecutionReplayMessage
		for j, message := range turn.ReplayMessages {
			text := taskmention.Prompt(message.UserContent)
			if text == message.UserContent {
				continue
			}
			if replay == nil {
				replay = slices.Clone(turn.ReplayMessages)
			}
			replay[j].UserContent = text
		}
		if prompt == turn.PromptSent && replay == nil {
			continue
		}
		// Only change the model-facing copy, including the nested replay slice.
		if !copied {
			result = slices.Clone(history)
			copied = true
		}
		result[i].PromptSent = prompt
		if replay != nil {
			result[i].ReplayMessages = replay
		}
	}
	return result
}
