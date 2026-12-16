package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/stretchr/testify/require"
)

func TestRemoteOpenTaskReceivesDirectFollowup(t *testing.T) {
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	viewer, e := setupHubHandler(t)
	viewer.broadcaster = events.NewBroadcaster()
	viewer.remoteHub().OnTask = viewer.broadcaster.Publish
	srv, _, owner := fakeRemoteOV(t, "secret")
	owner.broadcaster = events.NewBroadcaster()
	// Hold the worker so a later running or completion event cannot mask a missed start.
	owner.startStreamingResponseOverride = func(p streamingResponseParams) error {
		if p.updateWorkDone != nil {
			p.updateWorkDone()
		}
		return nil
	}
	project := &models.Project{Name: "Followup project"}
	require.NoError(t, owner.projectSvc.Create(ctx, project))
	agent := createAgent(t, owner.llmConfigRepo)
	task := &models.Task{ProjectID: project.ID, Title: "Completed task", Prompt: "First turn", Category: models.CategoryCompleted, Status: models.StatusCompleted, AgentID: &agent.ID}
	require.NoError(t, owner.taskRepo.Create(ctx, task))
	createExec(t, owner, task.ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecCompleted })
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Owner"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return owner.broadcaster.SubscriberCount() > 0 }, 5*time.Second, 20*time.Millisecond)
	sid := savedServerID(t, viewer)
	taskID, projectID := remoteid.ID(sid, task.ID), remoteid.ID(sid, project.ID)

	viewerServer := httptest.NewServer(e)
	t.Cleanup(viewerServer.Close)
	client := dialLive(t, viewerServer.URL)
	client.send(t, liveCommand{Op: "live", ID: "project", ProjectID: projectID, TaskState: true})
	client.next(t, "project", "subscribed")
	client.send(t, liveCommand{Op: "live", ID: "open", ProjectID: projectID, TaskOnly: true, TaskID: taskID, Timing: true})
	client.next(t, "open", "subscribed")

	sent, err := actThreadSend(owner, ctx, threadSendArgs{TaskRef: TaskRef{TaskID: task.ID}, AgentID: agent.ID, Message: "Second turn"})
	require.NoError(t, err)
	require.NotNil(t, sent.Execution)
	start := client.next(t, "project", string(events.TaskThreadExecutionStarted)).Data.(map[string]any)
	require.Equal(t, taskID, start["task_id"])
	execID := remoteid.ID(sid, sent.Execution.ID)
	require.Equal(t, execID, start["exec_id"])
	client.send(t, liveCommand{ID: "followup", Op: "task_snapshot", Mode: "execution", TaskID: taskID, ProjectID: projectID, ExecID: execID})
	snapshot := client.next(t, "followup", "done").Data.(map[string]any)
	require.Contains(t, snapshot["html"], execID)
	require.Contains(t, snapshot["html"], sent.Message)
	require.Contains(t, snapshot["html"], `id="task-thread-form-primary-action"`)
}
