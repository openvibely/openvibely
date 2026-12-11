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
)

type remoteProjectSource struct {
	Name    string `json:"name"`
	RepoURL string `json:"repo_url"`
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
	ProjectID   string `json:"project_id"`
	WorkspaceID string `json:"workspace_id,omitempty" remote:"raw"`
}

func init() {
	registerAction("project.clone_copy", remoteProjectCopyOwner, func(h *Handler, ctx context.Context, a remoteProjectSource) (remoteProjectCopyResult, error) {
		return h.cloneRemoteProject(ctx, a)
	})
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

func (h *Handler) cloneRemoteProject(ctx context.Context, source remoteProjectSource) (remoteProjectCopyResult, error) {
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
	if err := h.requireActionAdmin(ctx); err != nil {
		return result, err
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
	if err := h.projectSvc.Update(ctx, p); err != nil {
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

// RemoteProjectCopy offers connected servers even when none owns a matching project.
func (h *Handler) RemoteProjectCopy(c echo.Context) error {
	ctx := remote.WithServer(c.Request().Context(), "")
	id := c.Param("id")
	if models.IsSharedProjectID(id) {
		shared := h.sharedProject(ctx, id)
		if shared == nil || len(shared.Members) == 0 {
			return echo.NewHTTPError(http.StatusNotFound, "Project not found")
		}
		id = shared.Members[0].ID
	}
	source, err := actRemoteProjectSource(h, ctx, id)
	if err != nil {
		return err
	}
	type destination struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	servers := []destination{}
	for _, server := range h.remoteServerGroups(ctx) {
		if owner, _ := remoteid.ServerOf(id); owner == server.ID {
			continue
		}
		servers = append(servers, destination{ID: server.ID, Name: server.Name})
	}
	if c.Request().Method == http.MethodGet {
		return c.JSON(http.StatusOK, map[string]any{"source": source, "servers": servers})
	}
	var input struct {
		ServerID string `json:"server_id" form:"server_id"`
	}
	if err := c.Bind(&input); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid server selection")
	}
	found := false
	for _, server := range servers {
		if server.ID == input.ServerID {
			found = true
			break
		}
	}
	if !found {
		return echo.NewHTTPError(http.StatusBadRequest, "Select a connected remote server")
	}
	var result remoteProjectCopyResult
	if err := h.remoteHub().Act(ctx, input.ServerID, "project.clone_copy", source, &result); err != nil {
		return actionHTTPError(err)
	}
	h.remoteSessions.serverChanged(principalUserID(ctx), input.ServerID)
	result.WorkspaceID = models.SharedProjectID(repokey.Normalize(source.RepoURL))
	return c.JSON(http.StatusOK, result)
}
