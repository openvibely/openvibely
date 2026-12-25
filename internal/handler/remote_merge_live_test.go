package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestRemoteLiveMerge(t *testing.T) {
	for _, mode := range []string{"1", "0"} {
		t.Run("subscription-"+mode, func(t *testing.T) { testRemoteLiveMerge(t, mode) })
	}
}

func testRemoteLiveMerge(t *testing.T, mode string) {
	ctx := context.Background()
	caller, e := setupHubHandler(t)
	caller.broadcaster = events.NewBroadcaster()
	caller.remoteHub().OnTask = caller.broadcaster.Publish
	srv, _, owner := fakeRemoteOV(t, "secret")
	owner.broadcaster = events.NewBroadcaster()
	owner.SetWorktreeService(service.NewWorktreeService(owner.taskRepo, owner.projectRepo, owner.settingsRepo))
	repo := createHandlerTestGitRepo(t)
	target := "café/日本語-🚀"
	runGit(t, repo, "checkout", "-b", target)
	project := &models.Project{Name: "On owner", RepoPath: repo}
	require.NoError(t, owner.projectSvc.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Remote live merge", Prompt: "test", Category: models.CategoryCompleted, Status: models.StatusCompleted, MergeTargetBranch: target, MergeStatus: models.MergeStatusPending}
	require.NoError(t, owner.taskRepo.Create(ctx, task))
	dir, branch, err := owner.worktreeSvc.SetupWorktree(ctx, task, repo)
	require.NoError(t, err)
	require.NoError(t, owner.taskRepo.UpdateWorktreeInfo(ctx, task.ID, dir, branch))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "live.txt"), []byte("live"), 0644))
	require.NoError(t, service.CommitWorktreeChanges(dir, "live"))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Oldmac"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return owner.broadcaster.SubscriberCount() > 0 }, 5*time.Second, 20*time.Millisecond)
	sid := savedServerID(t, caller)
	taskID, projectID := remoteid.ID(sid, task.ID), remoteid.ID(sid, project.ID)
	checkSummary := func(want, confirmation string) int64 {
		t.Helper()
		res := httptest.NewRecorder()
		e.ServeHTTP(res, serversRequest(http.MethodGet, "/tasks/"+taskID+"/changes/summary?project_id="+projectID, nil))
		require.Equal(t, http.StatusOK, res.Code)
		var summary map[string]any
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &summary))
		require.Equal(t, want, summary["worktree_summary"])
		require.Equal(t, true, summary["has_worktree"])
		require.Equal(t, branch, summary["worktree_branch"])
		require.Equal(t, dir, summary["worktree_path"])
		require.Equal(t, confirmation, summary["merge_confirmation"])
		require.Positive(t, summary["merge_revision"])
		return int64(summary["merge_revision"].(float64))
	}
	_, nextState := watchTaskState(t, caller, projectID)
	initial := nextState()
	require.Equal(t, projectID, initial.Tasks[taskID].Project)
	require.Positive(t, initial.Tasks[taskID].Revision)
	before := checkSummary("1 file(s) changed (+1)", "")
	peer, err := caller.broadcaster.SubscribeProject(projectID)
	require.NoError(t, err)
	defer caller.broadcaster.Unsubscribe(peer)
	local, err := owner.broadcaster.SubscribeProject(project.ID)
	require.NoError(t, err)
	defer owner.broadcaster.Unsubscribe(local)
	post := func() *httptest.ResponseRecorder {
		req := serversRequest(http.MethodPost, "/tasks/"+taskID+"/worktree/merge?project_id="+projectID, url.Values{"merge_type": {"ff"}, "merge_source": {"changes_tab"}, "changes_target": {target}})
		req.Header.Set("HX-Request", "true")
		req.Header.Set("X-OpenVibely-Live-Merge", mode)
		res := httptest.NewRecorder()
		e.ServeHTTP(res, req)
		return res
	}
	res := post()
	require.Equal(t, 204, res.Code, res.Body.String())
	require.Empty(t, res.Body.String())
	require.Equal(t, runGit(t, repo, "rev-parse", branch), runGit(t, repo, "rev-parse", target))
	read := func(sub events.Subscriber) events.TaskEvent {
		t.Helper()
		select {
		case ev := <-sub:
			require.Equal(t, events.TaskMerged, ev.Type)
			require.NotNil(t, ev.Merge)
			return ev
		case <-time.After(3 * time.Second):
			t.Fatal("missing merge event")
			return events.TaskEvent{}
		}
	}
	own, forwarded := read(local), read(peer)
	merged := nextState()
	require.Equal(t, models.MergeStatusMerged, merged.Tasks[taskID].Merge)
	require.Greater(t, merged.Tasks[taskID].Revision, initial.Tasks[taskID].Revision)
	require.Len(t, merged.Merges, 1)
	require.Equal(t, forwarded.Merge, merged.Merges[0].Merge)
	require.NotEmpty(t, forwarded.Merge.ConfirmationKey)
	require.Equal(t, forwarded.Merge.ConfirmationKey, res.Header().Get("X-OpenVibely-Merge-Token"))
	require.Equal(t, strconv.FormatInt(forwarded.Merge.MergeRevision, 10), res.Header().Get("X-OpenVibely-Merge-Revision"))
	require.Greater(t, forwarded.Merge.MergeRevision, before)
	require.Greater(t, checkSummary("", forwarded.Merge.ConfirmationKey), forwarded.Merge.MergeRevision)
	if mode == "0" {
		header := res.Header().Get("HX-Trigger")
		require.Regexp(t, `^[[:print:]]+$`, header)
		var triggers map[string]events.TaskEvent
		require.NoError(t, json.Unmarshal([]byte(header), &triggers))
		require.Len(t, triggers, 1)
		confirmation := triggers["openvibelyMerge"]
		require.Equal(t, forwarded.TaskID, confirmation.TaskID)
		require.Equal(t, projectID, confirmation.ProjectID)
		require.Equal(t, forwarded.Merge, confirmation.Merge)
	} else {
		require.Empty(t, res.Header().Get("HX-Trigger"))
	}
	require.Equal(t, task.ID, own.TaskID)
	require.Equal(t, taskID, forwarded.TaskID)
	require.Equal(t, target, own.Merge.TargetBranch)
	require.Equal(t, new(true), own.Merge.HasWorktree)
	require.Equal(t, branch, own.Merge.WorktreeBranch)
	require.Equal(t, dir, own.Merge.WorktreePath)
	require.Equal(t, own.Merge, forwarded.Merge)
	require.Equal(t, models.BootstrapUserID, forwarded.RemoteUserID)
	require.NotEqual(t, 204, post().Code)
	require.Empty(t, local)
	require.Empty(t, peer)

	// A remote-only invalidation must reach both views, without masquerading
	// as a second merge or leaking an unprefixed task into All Projects.
	_, nextAll := watchTaskState(t, caller, models.AllProjectsID)
	all := nextAll()
	require.Contains(t, all.Tasks, taskID)
	require.NotContains(t, all.Tasks, task.ID)
	ownerCtx := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	updated, err := owner.taskRepo.GetByID(ownerCtx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, updated)
	updated.Title = "Renamed on owner"
	require.NoError(t, owner.taskRepo.Update(ownerCtx, updated))
	owner.broadcaster.Publish(events.TaskEvent{Type: events.TaskProjectionChanged, ProjectID: project.ID, TaskID: task.ID})
	for _, patch := range []taskPatch{nextState(), nextAll()} {
		require.Equal(t, updated.Title, patch.Tasks[taskID].Title)
		require.Empty(t, patch.Merges)
	}
}
