package handler

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/repokey"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/taskmention"
)

type remoteProjectSource struct {
	Name    string                 `json:"name"`
	RepoURL string                 `json:"repo_url"`
	People  []models.MentionPerson `json:"people,omitempty"`
}

// A task being moved keeps its own ID. Any other task link needs a project
// that already exists. People can be checked by the destination before cloning.
func (source *remoteProjectSource) copyAction(parts []taskmention.Part, movingID string) string {
	for _, part := range parts {
		if part.ID != "" && part.ID != movingID {
			return "project.lookup_copy"
		}
	}
	source.People = mentionedPeople(parts)
	if len(source.People) > 0 {
		return "project.clone_copy_with_people"
	}
	return "project.clone_copy"
}

var actRemoteProjectSource = defineAction("project.copy_source", func(h *Handler, ctx context.Context, id string) (string, authz.Permission, error) {
	project, permission, err := editProject(h, ctx, id)
	if err == nil {
		err = h.requireActionProject(ctx, project, permission)
	}
	return project, permission, err
}, func(h *Handler, ctx context.Context, id string) (remoteProjectSource, error) {
	p, err := h.projectSvc.GetByID(ctx, id)
	if err != nil {
		return remoteProjectSource{}, err
	}
	if p == nil {
		return remoteProjectSource{}, statusErr(http.StatusNotFound, "Project not found")
	}
	repoURL := repokey.RemoteURL(p.RepoURL, p.RepoPath)
	if repoURL == "" {
		return remoteProjectSource{}, statusErr(http.StatusBadRequest, "Add a Git remote to this project before cloning it to a server.")
	}
	// Preserve the host, port and SSH transport, but never forward credentials.
	if strings.Contains(repoURL, "://") {
		u, err := url.Parse(repoURL)
		if err != nil {
			return remoteProjectSource{}, statusErr(http.StatusBadRequest, "Invalid repository URL")
		}
		if u.Scheme == "ssh" {
			u.User = url.User("git")
		} else {
			u.User = nil
		}
		u.RawQuery, u.Fragment = "", ""
		repoURL = u.String()
	}
	if _, err := service.ParseGitHubRepoURL(repoURL); err != nil {
		return remoteProjectSource{}, statusErr(http.StatusBadRequest, err.Error())
	}
	return remoteProjectSource{Name: p.Name, RepoURL: repoURL}, nil
})

type remoteProjectCopyResult struct {
	ProjectID         string `json:"project_id"`
	UnavailablePerson string `json:"unavailable_person,omitempty"`
}

func init() {
	registerAction("project.lookup_copy", remoteProjectCopyOwner, (*Handler).lookupRemoteProjectCopy)
	registerAction("project.clone_copy", remoteProjectCopyOwner, (*Handler).cloneRemoteProject)
	// Older destinations must not silently ignore recipients and start cloning.
	registerAction("project.clone_copy_with_people", remoteProjectCopyOwner, (*Handler).cloneRemoteProject)
}

// Reusing a project requires edit access; only creating one requires admin.
func remoteProjectCopyOwner(h *Handler, ctx context.Context, a remoteProjectSource) (string, authz.Permission, error) {
	projects, err := h.projectSvc.List(ctx)
	if err != nil {
		return "", authz.Edit, err
	}
	key := repokey.Normalize(a.RepoURL)
	for _, p := range projects {
		if key != "" && repokey.For(p.RepoURL, p.RepoPath) == key {
			return p.ID, authz.Edit, h.requireActionProject(ctx, p.ID, authz.Edit)
		}
	}
	return instanceActionProject, authz.Manage, h.requireActionAdmin(ctx)
}

func (h *Handler) lookupRemoteProjectCopy(ctx context.Context, source remoteProjectSource) (remoteProjectCopyResult, error) {
	return h.resolveRemoteProjectCopy(ctx, source, false)
}

func (h *Handler) cloneRemoteProject(ctx context.Context, source remoteProjectSource) (remoteProjectCopyResult, error) {
	return h.resolveRemoteProjectCopy(ctx, source, true)
}

func (h *Handler) resolveRemoteProjectCopy(ctx context.Context, source remoteProjectSource, allowClone bool) (remoteProjectCopyResult, error) {
	var result remoteProjectCopyResult
	if h.localServicesAllowed != nil && !h.localServicesAllowed() {
		return result, statusErr(http.StatusConflict, "Local services are disabled on the destination server.")
	}
	repo, err := service.ParseGitHubRepoURL(source.RepoURL)
	if err != nil {
		return result, statusErr(http.StatusBadRequest, err.Error())
	}
	if strings.TrimSpace(source.Name) == "" {
		return result, statusErr(http.StatusBadRequest, "Project name is required.")
	}
	// Serialize lookup and creation so retries never create a second copy.
	h.remoteProjectCopyMu.Lock()
	defer h.remoteProjectCopyMu.Unlock()
	projects, err := h.projectSvc.List(ctx)
	if err != nil {
		return result, err
	}
	key := repokey.Normalize(repo.HTMLURL)
	for _, p := range projects {
		if repokey.For(p.RepoURL, p.RepoPath) == key {
			if err := h.requireActionProject(ctx, p.ID, authz.Edit); err != nil {
				return result, err
			}
			return remoteProjectCopyResult{ProjectID: p.ID}, nil
		}
	}
	if !allowClone {
		return result, nil
	}
	if err := h.requireActionAdmin(ctx); err != nil {
		return result, err
	}
	// Before creation there are no project grants. Only active org admins and
	// owners will have access. Existing copies use normal project validation.
	if len(source.People) > 0 {
		store := h.actionOrganizationStore()
		if store == nil {
			return result, authz.ErrDenied
		}
		for _, person := range source.People {
			user, err := store.UserByID(ctx, person.UserID)
			if err != nil {
				return result, err
			}
			if user == nil || user.Disabled || !user.IsOrgAdmin() || user.Username != person.Username {
				// Like an unresolved task link, leave ProjectID empty so moves use
				// the shared transfer warning. New tasks can name the missing person.
				return remoteProjectCopyResult{UnavailablePerson: person.Username}, nil
			}
		}
	}
	if h.githubSvc == nil {
		return result, statusErr(http.StatusBadRequest, "Repository cloning is unavailable on this server.")
	}
	// Publish repository identity only after the checkout is ready, so tasks
	// cannot select this copy while Git is still cloning it.
	p := &models.Project{Name: strings.TrimSpace(source.Name)}
	if err := h.projectSvc.Create(ctx, p); err != nil {
		return result, err
	}
	path, normalized, err := h.githubSvc.CloneProjectRepo(ctx, p.ID, source.RepoURL)
	if err != nil {
		_ = h.projectSvc.Delete(context.WithoutCancel(ctx), p.ID)
		return result, statusErr(http.StatusBadRequest, "Could not clone on this server: "+err.Error())
	}
	p.RepoPath, p.RepoURL = path, normalized
	if err := h.projectSvc.UpdateSettings(ctx, p); err != nil {
		_ = h.projectSvc.Delete(context.WithoutCancel(ctx), p.ID)
		return result, err
	}
	if h.memorySvc != nil {
		_ = h.memorySvc.EnsureProject(ctx, p.ID)
	}
	if h.agentLibraryMaintenanceSvc != nil {
		_ = h.agentLibraryMaintenanceSvc.EnsureProject(ctx, p.ID)
	}
	return remoteProjectCopyResult{ProjectID: p.ID}, nil
}

// Resolve a missing destination inside the ordinary task-create request, before
// the existing project scope/access middleware validates its concrete project.
func (h *Handler) prepareNewTaskDestination(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if c.Request().Method != http.MethodPost || c.Path() != "/tasks" {
			return next(c)
		}
		// Bound file uploads before FormValue can implicitly parse multipart data.
		form, err := parseTaskAttachmentForm(c, "CreateTask destination")
		if err != nil {
			return err
		}
		if form != nil {
			defer form.RemoveAll()
		}
		destination := c.FormValue("destination_project")
		server, ok := remoteid.ServerOf(destination)
		if !ok || !strings.HasSuffix(destination, "-__all_projects__") {
			return next(c)
		}
		prompt := c.FormValue("prompt")
		if c.QueryParam("from") == "new" && c.QueryParam("thread") == "1" {
			prompt = c.FormValue("message")
		}
		if strings.TrimSpace(prompt) == "" {
			return echo.NewHTTPError(400, "Task prompt is required")
		}
		ctx := remote.WithServer(c.Request().Context(), "")
		id := c.QueryParam("project_id")
		if models.IsSharedProjectID(id) {
			shared := h.sharedProject(ctx, id)
			if shared == nil || len(shared.Members) == 0 {
				return echo.NewHTTPError(404, "Project not found")
			}
			id = shared.Members[0].ID
		}
		source, err := actRemoteProjectSource(h, ctx, id)
		if err != nil {
			return actionHTTPError(err)
		}
		found := false
		for _, candidate := range h.remoteServerGroups(ctx) {
			if candidate.ID == server {
				found = true
			}
		}
		if !found {
			return echo.NewHTTPError(400, "Select a connected remote server")
		}
		parts, malformed := taskmention.Parse(prompt)
		if malformed {
			return echo.NewHTTPError(http.StatusBadRequest, "Invalid task reference")
		}
		action := source.copyAction(parts, "")
		var result remoteProjectCopyResult
		if err := h.remoteHub().Act(ctx, server, action, source, &result); err != nil {
			return actionHTTPError(err)
		}
		if result.UnavailablePerson != "" {
			return actionHTTPError(unavailablePerson(result.UnavailablePerson))
		}
		if action != "project.clone_copy" {
			if _, err := h.canonicalTaskMentions(ctx, result.ProjectID, prompt); err != nil {
				return actionHTTPError(err)
			}
		}
		if session := c.FormValue("attachment_session_id"); session != "" {
			transferred, err := h.transferPendingAttachments(ctx, session, result.ProjectID, false)
			if err != nil {
				return actionHTTPError(err)
			}
			c.Request().PostForm.Set("attachment_session_id", transferred)
			c.Request().Form.Set("attachment_session_id", transferred)
		}
		h.remoteSessions.serverChanged(remote.SessionOwner(ctx), server)
		c.Request().PostForm.Set("destination_project", result.ProjectID)
		c.Request().Form.Set("destination_project", result.ProjectID)
		query := c.QueryParams()
		query.Set("project_id", result.ProjectID)
		c.Request().URL.RawQuery = query.Encode()
		return next(c)
	}
}
