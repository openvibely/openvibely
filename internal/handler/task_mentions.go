package handler

import (
	"context"
	"net/http"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/taskmention"
)

// Called inside project-authorized send/edit actions, before enqueue or execution.
// Resolve every distinct ID on the owning server. Don't disclose foreign titles.
func (h *Handler) canonicalTaskMentions(ctx context.Context, projectID, message string) (string, error) {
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
			task, err := h.taskRepo.GetByIDForProject(ctx, projectID, p.ID)
			if err != nil || task == nil || task.ProjectID != projectID || task.Category == models.CategoryPageChat || task.Category == models.CategoryChat {
				return "", statusErr(http.StatusBadRequest, "Task unavailable in this project")
			}
			links[p.ID] = taskmention.Link(task.Title, task.ID)
		}
		b.WriteString(links[p.ID])
	}
	return b.String(), nil
}

func historyForModel(history []models.Execution) []models.Execution {
	var copyHistory []models.Execution
	for i := range history {
		if !strings.Contains(history[i].PromptSent, "](ov://task/") {
			continue
		}
		if copyHistory == nil {
			copyHistory = append([]models.Execution(nil), history...)
		}
		copyHistory[i].PromptSent = taskmention.Prompt(history[i].PromptSent)
	}
	if copyHistory != nil {
		return copyHistory
	}
	return history
}
