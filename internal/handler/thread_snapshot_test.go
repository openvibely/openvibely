package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestRunningExecutionsDiscovery(t *testing.T) {
	h, e, configs := setupTestHandler(t)
	agent := createAgent(t, configs)
	p1 := createProject(t, h, "One")
	p2 := createProject(t, h, "Two")
	one := createTask(t, h, p1.ID, "Thread")
	two := createTask(t, h, p2.ID, "Chat", func(task *models.Task) { task.Category = models.CategoryChat })
	running := createExec(t, h, one.ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecRunning; ex.PromptSent = "private prompt" })
	queued := createExec(t, h, two.ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecQueued })
	completed := createExec(t, h, one.ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecCompleted })
	require.NoError(t, h.execRepo.Complete(targetOwnerContext(t), completed.ID, models.ExecCompleted, "private output", "", 0, 0))
	server := httptest.NewServer(e)
	defer server.Close()
	items := nextDiscovery(t, subscribeDiscovery(t, server.URL)).Items
	require.ElementsMatch(t, []models.LiveExecution{
		{ID: running.ID, TaskID: one.ID, ProjectID: p1.ID, Category: one.Category, StartedAt: running.StartedAt.UTC(), HistoryOrder: running.HistoryOrder},
		{ID: queued.ID, TaskID: two.ID, ProjectID: p2.ID, Category: models.CategoryChat, StartedAt: queued.StartedAt.UTC(), HistoryOrder: queued.HistoryOrder},
	}, items)
	require.Positive(t, running.HistoryOrder)
	require.Greater(t, queued.HistoryOrder, running.HistoryOrder)
	require.NoError(t, h.execRepo.Complete(targetOwnerContext(t), running.ID, models.ExecCompleted, "final", "", 0, 0))
	items, err := h.execRepo.ListLiveExecutions(targetOwnerContext(t))
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, queued.ID, items[0].ID)
}

func TestRunningExecutionsHidesInaccessibleProjects(t *testing.T) {
	h, e, configs, stores := setupTestHandlerWithStores(t)
	h.SetProjectAccessService(service.NewProjectAccessService(stores.ProjectAccess))
	agent := createAgent(t, configs)
	open := createProject(t, h, "Open")
	private := createProject(t, h, "Private")
	ctx := t.Context()
	policy, err := stores.ProjectAccess.Get(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), private.ID)
	require.NoError(t, err)
	policy.Visibility = "private"
	require.NoError(t, stores.ProjectAccess.Update(ctx, models.BootstrapUserID, *policy))
	visible := createExec(t, h, createTask(t, h, open.ID, "Open").ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecRunning })
	hidden := createExec(t, h, createTask(t, h, private.ID, "Hidden").ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecRunning })
	org := service.NewOrganizationService(stores.Organizations, "secret")
	token, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	bob, err := org.Accept(ctx, token, "running-bob", "bob-password-long", "")
	require.NoError(t, err)
	require.NoError(t, stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, open.ID, bob.UserID, "viewer"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.ServeHTTP(w, r.WithContext(models.WithPrincipal(r.Context(), bob.Principal)))
	}))
	defer server.Close()
	client := subscribeDiscovery(t, server.URL)
	items := nextDiscovery(t, client).Items
	require.Len(t, items, 1)
	require.Equal(t, visible.ID, items[0].ID)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	require.NoError(t, h.projectAccessSvc.SetMember(owner, private.ID, bob.UserID, "viewer"))
	granted := nextDiscovery(t, client)
	require.Len(t, granted.Items, 1)
	require.Equal(t, hidden.ID, granted.Items[0].ID)
	require.NoError(t, h.projectAccessSvc.SetMember(owner, private.ID, bob.UserID, ""))
	require.Equal(t, []string{hidden.ID}, nextDiscovery(t, client).Removed)
}
