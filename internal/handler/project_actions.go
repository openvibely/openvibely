package handler

import (
	"context"
	"errors"
	"fmt"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/pages"
	"net/http"
	"strings"
)

var actDeleteProject = defineAction("project.delete", func(h *Handler, ctx context.Context, projectID string) (string, authz.Permission, error) {
	return projectID, authz.Own, nil
}, func(h *Handler, ctx context.Context, projectID string) (bool, error) {
	p, err := h.projectSvc.GetByID(ctx, projectID)
	if err != nil {
		applog.Infof("[handler] DeleteProject fetch error: %v", err)
		return false, err
	}
	if p == nil {
		applog.Infof("[handler] DeleteProject not found id=%s", projectID)
		return false, statusErr(http.StatusNotFound, "project not found")
	}

	if p.IsDefault {
		applog.Infof("[handler] DeleteProject refused: cannot delete default project id=%s", projectID)
		return false, statusErr(http.StatusBadRequest, "cannot delete the default project")
	}

	cleanupWarning := false
	if err := h.projectSvc.Delete(ctx, projectID); err != nil {
		var cleanupErr *service.ProjectDeletionCleanupError
		if !errors.As(err, &cleanupErr) {
			applog.Infof("[handler] DeleteProject error: %v", err)
			return false, statusErr(http.StatusInternalServerError, "could not delete this project; its data was kept")
		}
		cleanupWarning = true
		applog.Infof("[handler] DeleteProject filesystem cleanup warning: %v", cleanupErr)
	}

	if h.pagePlugins != nil {
		h.pagePlugins.ReleaseProject(projectID)
	}
	applog.Infof("[handler] DeleteProject success id=%s", projectID)

	return cleanupWarning, nil
})

// Project settings only needs the picker fields. Credentials and account
// configuration stay on the host. IDs round-trip through projectEditArgs.Values.
type projectGitHubOption struct {
	ID, Name                   string
	Enabled, Selected, Private bool
}

type projectInfrastructure struct {
	GitHub           []projectGitHubOption `remote:"raw"`
	CanManage        bool
	GlobalMaxWorkers int
	ComputerEnabled  bool
}

// The connected account can have different privileges on the project's server.
var actProjectInfrastructure = defineAction("project.infrastructure", func(h *Handler, ctx context.Context, a projectPathArgs) (string, authz.Permission, error) {
	return a.ProjectID, authz.Manage, nil
}, func(h *Handler, ctx context.Context, a projectPathArgs) (projectInfrastructure, error) {
	var settings projectInfrastructure
	for _, c := range h.personalGitHub.GitHubChannels(h.projectRuntimePrincipalContext(ctx), a.ProjectID) {
		if c.Enabled || c.Selected {
			settings.GitHub = append(settings.GitHub, projectGitHubOption{ID: c.ID, Name: c.Name, Enabled: c.Enabled, Selected: c.Selected, Private: c.Private})
		}
	}
	if err := h.requireServerAdmin(ctx); err != nil {
		if errors.Is(err, authz.ErrDenied) {
			return settings, nil
		}
		return settings, err
	}
	settings.CanManage = true
	limit, err := h.configuredGlobalWorkerLimit(ctx)
	if err != nil {
		return settings, err
	}
	settings.GlobalMaxWorkers = limit
	settings.ComputerEnabled, err = actComputerEnabled(h, ctx, ComputerArgs{ProjectID: a.ProjectID})
	return settings, err
})

type projectEditArgs struct {
	ProjectID, AgentID string
	Values             map[string]string `remote:"raw"`
	Knowledge          *models.SkillMemoryPermissions
	Computer           *bool
	Sync               *models.RepositorySync
	ConfirmMirror      bool
}

func (a projectEditArgs) value(key string) string {
	if key == "default_agent_config_id" {
		return a.AgentID
	}
	return a.Values[key]
}

type projectUpdateResult struct {
	Code                 int
	Message              string
	CloneError           bool
	ComputerUpdateFailed bool
}

// Pin the parent reported by GitHub. Unrelated edits preserve that URL even
// when GitHub is offline. Publication checks the relationship again.
func (h *Handler) projectAutoPRTarget(ctx context.Context, p *models.Project, choice string, changingRepo bool) (string, error) {
	switch choice {
	case "":
		return p.AutoPRTargetURL, nil
	case "project":
		return "", nil
	case "upstream":
		if p.AutoPRTargetURL != "" {
			return p.AutoPRTargetURL, nil
		}
	default:
		if !strings.HasPrefix(choice, "upstream:") {
			return "", errors.New("Invalid Auto-PR repository.")
		}
	}
	if changingRepo {
		return "", errors.New("Save the repository change before selecting its upstream parent.")
	}
	return h.upstreamPRTarget(ctx, p, choice)
}

func (h *Handler) resolveAutoPRTarget(ctx context.Context, projectID, choice string, saved *string) (*string, error) {
	switch choice {
	case "": // Older editors omit this field.
		return saved, nil
	case "inherit":
		return nil, nil
	case "project":
		target := ""
		return &target, nil
	case "upstream":
		if saved != nil && *saved != "" {
			return saved, nil
		}
	default:
		if !strings.HasPrefix(choice, "upstream:") {
			return nil, statusErr(http.StatusBadRequest, "Invalid Auto-PR repository.")
		}
	}
	project, err := h.projectSvc.GetByID(ctx, projectID)
	if err != nil || project == nil {
		return nil, statusErr(http.StatusBadRequest, "Could not load the project.")
	}
	target, err := h.upstreamPRTarget(ctx, project, choice)
	if err != nil {
		return nil, statusErr(http.StatusBadRequest, err.Error())
	}
	return &target, nil
}

// A replacement names the parent shown in the picker. Only GitHub supplies the URL.
func (h *Handler) upstreamPRTarget(ctx context.Context, p *models.Project, selected string) (string, error) {
	choices, _, err := h.changesRepositories(ctx, p)
	if err != nil {
		return "", errors.New("Could not verify the upstream repository. Check your GitHub connection and access to the fork and its parent.")
	}
	for _, choice := range choices {
		if choice.Upstream {
			if selected != "upstream" && !strings.EqualFold(selected, "upstream:"+choice.Name) {
				return "", errors.New("The upstream parent changed. Reopen the repository picker and select it again.")
			}
			return choice.URL, nil
		}
	}
	return "", errors.New("GitHub did not report an upstream parent for this repository.")
}

var actUpdateProject = defineAction("project.update", func(h *Handler, ctx context.Context, a projectEditArgs) (string, authz.Permission, error) {
	return a.ProjectID, authz.Manage, nil
}, func(h *Handler, ctx context.Context, a projectEditArgs) (projectUpdateResult, error) {
	projectID := a.ProjectID
	_, limitSubmitted := a.Values["max_workers"]
	if a.Computer != nil || limitSubmitted {
		if err := h.requireServerAdmin(ctx); err != nil {
			return projectUpdateResult{}, err
		}
	}
	p, err := h.projectSvc.GetByID(ctx, projectID)
	if err != nil {
		applog.Infof("[handler] UpdateProject fetch error: %v", err)
		return projectUpdateResult{}, err
	}
	if p == nil {
		applog.Infof("[handler] UpdateProject not found id=%s", projectID)
		return projectUpdateResult{}, statusErr(http.StatusNotFound, "project not found")
	}

	localRepoPathEnabled := h.isLocalRepoPathEnabled()
	globalMaxWorkers, err := h.configuredGlobalWorkerLimit(ctx)
	if err != nil {
		return projectUpdateResult{Code: http.StatusInternalServerError, Message: "failed to read global worker limit"}, nil
	}
	currentRepoPath := p.RepoPath
	settings, err := parseProjectFormValues(a.value, projectFormSettingsOptions{
		LocalRepoPathEnabled: localRepoPathEnabled,
		GitHubSvc:            h.githubSvc,
		CurrentProject:       p,
		GlobalMaxWorkers:     globalMaxWorkers,
	})
	if err != nil {
		return projectUpdateResult{Code: http.StatusBadRequest, Message: err.Error()}, nil
	}

	recloneGitHubRepo := settings.RepoSource == "github"
	if recloneGitHubRepo {
		submittedRepo, err := service.ParseGitHubRepoURL(settings.RepoURL)
		if err != nil {
			return projectUpdateResult{Code: http.StatusBadRequest, Message: err.Error(), CloneError: true}, nil
		}
		if p.RepoURL != "" {
			if currentRepo, err := service.ParseGitHubRepoURL(p.RepoURL); err == nil {
				recloneGitHubRepo = !strings.EqualFold(currentRepo.HTMLURL, submittedRepo.HTMLURL)
			}
		}
	}

	changingRepo := recloneGitHubRepo || (settings.RepoSource != "github" && !settings.PreserveLegacyLocalProject && (settings.RepoPath != currentRepoPath || p.RepoURL != ""))
	id, submitted := a.Values["github_connection_id"]
	original := a.Values["github_original_id"]
	// An absent picker or “Keep current configuration” preserves the original
	// selection. A new checkout must still validate it, including None.
	if !submitted || settings.RepoSource == "github" && id == "" {
		id = original
	}
	if changingRepo || id != original {
		actor := h.projectRuntimePrincipalContext(ctx)
		if settings.RepoSource == "local" {
			path := settings.RepoPath
			if settings.PreserveLegacyLocalProject {
				path = currentRepoPath
			}
			ctx, err = h.personalGitHub.SelectLocalGitHubChannel(actor, projectID, path, id, original)
		} else {
			ctx, err = h.personalGitHub.SelectGitHubChannel(actor, projectID, settings.RepoURL, id, original)
		}
		if err != nil {
			return projectUpdateResult{Code: http.StatusBadRequest, Message: err.Error()}, nil
		}
	}
	// Repository policies and publication destinations belong to this checkout.
	if changingRepo {
		p.RepositorySync = models.RepositorySync{}
		p.AutoPRTargetURL = ""
	}
	p.AutoPRTargetURL, err = h.projectAutoPRTarget(ctx, p, a.value("auto_pr_target"), changingRepo)
	if err != nil {
		return projectUpdateResult{Code: http.StatusBadRequest, Message: err.Error()}, nil
	}
	if a.Sync != nil {
		if changingRepo {
			return projectUpdateResult{Code: http.StatusBadRequest, Message: "Save the repository change before configuring sync."}, nil
		}
		if a.Sync.Mode == models.SyncMirror && a.Sync.Trigger == models.SyncBeforeTask && !a.ConfirmMirror {
			return projectUpdateResult{Code: http.StatusBadRequest, Message: "Confirm automatic hard resets before saving."}, nil
		}
		manual := p.RepositorySync
		manual.Trigger = models.SyncManual
		if p.RepositorySync.Trigger != models.SyncBeforeTask || *a.Sync != manual {
			if err := service.ValidateRepositorySync(ctx, p, *a.Sync); err != nil {
				return projectUpdateResult{Code: http.StatusBadRequest, Message: err.Error()}, nil
			}
		}
		p.RepositorySync = *a.Sync
	}
	p.Name = settings.Name
	p.Description = settings.Description
	defaultChanged := optionalString(p.DefaultAgentConfigID) != optionalString(settings.DefaultAgentConfigID)
	p.DefaultAgentConfigID = settings.DefaultAgentConfigID
	if limitSubmitted {
		p.MaxWorkers = settings.MaxWorkers
	}
	if a.Knowledge != nil {
		p.SkillMemoryPermissions = a.Knowledge
	}

	save := h.projectSvc.UpdateSettings
	if limitSubmitted {
		save = h.projectSvc.Update
	}
	if recloneGitHubRepo {
		err = h.githubSvc.RecloneProjectRepoAndSave(ctx, p.ID, currentRepoPath, settings.RepoURL, func(path, normalizedURL string) error {
			p.RepoPath, p.RepoURL = path, normalizedURL
			return save(ctx, p)
		})
	} else if settings.RepoSource == "github" {
		p.RepoPath = currentRepoPath
	} else if settings.PreserveLegacyLocalProject {
		// Preserve existing local-path configuration for legacy projects when local paths
		// are disabled in this environment.
		p.RepoPath = currentRepoPath
		p.RepoURL = ""
	} else {
		p.RepoPath = settings.RepoPath
		p.RepoURL = ""
	}
	applog.Infof("[handler] UpdateProject id=%s name=%q repo_source=%q repo_path=%q repo_url=%q default_agent=%v max_workers=%v local_repo_path_enabled=%v legacy_local_project=%v", projectID, p.Name, settings.RepoSource, p.RepoPath, p.RepoURL, p.DefaultAgentConfigID, p.MaxWorkers, localRepoPathEnabled, settings.PreserveLegacyLocalProject)

	if !recloneGitHubRepo {
		err = save(ctx, p)
	}
	if err != nil {
		applog.Infof("[handler] UpdateProject error: %v", err)
		return projectUpdateResult{Code: http.StatusBadRequest, Message: err.Error(), CloneError: recloneGitHubRepo}, nil
	}
	// Disabling a computer may stop it, so commit the project before touching it.
	var result projectUpdateResult
	if a.Computer != nil {
		const partialSave = "Project settings saved, but Project Computer could not be updated."
		if h.computerSvc == nil {
			result = projectUpdateResult{Code: http.StatusServiceUnavailable, ComputerUpdateFailed: true, Message: partialSave + " The service is unavailable."}
		} else if err := h.computerSvc.SetEnabled(ctx, p.ID, *a.Computer); err != nil {
			result = projectUpdateResult{Code: http.StatusBadRequest, ComputerUpdateFailed: true, Message: partialSave + " " + err.Error()}
		}
	}
	if defaultChanged {
		h.broadcastProviderCatalog()
	}
	applog.Infof("[handler] UpdateProject success id=%s", projectID)
	if h.workerSvc != nil {
		h.workerSvc.ReconcilePendingTasks(ctx)
		h.workerSvc.DispatchNext()
	}

	return result, nil
})

var actRecoverProject = defineAction("project.reclone", func(h *Handler, ctx context.Context, projectID string) (string, authz.Permission, error) {
	return projectID, authz.Manage, nil
}, func(h *Handler, ctx context.Context, projectID string) (projectUpdateResult, error) {
	p, err := h.projectSvc.GetByID(ctx, projectID)
	if err != nil {
		return projectUpdateResult{}, err
	}
	if p == nil {
		return projectUpdateResult{Code: http.StatusNotFound, Message: "Project not found."}, nil
	}
	if p.RepoURL == "" || h.projectSvc.RepoPathHealth(p).Status != models.RepoPathHealthMissing {
		return projectUpdateResult{Code: http.StatusConflict, Message: "Re-clone is only available for a missing GitHub repository folder. Reopen project settings to check its status."}, nil
	}
	if h.githubSvc == nil {
		return projectUpdateResult{Code: http.StatusServiceUnavailable, Message: "GitHub integration is unavailable."}, nil
	}
	if err := h.githubSvc.RecoverProjectRepo(ctx, p.ID, p.RepoPath, p.RepoURL); err != nil {
		applog.Infof("[handler] repository recovery failed for project %s: %v", p.ID, err)
		return projectUpdateResult{Code: http.StatusBadRequest, Message: "Re-clone failed. Check GitHub access and the managed repository storage, then retry."}, nil
	}
	return projectUpdateResult{}, nil
})

type projectWorkerLimitArgs struct {
	ProjectID string
	Limit     int
}
type workerLimitResult struct {
	Max, Total, Queue                  int
	Projects                           []pages.ProjectWorkerStats
	Models                             []pages.ModelWorkerStats
	ProjectsAvailable, ModelsAvailable bool
	ValidationError                    string
}

var actProjectWorkerLimit = defineAction("project.worker_limit", func(h *Handler, ctx context.Context, a projectWorkerLimitArgs) (string, authz.Permission, error) {
	return a.ProjectID, authz.Manage, h.requireServerAdmin(ctx)
}, func(h *Handler, ctx context.Context, a projectWorkerLimitArgs) (workerLimitResult, error) {
	projectID, maxWorkers := a.ProjectID, a.Limit
	if maxWorkers < 0 {
		return workerLimitResult{}, statusErr(http.StatusBadRequest, "invalid worker limit")
	}
	// Get the project
	project, err := h.projectSvc.GetByID(ctx, projectID)
	if err != nil {
		applog.Infof("[handler] UpdateProjectWorkerLimit error getting project: %v", err)
		return workerLimitResult{}, err
	}
	if project == nil {
		applog.Infof("[handler] UpdateProjectWorkerLimit project not found id=%s", projectID)
		return workerLimitResult{}, statusErr(http.StatusNotFound, "project not found")
	}

	if maxWorkers > 0 {
		globalMaxWorkers, err := h.configuredGlobalWorkerLimit(ctx)
		if err != nil {
			return workerLimitResult{}, err
		}
		if err := models.ValidateProjectWorkerLimit(&maxWorkers, globalMaxWorkers); err != nil {
			return workerLimitResult{ValidationError: fmt.Sprintf("Max concurrent workers %s", strings.TrimPrefix(err.Error(), "project max_workers "))}, nil
		}
	}

	// Update max_workers (0 or empty means no project limit)
	if maxWorkers == 0 {
		project.MaxWorkers = nil
	} else {
		project.MaxWorkers = &maxWorkers
	}

	if err := h.projectSvc.UpdateWorkerLimit(ctx, project); err != nil {
		applog.Infof("[handler] UpdateProjectWorkerLimit error updating project: %v", err)
		return workerLimitResult{}, err
	}

	applog.Infof("[handler] UpdateProjectWorkerLimit success project=%s max_workers=%v", projectID, project.MaxWorkers)

	// Trigger dispatch check — if the limit was increased and there are queued
	// tasks for this project, they should start immediately. Reconcile durable
	// active tasks as well so a missed submission does not remain pending.
	h.workerSvc.ReconcilePendingTasks(ctx)
	h.workerSvc.DispatchNext()

	// Return the updated worker settings content for HTMX
	maxGlobalWorkers, _ := h.workerRepo.GetMaxWorkers(ctx)
	queueSize := h.workerSvc.QueueSize()
	totalRunning := h.workerSvc.TotalRunning()

	projectStats, projectStatsAvailable := h.buildProjectWorkerStats(ctx)

	modelStats, modelStatsAvailable := h.buildModelWorkerStatsList(ctx)
	if h.projectAccessSvc != nil {
		visible := projectStats[:0]
		for _, project := range projectStats {
			if h.projectAccessSvc.Require(ctx, project.ID, authz.View) == nil {
				visible = append(visible, project)
			}
		}
		projectStats = visible
	}
	return workerLimitResult{Max: maxGlobalWorkers, Total: totalRunning, Queue: queueSize, Projects: projectStats, Models: modelStats, ProjectsAvailable: projectStatsAvailable, ModelsAvailable: modelStatsAvailable}, nil
})
