package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type runRoleCounter struct {
	persistence.ProjectAccessStore
	calls atomic.Int64
}

func (s *runRoleCounter) Role(ctx context.Context, user, project string) (string, error) {
	s.calls.Add(1)
	return s.ProjectAccessStore.Role(ctx, user, project)
}

func TestWorkerAlreadyRunningFinishesAfterRevocationWithoutPolling(t *testing.T) {
	env := teststores.New(t)
	ctx := t.Context()
	org := NewOrganizationService(env.Organizations, "test")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "running-member", "long-test-password", "")
	require.NoError(t, err)
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
	actor := models.WithPrincipal(ctx, user.Principal)
	model := &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test-model", AuthMethod: models.AuthMethodAPIKey, IsDefault: true}
	require.NoError(t, env.LLMConfigs.Create(testOrgContext(t), model))
	task := &models.Task{ProjectID: "default", Title: "Already running", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "Finish work", AgentID: &model.ID, Priority: 2}
	require.NoError(t, env.Tasks.Create(actor, task))
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	caller := testutil.NewMockLLMCaller()
	caller.Response = "Finished"
	caller.OnCall = func(run context.Context, _ testutil.MockLLMCall) {
		started <- run
		select {
		case <-release:
		case <-run.Done():
		}
	}
	llmSvc := NewLLMService(env.LLMConfigs, env.Executions, env.Tasks, env.Projects, nil, env.Attachments)
	llmSvc.SetLLMCaller(caller)
	var promoted atomic.Bool
	llmSvc.SetQueuedTaskThreadPromoter(func(string) { promoted.Store(true) })
	worker := NewWorkerService(llmSvc, 1, env.Projects)
	worker.SetLLMConfigRepo(env.LLMConfigs)
	worker.SetTaskRepo(env.Tasks)
	worker.SetExecutionRepo(env.Executions)
	counter := &runRoleCounter{ProjectAccessStore: env.ProjectAccess}
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, counter, false)
	worker.Start(ctx)
	defer func() {
		worker.Stop()
		require.False(t, promoted.Load(), "revocation must not promote follow-ups")
	}()
	defer unblock()
	require.NoError(t, worker.SubmitAs(actor, *task))
	var running context.Context
	select {
	case running = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start")
	}
	policy, err := env.ProjectAccess.Get(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), "default")
	require.NoError(t, err)
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, policy.ProjectID, user.UserID, "viewer"))
	before := counter.calls.Load()
	timer := time.NewTimer(1200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-running.Done():
		t.Fatal("access change cancelled the running task")
	}
	require.Equal(t, before, counter.calls.Load(), "running task polled project access")
	unblock()
	require.Eventually(t, func() bool {
		stored, err := env.Tasks.GetByID(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), task.ID)
		return err == nil && stored.Status == models.StatusCompleted
	}, 5*time.Second, 10*time.Millisecond)
	history, err := env.Executions.ListByTaskChronological(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), task.ID)
	require.NoError(t, err)
	require.Len(t, history, 1)
	require.Equal(t, models.ExecCompleted, history[0].Status)
	require.ErrorIs(t, worker.SubmitAs(actor, *task), authz.ErrDenied, "next start must be denied")
}

type revokeAfterClaimStore struct {
	persistence.TaskStore
	persistence.ExecutionAdmissionFinalizer
	afterClaim func()
}

func (s revokeAfterClaimStore) ClaimReservedTaskForDispatch(ctx context.Context, task, execution string) (*persistence.TaskDispatchClaim, bool, error) {
	claim, admitted, err := s.TaskStore.ClaimReservedTaskForDispatch(ctx, task, execution)
	if err == nil && admitted {
		s.afterClaim()
	}
	return claim, admitted, err
}

type claimAccessStore struct {
	persistence.ProjectAccessStore
	unavailable atomic.Bool
	failNext    atomic.Bool
}

func (s *claimAccessStore) Role(ctx context.Context, user, project string) (string, error) {
	if s.unavailable.Load() || s.failNext.Swap(false) {
		return "", errors.New("database busy")
	}
	return s.ProjectAccessStore.Role(ctx, user, project)
}

func TestWorkerPermissionLookupFailureAfterModelResponse(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	actor := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	model := &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test-model", AuthMethod: models.AuthMethodAPIKey, IsDefault: true}
	require.NoError(t, env.LLMConfigs.Create(ctx, model))
	task := &models.Task{ProjectID: "default", Title: "Permission check", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "Finish work", AgentID: &model.ID}
	require.NoError(t, env.Tasks.Create(actor, task))

	access := &claimAccessStore{ProjectAccessStore: env.ProjectAccess}
	caller := testutil.NewMockLLMCaller()
	caller.Response = "Finished"
	hub := events.NewExecutionStreamHub()
	var sub events.ExecutionStreamSubscriber
	caller.OnCall = func(_ context.Context, call testutil.MockLLMCall) {
		var unsubscribe func()
		var err error
		sub, unsubscribe, err = hub.Subscribe(call.ExecID)
		if err != nil {
			t.Error(err)
			return
		}
		t.Cleanup(unsubscribe)
		access.unavailable.Store(true)
	}
	llm := NewLLMService(env.LLMConfigs, env.Executions, env.Tasks, env.Projects, nil, env.Attachments)
	llm.SetExecutionStreamHub(hub)
	llm.SetLLMCaller(caller)
	promoted := make(chan string, 1)
	llm.SetQueuedTaskThreadPromoter(func(id string) { promoted <- id })
	worker := NewWorkerService(llm, 1, env.Projects)
	worker.SetLLMConfigRepo(env.LLMConfigs)
	worker.SetTaskRepo(env.Tasks)
	worker.SetExecutionRepo(env.Executions)
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, access, false)
	worker.Start(t.Context())
	defer worker.Stop()
	require.NoError(t, worker.SubmitAs(actor, *task))
	select {
	case id := <-promoted:
		require.Equal(t, task.ID, id)
	case <-time.After(5 * time.Second):
		t.Fatal("missing follow-up promotion after permission lookup failure")
	}
	require.Equal(t, 1, caller.CallCount())
	history, err := env.Executions.ListByTaskChronological(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, history, 1)
	require.Equal(t, models.ExecFailed, history[0].Status)
	select {
	case event := <-sub:
		require.Equal(t, history[0].ID, event.ExecID)
		require.Equal(t, events.ExecutionStreamError, event.Type)
		require.Equal(t, "Could not verify execution permissions", event.Error)
		saved, err := env.Executions.GetByID(actor, event.ExecID)
		require.NoError(t, err)
		require.NotNil(t, saved)
		require.Equal(t, event.Error, saved.ErrorMessage)
	default:
		t.Fatal("missing terminal event after permission lookup failure")
	}
	stored, err := env.Tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusFailed, stored.Status)
}

func TestWorkerSwarmChildLookupFailureAfterClaimUpdatesParent(t *testing.T) {
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	model := &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test-model", AuthMethod: models.AuthMethodAPIKey, IsDefault: true}
	require.NoError(t, env.LLMConfigs.Create(testOrgContext(t), model))
	parent := &models.Task{ProjectID: "default", Title: "Swarm", Category: models.CategoryActive, Status: models.StatusRunning, SwarmRole: models.SwarmRoleParent}
	require.NoError(t, env.Tasks.Create(ctx, parent))
	child := &models.Task{ProjectID: parent.ProjectID, Title: "Child", Category: models.CategoryActive, Status: models.StatusPending, SwarmRole: models.SwarmRoleWorker, ParentTaskID: &parent.ID, AgentID: &model.ID}
	require.NoError(t, env.Tasks.Create(ctx, child))

	caller := testutil.NewMockLLMCaller()
	llm := NewLLMService(env.LLMConfigs, env.Executions, env.Tasks, env.Projects, nil, env.Attachments)
	llm.SetLLMCaller(caller)
	worker := NewWorkerService(llm, 1, env.Projects)
	worker.SetTaskRepo(env.Tasks)
	worker.SetLLMConfigRepo(env.LLMConfigs)
	worker.SetExecutionRepo(env.Executions)
	access := &claimAccessStore{ProjectAccessStore: env.ProjectAccess}
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, access, false)
	worker.afterOrdinaryTaskClaim = func(models.Task) { access.failNext.Store(true) }
	swarm := NewSwarmService(nil, env.Tasks, env.Executions, worker)
	completed := make(chan error, 1)
	worker.SetOnTaskComplete(func(actor context.Context, task models.Task, _ error) {
		completed <- swarm.OnChildCompleted(actor, task.ID)
	})
	worker.Start(t.Context())
	defer worker.Stop()
	require.NoError(t, worker.SubmitAs(ctx, *child))
	select {
	case err := <-completed:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("missing swarm child completion callback")
	}
	for _, id := range []string{child.ID, parent.ID} {
		stored, err := env.Tasks.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, models.StatusFailed, stored.Status)
	}
	require.Zero(t, caller.CallCount())
}

func TestWorkerRevokedAfterReservedClaim(t *testing.T) {
	testWorkerAccessAfterClaim(t, models.ExecCancelled, models.StatusCancelled, models.CategoryBacklog)
}

func TestWorkerLookupFailureAfterReservedClaim(t *testing.T) {
	testWorkerAccessAfterClaim(t, models.ExecFailed, models.StatusFailed, models.CategoryActive)
}

func testWorkerAccessAfterClaim(t *testing.T, wantExec models.ExecutionStatus, wantStatus models.TaskStatus, wantCategory models.TaskCategory) {
	env := teststores.New(t)
	ctx := t.Context()
	org := NewOrganizationService(env.Organizations, "test")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "reserved-member", "long-test-password", "")
	require.NoError(t, err)
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
	actor := models.WithPrincipal(ctx, user.Principal)
	model := &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test-model", AuthMethod: models.AuthMethodAPIKey, IsDefault: true}
	require.NoError(t, env.LLMConfigs.Create(testOrgContext(t), model))
	task := &models.Task{ProjectID: "default", Title: "Reserved", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "Run", AgentID: &model.ID}
	require.NoError(t, env.Tasks.Create(actor, task))
	admissions, err := env.Tasks.MoveTasksToActiveLane(actor, task.ProjectID, []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending}}, models.StatusRunning)
	require.NoError(t, err)
	require.Len(t, admissions, 1)
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, TaskID: task.ID, AgentConfigID: model.ID, Content: "Next message", BindActiveTurn: true, Source: models.TaskOriginWeb}
	require.NoError(t, env.ThreadInputs.CreateQueued(actor, input))
	caller := testutil.NewMockLLMCaller()
	llm := NewLLMService(env.LLMConfigs, env.Executions, env.Tasks, env.Projects, nil, env.Attachments)
	llm.SetLLMCaller(caller)
	var promoted []string
	llm.SetQueuedTaskThreadPromoter(func(id string) { promoted = append(promoted, id) })
	worker := NewWorkerService(llm, 1, env.Projects)
	access := &claimAccessStore{ProjectAccessStore: env.ProjectAccess}
	afterClaim := make(chan error, 1)
	worker.SetTaskRepo(revokeAfterClaimStore{env.Tasks, env.Tasks.(persistence.ExecutionAdmissionFinalizer), func() {
		if wantExec == models.ExecFailed {
			access.failNext.Store(true)
			afterClaim <- nil
			return
		}
		afterClaim <- env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, task.ProjectID, user.UserID, "viewer")
	}})
	worker.SetLLMConfigRepo(env.LLMConfigs)
	worker.SetExecutionRepo(env.Executions)
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, access, false)
	worker.Start(ctx)
	t.Cleanup(worker.Stop)
	select {
	case err := <-afterClaim:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not claim the reservation")
	}
	require.Eventually(t, func() bool {
		execution, err := env.Executions.GetByID(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), admissions[0].ExecutionID)
		return err == nil && execution != nil && execution.Status == wantExec
	}, 3*time.Second, 10*time.Millisecond)
	stored, err := env.Tasks.GetByID(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), task.ID)
	require.NoError(t, err)
	require.Equal(t, wantStatus, stored.Status)
	require.Equal(t, wantCategory, stored.Category)
	worker.wg.Wait()
	require.Zero(t, caller.CallCount())
	if wantExec == models.ExecFailed {
		require.Equal(t, []string{task.ID}, promoted)
	} else {
		require.Empty(t, promoted)
	}
}

func TestWorkerLookupFailureAfterOrdinaryClaimPromotesFollowup(t *testing.T) {
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	model := &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test-model", AuthMethod: models.AuthMethodAPIKey, IsDefault: true}
	require.NoError(t, env.LLMConfigs.Create(testOrgContext(t), model))
	task := &models.Task{ProjectID: "default", Title: "Ordinary", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "Run", AgentID: &model.ID}
	require.NoError(t, env.Tasks.Create(ctx, task))
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, TaskID: task.ID, AgentConfigID: model.ID, Content: "Next message", BindActiveTurn: true, Source: models.TaskOriginWeb}
	require.NoError(t, env.ThreadInputs.CreateQueued(ctx, input))
	require.Empty(t, input.RunExecutionID)

	caller := testutil.NewMockLLMCaller()
	llm := NewLLMService(env.LLMConfigs, env.Executions, env.Tasks, env.Projects, nil, env.Attachments)
	llm.SetLLMCaller(caller)
	var promoted []string
	llm.SetQueuedTaskThreadPromoter(func(id string) { promoted = append(promoted, id) })
	worker := NewWorkerService(llm, 1, env.Projects)
	worker.SetTaskRepo(env.Tasks)
	worker.SetLLMConfigRepo(env.LLMConfigs)
	worker.SetExecutionRepo(env.Executions)
	access := &claimAccessStore{ProjectAccessStore: env.ProjectAccess}
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, access, false)
	worker.afterOrdinaryTaskClaim = func(models.Task) { access.failNext.Store(true) }
	worker.Start(t.Context())
	defer worker.Stop()
	require.NoError(t, worker.SubmitAs(ctx, *task))
	worker.wg.Wait()

	stored, err := env.Tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusFailed, stored.Status)
	require.Zero(t, caller.CallCount())
	require.Equal(t, []string{task.ID}, promoted)
}
