package handler

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
)

type repositorySyncArgs struct {
	ProjectID     string
	Settings      *models.RepositorySync
	ConfirmMirror bool
	Fingerprint   string `remote:"raw"`
}

func repositorySyncFingerprint(p *models.Project) string {
	// A managed checkout can keep its path when the project URL changes.
	return fmt.Sprintf("%x", sha256.Sum256([]byte(p.RepoPath+"\x00"+p.RepoURL)))
}

// Discovery and execution run on the computer that owns the project checkout.
var actRepositorySync = defineAction("project.repository-sync", func(h *Handler, ctx context.Context, a repositorySyncArgs) (string, authz.Permission, error) {
	return a.ProjectID, authz.Manage, nil
}, func(h *Handler, ctx context.Context, a repositorySyncArgs) (service.RepositorySyncOptions, error) {
	var out service.RepositorySyncOptions
	p, err := h.projectSvc.GetByID(ctx, a.ProjectID)
	if err != nil {
		return out, err
	}
	if p == nil {
		return out, statusErr(http.StatusNotFound, "Project not found.")
	}
	if h.worktreeSvc == nil {
		return out, statusErr(http.StatusServiceUnavailable, "Repository sync is unavailable.")
	}
	if a.Settings == nil {
		out, err = h.worktreeSvc.RepositorySyncOptions(ctx, p)
		out.Fingerprint = repositorySyncFingerprint(p)
	} else {
		if a.Fingerprint != repositorySyncFingerprint(p) {
			return out, statusErr(http.StatusConflict, "Repository changed. Reopen Project Settings.")
		}
		if a.Settings.Mode == models.SyncMirror && !a.ConfirmMirror {
			return out, statusErr(http.StatusBadRequest, "Confirm the hard reset before syncing.")
		}
		out.LastSync, err = h.worktreeSvc.SyncRepository(ctx, p, *a.Settings)
	}
	if err != nil {
		return out, statusErr(http.StatusConflict, err.Error())
	}
	return out, nil
})

func syncFromForm(c echo.Context) models.RepositorySync {
	return models.RepositorySync{Mode: c.FormValue("sync_mode"), Remote: c.FormValue("sync_remote"), Branch: c.FormValue("sync_branch"), Trigger: c.FormValue("sync_trigger")}
}
func (h *Handler) RepositorySync(c echo.Context) error {
	args := repositorySyncArgs{ProjectID: c.Param("id")}
	if c.Request().Method == http.MethodPost {
		s := syncFromForm(c)
		args.Settings = &s
		args.Fingerprint = c.FormValue("sync_fingerprint")
		args.ConfirmMirror = c.FormValue("confirm_mirror") == "1"
	}
	options, err := actRepositorySync(h, c.Request().Context(), args)
	if err != nil {
		return err
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, options)
}
