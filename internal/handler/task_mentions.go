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

func mentionedPeople(parts []taskmention.Part) []models.MentionPerson {
	var people []models.MentionPerson
	for _, p := range parts {
		if p.UserID != "" {
			people = append(people, models.MentionPerson{UserID: p.UserID, Username: p.Text})
		}
	}
	return people
}

func unavailablePerson(name string) error {
	return statusErr(http.StatusBadRequest, "@"+name+" is no longer available in this project. Remove the mention or select another person.")
}

// During a move the incoming task keeps its ID but has not been imported yet.
func (h *Handler) resolveTaskMentions(ctx context.Context, projectID, message, incomingID string) (string, error) {
	if !strings.Contains(message, "](ov://") {
		return message, nil
	}
	parts, bad := taskmention.Parse(message)
	if bad {
		return "", statusErr(http.StatusBadRequest, "Invalid task reference")
	}
	people := mentionedPeople(parts)
	if len(people) > 0 {
		name, err := h.alertSvc.FirstUnavailableMention(ctx, projectID, people)
		if err != nil {
			return "", err
		}
		if name != "" {
			return "", unavailablePerson(name)
		}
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
			b.WriteString(p.Source())
			continue
		}
		key := p.Project + "/" + p.ID
		if _, ok := links[key]; !ok {
			if len(links) >= 100 {
				return "", statusErr(http.StatusBadRequest, "Too many distinct task references")
			}
			title, target, err := h.resolveMentionTarget(ctx, projectID, p, incomingID)
			if err != nil {
				return "", err
			}
			links[key] = taskmention.Link(title, target)
		}
		b.WriteString(links[key])
	}
	return b.String(), nil
}

func (h *Handler) resolveMentionTarget(ctx context.Context, projectID string, p taskmention.Part, incomingID string) (title, target string, err error) {
	if projectID == "" {
		return "", "", statusErr(http.StatusBadRequest, "Task unavailable in this project")
	}
	if origin, pending := strings.CutPrefix(p.Project, taskmention.PendingProject); pending {
		if !remoteid.IsEntityID(origin) || !remoteid.IsEntityID(p.ID) {
			return "", "", statusErr(http.StatusBadRequest, "Remote task unavailable in this project")
		}
		p.Project = origin
	}
	if _, remote := remoteid.ServerOf(p.ID); remote || p.Project != "" {
		// Project IDs travel between machines. Resolve the alias on this host,
		// never on the browser's behalf using an arbitrary machine name.
		id := p.ID
		if !remote {
			for _, peer := range h.taskPeerProjects(ctx, projectID) {
				server, raw, _ := remoteid.Split(peer.ProjectID)
				if raw == p.Project {
					if id != p.ID {
						return "", "", statusErr(http.StatusBadRequest, "Remote task unavailable in this project")
					}
					id = remoteid.ID(server, p.ID)
				}
			}
		}
		task, err := h.peerTask(ctx, projectID, id)
		if err != nil {
			return "", "", statusErr(http.StatusBadRequest, "Remote task unavailable in this project")
		}
		_, origin, _ := remoteid.Split(task.ProjectID)
		if p.Project != "" && p.Project != origin {
			return "", "", statusErr(http.StatusBadRequest, "Remote task unavailable in this project")
		}
		return task.Title, origin + "/" + id, nil
	} else if p.ID == incomingID {
		return p.Text, p.ID, nil
	} else {
		id := p.ID
		if server, remote := remoteid.ServerOf(projectID); remote {
			id = remoteid.ID(server, id)
		}
		task, err := h.taskRepo.GetByIDForProject(ctx, projectID, id)
		if err != nil || task == nil || task.ProjectID != projectID || task.Category == models.CategoryPageChat || task.Category == models.CategoryChat {
			return "", "", statusErr(http.StatusBadRequest, "Task unavailable in this project")
		}
		return task.Title, p.ID, nil
	}
}

// Validate links on the caller, then send portable project/task pairs. The
// destination validates them again using its own connections before writing.
func (h *Handler) peerWriteMentions(ctx context.Context, source, destination, text string) (string, error) {
	text = taskmention.LinksFromPrompt(text)
	if !strings.Contains(text, "](ov://task/") {
		return text, nil
	}
	canonical, err := h.canonicalTaskMentions(ctx, source, text)
	if err != nil {
		return "", err
	}
	parts, _ := taskmention.Parse(canonical)
	var b strings.Builder
	for _, part := range parts {
		if part.ID == "" {
			b.WriteString(part.Source())
			continue
		}
		server, id, remote := remoteid.Split(part.ID)
		if !remote {
			id = source + "/" + id
		} else if remoteid.ID(server, part.Project) != destination {
			id = part.Project + "/" + id
		}
		b.WriteString(taskmention.Link(part.Text, id))
	}
	return b.String(), nil
}

// Aliases belong to the source installation. Resolve each reference once for
// the reader. Only a task being moved changes ownership along with its history.
func (h *Handler) remapThreadMentions(ctx context.Context, source, destination, movingID string) func(string) string {
	ctx = withProjectLookups(ctx)
	resolved := make(map[string]string)
	resolve := func(part taskmention.Part) string {
		part.Project = strings.TrimPrefix(part.Project, taskmention.PendingProject)
		_, id, remote := remoteid.Split(part.ID)
		if !remoteid.IsEntityID(id) {
			return ""
		}
		if part.Project == "" {
			if remote { // A legacy alias alone is not portable.
				return ""
			}
			part.Project = source
		}
		if part.Project == "" {
			return ""
		}
		if id == movingID && part.Project == source {
			return id
		}
		key := part.Project + "/" + id
		if target, ok := resolved[key]; ok {
			return target
		}
		part.ID = id
		if part.Project == destination {
			part.Project = ""
		}
		// Unavailable references stay readable without giving the model a stale ID.
		_, target, err := h.resolveMentionTarget(ctx, destination, part, "")
		if err != nil && remoteid.IsEntityID(part.Project) {
			target = taskmention.PendingProject + key
		}
		resolved[key] = target
		return target
	}
	return func(text string) string {
		if !strings.Contains(text, "](ov://task/") {
			return text
		}
		parts, _ := taskmention.Parse(text)
		var b strings.Builder
		for _, part := range parts {
			if part.ID == "" {
				b.WriteString(part.Source())
			} else if target := resolve(part); target != "" {
				b.WriteString(taskmention.Link(part.Text, target))
			} else {
				b.WriteString("@" + part.Text)
			}
		}
		return b.String()
	}
}

func (h *Handler) remapMovedMentions(ctx context.Context, destination string, snapshot *models.TaskMoveSnapshot) {
	rewrite := h.remapThreadMentions(ctx, snapshot.Task.ProjectID, destination, snapshot.Task.ID)
	snapshot.Task.Prompt = rewrite(snapshot.Task.Prompt)
	for i := range snapshot.Executions {
		turn := &snapshot.Executions[i]
		turn.Execution.PromptSent = rewrite(turn.Execution.PromptSent)
		for j := range turn.Replay {
			turn.Replay[j].UserContent = rewrite(turn.Replay[j].UserContent)
		}
	}
}

// Retry offline transfers once per distinct reference on each model request.
func (h *Handler) mentionRenderer(ctx context.Context, projectID string) func(string) string {
	ctx = withProjectLookups(ctx)
	ids := make(map[string]string)
	resolve := func(p taskmention.Part) string {
		key := p.Project + "/" + p.ID
		if id, ok := ids[key]; ok {
			return id
		}
		_, target, err := h.resolveMentionTarget(ctx, projectID, p, "")
		if err != nil {
			ids[key] = ""
		} else {
			_, ids[key], _ = strings.Cut(target, "/")
		}
		return ids[key]
	}
	return func(text string) string { return taskmention.PromptWithResolver(text, resolve) }
}

func historyForModel(history []models.Execution, render func(string) string) []models.Execution {
	result := history
	copied := false
	for i := range history {
		turn := &history[i]
		prompt := render(turn.PromptSent)
		var replay []models.ExecutionReplayMessage
		for j, message := range turn.ReplayMessages {
			text := render(message.UserContent)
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
