package handler

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/taskmention"
)

// Called inside project-authorized send/edit actions, before enqueue or execution.
// Resolve every distinct ID on the owning server. Don't disclose foreign titles.
func (h *Handler) canonicalTaskMentions(ctx context.Context, projectID, message string) (string, error) {
	return h.resolveTaskMentions(ctx, projectID, message, "")
}

// Preflight on the execution host. Only that host knows its saved peer IDs.
type mentionCheck struct {
	ProjectID, IncomingID string
	Message               string `remote:"raw"`
}

func init() {
	registerAction("task.check_mentions", func(h *Handler, ctx context.Context, a mentionCheck) (string, authz.Permission, error) {
		if _, remote := remoteid.ServerOf(a.ProjectID); remote {
			return "", "", authz.ErrDenied
		}
		return editProject(h, ctx, a.ProjectID)
	}, func(h *Handler, ctx context.Context, a mentionCheck) (bool, error) {
		_, err := h.resolveTaskMentions(ctx, a.ProjectID, a.Message, a.IncomingID)
		return err == nil, err
	})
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
	if _, remote := remoteid.ServerOf(projectID); remote {
		for _, part := range parts {
			if part.Project != "" {
				var valid bool
				_, err := h.remoteAct(ctx, projectID, "task.check_mentions", mentionCheck{projectID, incomingID, message}, &valid)
				if err != nil || !valid {
					return "", statusErr(http.StatusBadRequest, "Remote task unavailable in this project")
				}
				return message, nil
			}
		}
	}
	// A message can reference up to 100 tasks. Load the reachable copies once per message.
	ctx = withProjectLookups(ctx)
	links := make(map[string]string)
	var b strings.Builder
	for _, p := range parts {
		if p.ID == "" {
			b.WriteString(p.Text)
			continue
		}
		key := p.Project + "/" + p.ID
		if _, ok := links[key]; !ok {
			if len(links) >= 100 {
				return "", statusErr(http.StatusBadRequest, "Too many distinct task references")
			}
			if projectID == "" {
				return "", statusErr(http.StatusBadRequest, "Task unavailable in this project")
			}
			if _, remote := remoteid.ServerOf(p.ID); remote || p.Project != "" {
				// Project IDs travel between machines. Resolve the alias on this host,
				// never on the browser's behalf using an arbitrary machine name.
				id := p.ID
				if !remote {
					for _, copyID := range h.taskPeerProjects(ctx, projectID) {
						server, raw, _ := remoteid.Split(copyID)
						if raw == p.Project {
							if id != p.ID {
								return "", statusErr(http.StatusBadRequest, "Remote task unavailable in this project")
							}
							id = remoteid.ID(server, p.ID)
						}
					}
				}
				task, err := h.peerTask(ctx, projectID, id)
				if err != nil {
					return "", statusErr(http.StatusBadRequest, "Remote task unavailable in this project")
				}
				_, origin, _ := remoteid.Split(task.ProjectID)
				if p.Project != "" && p.Project != origin {
					return "", statusErr(http.StatusBadRequest, "Remote task unavailable in this project")
				}
				links[key] = taskmention.Link(task.Title, origin+"/"+id)
			} else if p.ID == incomingID {
				links[key] = taskmention.Link(p.Text, p.ID)
			} else {
				id := p.ID
				if server, remote := remoteid.ServerOf(projectID); remote {
					id = remoteid.ID(server, id)
				}
				task, err := h.taskRepo.GetByIDForProject(ctx, projectID, id)
				if err != nil || task == nil || task.ProjectID != projectID || task.Category == models.CategoryPageChat || task.Category == models.CategoryChat {
					return "", statusErr(http.StatusBadRequest, "Task unavailable in this project")
				}
				links[key] = taskmention.Link(task.Title, p.ID)
			}
		}
		b.WriteString(links[key])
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
