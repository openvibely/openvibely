package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestRemoteProjectCopyCreatesMissingDestinationAndReusesIt(t *testing.T) {
	oldUploads := uploadsDir
	uploadsDir = t.TempDir()
	t.Cleanup(func() { uploadsDir = oldUploads })
	h, e := setupHubHandler(t)
	srv, _, owner := fakeRemoteOV(t, "secret")
	p := createProject(t, h, "Cloud project")
	setRepoURL(t, h, p.ID, "https://github.com/acme/cloud-project.git")
	calls := 0
	cloneRoot := t.TempDir()
	owner.SetGitHubService(&fakeGitHubService{cloneFn: func(ctx context.Context, id, repoURL string) (string, string, error) {
		calls++
		require.Equal(t, "https://github.com/acme/cloud-project.git", repoURL)
		return filepath.Join(cloneRoot, id), "https://github.com/acme/cloud-project", nil
	}})
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Cloud"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sid := savedServerID(t, h)
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	require.Eventually(t, func() bool { return len(h.remoteServerGroups(ctx)) == 1 }, 5*time.Second, 10*time.Millisecond)
	require.Len(t, h.taskServerChoices(ctx, p.ID), 1)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodGet, "/tasks/new?project_id="+p.ID, nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "data-copy-open")
	endpoint := "/tasks?project_id=" + p.ID + "&from=new&thread=1"
	session := generateSessionID()
	require.NoError(t, bindPendingProject(session, p.ID))
	pending := filepath.Join(uploadsDir, "chat", "pending", session)
	require.NoError(t, os.MkdirAll(pending, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(pending, "notes.txt"), []byte("Keep this attachment"), 0600))
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodGet, "/ui/project-catalog", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), sid)
	require.Contains(t, rec.Body.String(), "data-project-catalog-servers")
	var created string
	for i := 0; i < 2; i++ {
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, serversRequest(http.MethodPost, endpoint, url.Values{"destination_project": {remoteid.ID(sid, "__all_projects__")}, "title": {fmt.Sprintf("Remote new task %d", i)}, "category": {"backlog"}, "message": {"Work remotely"}, "attachment_session_id": {session}}))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		projects, err := owner.projectSvc.List(ctx)
		require.NoError(t, err)
		for _, project := range projects {
			if project.RepoURL == "https://github.com/acme/cloud-project" {
				created = remoteid.ID(sid, project.ID)
			}
		}
		require.NotEmpty(t, created)
	}
	require.Equal(t, 1, calls)
	remoteProject, err := owner.projectSvc.GetByID(ctx, remoteid.Strip(sid, created))
	require.NoError(t, err)
	require.Equal(t, p.Name, remoteProject.Name)
	require.Equal(t, filepath.Join(cloneRoot, remoteProject.ID), remoteProject.RepoPath)
	require.Eventually(t, func() bool { return len(h.taskServerChoices(ctx, p.ID)) == 2 }, 5*time.Second, 10*time.Millisecond)
	tasks, err := owner.taskRepo.ListByProject(ctx, remoteProject.ID, "")
	require.NoError(t, err)
	require.Len(t, tasks, 2)
	for _, task := range tasks {
		attachments, err := owner.attachmentRepo.ListByTask(ctx, task.ID)
		require.NoError(t, err)
		require.Len(t, attachments, 1)
		data, err := os.ReadFile(attachments[0].FilePath)
		require.NoError(t, err)
		require.Equal(t, "Keep this attachment", string(data))
	}
	// Source pending files remain available if the initial Send response is lost.
	_, err = os.Stat(filepath.Join(pending, "notes.txt"))
	require.NoError(t, err)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, endpoint, url.Values{"destination_project": {remoteid.ID("0123456789abcdef", "__all_projects__")}, "title": {"Invalid"}}))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

}

func TestRemoteProjectCopyFailureDoesNotLeaveProject(t *testing.T) {
	h, _ := setupHubHandler(t)
	h.SetGitHubService(&fakeGitHubService{cloneFn: func(context.Context, string, string) (string, string, error) {
		return "", "", errors.New("authentication required")
	}})
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	before, err := h.projectSvc.List(ctx)
	require.NoError(t, err)
	_, err = h.cloneRemoteProject(ctx, remoteProjectSource{Name: "Fail", RepoURL: "https://github.com/acme/fail.git"})
	require.ErrorContains(t, err, "authentication required")
	after, err := h.projectSvc.List(ctx)
	require.NoError(t, err)
	require.Len(t, after, len(before))
}

func TestRemoteProjectSourceRequiresRepository(t *testing.T) {
	h, _ := setupHubHandler(t)
	p := createProject(t, h, "No Git remote")
	_, err := actRemoteProjectSource(h, context.Background(), p.ID)
	require.ErrorContains(t, err, "Add a Git remote")
	setRepoURL(t, h, p.ID, "https://token:secret@github.com/acme/project.git")
	source, err := actRemoteProjectSource(h, context.Background(), p.ID)
	require.NoError(t, err)
	require.Equal(t, "https://github.com/acme/project.git", source.RepoURL)
}

func TestRemoteProjectCopyRequiresDestinationAdmin(t *testing.T) {
	_, _, owner := fakeRemoteOV(t, "secret")
	org := service.NewOrganizationService(owner.remoteExecutor.Stores.Organizations, "secret")
	token, err := org.Invite(t.Context(), models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(t.Context(), token, "copy-member", "long-password-value", "")
	require.NoError(t, err)
	calls := 0
	owner.SetGitHubService(&fakeGitHubService{cloneFn: func(context.Context, string, string) (string, string, error) {
		calls++
		return "", "", nil
	}})
	ctx := models.WithPrincipal(t.Context(), user.Principal)
	_, result := runAction[remoteProjectCopyResult](t, owner, ctx, "project.clone_copy", remoteProjectSource{Name: "Denied", RepoURL: "https://github.com/acme/denied.git"})
	require.NotEmpty(t, result.Code)
	require.Zero(t, calls)
}

func TestRemoteProjectCopyReusesProjectForEditor(t *testing.T) {
	_, _, owner := fakeRemoteOV(t, "secret")
	project := createProject(t, owner, "Reusable project")
	setRepoURL(t, owner, project.ID, "https://github.com/acme/reusable.git")
	org := service.NewOrganizationService(owner.remoteExecutor.Stores.Organizations, "secret")
	token, err := org.Invite(t.Context(), models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(t.Context(), token, "handoff-editor", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, owner.remoteExecutor.Stores.ProjectAccess.SetMember(t.Context(), models.BootstrapUserID, project.ID, user.Principal.UserID, "editor"))
	ctx := models.WithPrincipal(t.Context(), user.Principal)
	result, response := runAction[remoteProjectCopyResult](t, owner, ctx, "project.clone_copy", remoteProjectSource{Name: project.Name, RepoURL: "https://github.com/acme/reusable.git"})
	require.Empty(t, response.Code)
	require.Empty(t, response.Error)
	require.Equal(t, project.ID, result.ProjectID)
}
