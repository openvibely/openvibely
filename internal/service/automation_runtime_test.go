package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/automationobs"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/internal/testutil/storefixture"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type automationRuntimeFixture struct {
	stores     *teststores.Env
	project    models.Project
	task       models.Task
	schedule   models.Schedule
	definition *models.AutomationDefinition
	repo       persistence.AutomationStore
	taskRepo   persistence.TaskStore
	schedRepo  persistence.ScheduleStore
}

func newAutomationRuntimeStoreFixture(t *testing.T, adapterKey string, opts ...teststores.Option) automationRuntimeFixture {
	t.Helper()
	return buildAutomationRuntimeFixture(t, teststores.New(t, opts...), adapterKey)
}
func buildAutomationRuntimeFixture(t *testing.T, stores *teststores.Env, adapterKey string) automationRuntimeFixture {
	t.Helper()
	projectRepo := stores.Projects
	taskRepo := stores.Tasks
	scheduleRepo := stores.Schedules
	automationRepo := stores.Automations
	project := automationTestProject(t, projectRepo, "Runtime "+adapterKey)
	task, schedule := automationTestTaskAndSchedule(t, taskRepo, scheduleRepo, project.ID, "Runtime task")
	due := time.Now().UTC().Add(-time.Minute)
	schedule.RunAt = due.Add(-time.Hour)
	schedule.NextRun = &due
	schedule.RepeatType = models.RepeatHours
	schedule.RepeatInterval = 1
	schedule.ClearContextOnStart = true
	require.NoError(t, scheduleRepo.Update(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), &schedule))
	triggerKey, taskKey, stableKey := "vision_suggestions", "vision_suggestions", "native-sdlc/runtime"
	if adapterKey == AutomationAdapterGitHubSDLC {
		triggerKey, taskKey, stableKey = "dev_inbox", "dev_inbox", "github-sdlc/runtime"
	}
	definition, _, err := NewAutomationRegistrationService(automationRepo, NewAutomationAdapterRegistry()).Register(context.Background(), AutomationRegistrationRequest{
		ProjectID: project.ID, AdapterKey: adapterKey, StableKey: stableKey,
		Resources: []models.AutomationResourceBinding{{NodeKey: triggerKey, ResourceType: "schedule", ResourceID: schedule.ID}, {NodeKey: taskKey, ResourceType: "task", ResourceID: task.ID}},
	})
	require.NoError(t, err)
	return automationRuntimeFixture{stores: stores, project: project, task: task, schedule: schedule, definition: definition, repo: automationRepo, taskRepo: taskRepo, schedRepo: scheduleRepo}
}

func (f automationRuntimeFixture) invocationStatus(t *testing.T, invocationID string) string {
	t.Helper()
	invocation, err := f.repo.GetAutomationInvocation(testOrgContext(t), f.project.ID, f.definition.Automation.ID, invocationID)
	require.NoError(t, err)
	require.NotNil(t, invocation)
	return string(invocation.Status)
}

func (f automationRuntimeFixture) workItemStatus(t *testing.T, workItemID string) string {
	t.Helper()
	item, err := f.repo.GetAutomationWorkItem(testOrgContext(t), f.project.ID, f.definition.Automation.ID, workItemID)
	require.NoError(t, err)
	require.NotNil(t, item)
	return string(item.Status)
}

func (f automationRuntimeFixture) automation(t *testing.T) models.Automation {
	t.Helper()
	definition, err := f.repo.GetDefinition(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), f.project.ID, f.definition.Automation.ID)
	require.NoError(t, err)
	require.NotNil(t, definition)
	return definition.Automation
}

func newCountingAutomationRuntimeFixture(t *testing.T, adapterKey string) (automationRuntimeFixture, storefixture.IOCounter) {
	t.Helper()
	fixture := newAutomationRuntimeStoreFixture(t, adapterKey, teststores.WithIOCounting())
	return fixture, fixture.stores.IO
}

func automationNodeByKey(t *testing.T, definition *models.AutomationDefinition, key string) models.AutomationNode {
	t.Helper()
	for _, node := range definition.Nodes {
		if node.NodeKey == key {
			return node
		}
	}
	t.Fatalf("missing automation node %s", key)
	return models.AutomationNode{}
}

func TestGitHubIssueRuntimeAssignedIssuePaginationPresenceAware(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	env := teststores.New(t)
	projectRepo := env.Projects
	project := models.Project{Name: "GitHub pagination runtime", RepoURL: "https://github.com/openvibely/openvibely"}
	require.NoError(t, projectRepo.Create(ctx, &project))
	authRepo := env.GitHubAuth
	require.NoError(t, authRepo.UpsertAuthorizedActor(ctx, &models.GitHubAuthorizedActor{GitHubLogin: "openvibely"}))

	issues := make([]GitHubIssue, 101)
	for i := range issues {
		issues[i] = GitHubIssue{Number: i + 1, Title: fmt.Sprintf("Issue %d", i+1)}
	}
	var myAssignedCalls atomic.Int32
	var assignedIssuesCalls atomic.Int32
	provider := &fakeGitHubIssueRuntimeProvider{
		listMyIssuesFn: func(context.Context, *GitHubRepoRef) (*GitHubAuthenticatedUser, []GitHubIssue, error) {
			myAssignedCalls.Add(1)
			return &GitHubAuthenticatedUser{Login: "openvibely"}, issues, nil
		},
		listAssignedIssuesFn: func(_ context.Context, _ *GitHubRepoRef, assignee string) ([]GitHubIssue, error) {
			require.Equal(t, "openvibely", assignee)
			assignedIssuesCalls.Add(1)
			return issues, nil
		},
	}
	handlers := buildGitHubIssueRuntimeHandlers(githubIssueRuntimeOptions{
		ProjectID: project.ID, ProjectRepo: projectRepo, GitHubAuthRepo: authRepo, GitHub: provider,
	})

	type paginationMetadata struct {
		Returned   int  `json:"returned"`
		Total      int  `json:"total"`
		Offset     int  `json:"offset"`
		NextOffset int  `json:"next_offset"`
		Truncated  bool `json:"truncated"`
	}
	type action struct {
		name      string
		omitted   string
		invalid   []string
		handler   chatcontrol.RuntimeActionHandler
		callCount func() int32
	}
	actions := []action{
		{
			name:      "my assigned issues",
			omitted:   `{}`,
			invalid:   []string{`{"limit":0}`, `{"Limit":0}`, `{"LIMIT":0}`, `{"limit":101}`, `{"offset":-1}`, `{"Offset":-1}`},
			handler:   handlers["github_list_my_assigned_issues"],
			callCount: myAssignedCalls.Load,
		},
		{
			name:      "assigned issues",
			omitted:   `{"assignee":"openvibely"}`,
			invalid:   []string{`{"assignee":"openvibely","limit":0}`, `{"assignee":"openvibely","Limit":0}`, `{"assignee":"openvibely","LIMIT":0}`, `{"assignee":"openvibely","limit":101}`, `{"assignee":"openvibely","offset":-1}`, `{"assignee":"openvibely","Offset":-1}`},
			handler:   handlers["github_list_assigned_issues"],
			callCount: assignedIssuesCalls.Load,
		},
	}

	for _, action := range actions {
		t.Run(action.name, func(t *testing.T) {
			callsBeforeOmitted := action.callCount()
			output, err := action.handler(ctx, json.RawMessage(action.omitted))
			if err != nil {
				t.Fatalf("omitted limit error=%v output=%q", err, output)
			}
			var metadata paginationMetadata
			if err := json.Unmarshal([]byte(output), &metadata); err != nil {
				t.Fatalf("decode omitted-limit output %q: %v", output, err)
			}
			if metadata.Returned != 100 || metadata.Total != 101 || metadata.Offset != 0 || metadata.NextOffset != 100 || !metadata.Truncated {
				t.Fatalf("omitted-limit metadata=%+v, want returned=100 total=101 offset=0 next_offset=100 truncated=true", metadata)
			}
			if calls := action.callCount(); calls != callsBeforeOmitted+1 {
				t.Fatalf("provider calls after omitted limit=%d, want %d", calls, callsBeforeOmitted+1)
			}

			callsBeforeInvalid := action.callCount()
			for _, input := range action.invalid {
				if output, err := action.handler(ctx, json.RawMessage(input)); err == nil || err.Error() != "limit must be 1-100 and offset must be non-negative" {
					t.Fatalf("invalid input %s output=%q error=%v, want validation error", input, output, err)
				}
				if calls := action.callCount(); calls != callsBeforeInvalid {
					t.Fatalf("provider calls after invalid input %s=%d, want %d", input, calls, callsBeforeInvalid)
				}
			}
		})
	}
}

func TestGitHubIssueRuntimeMyAssignedIssuesValidatesPaginationBeforeRepoResolution(t *testing.T) {
	ctx := context.Background()
	env := teststores.New(t)
	projectRepo := env.Projects
	var providerCalls atomic.Int32
	provider := &fakeGitHubIssueRuntimeProvider{
		listMyIssuesFn: func(context.Context, *GitHubRepoRef) (*GitHubAuthenticatedUser, []GitHubIssue, error) {
			providerCalls.Add(1)
			return &GitHubAuthenticatedUser{Login: "openvibely"}, nil, nil
		},
	}
	handlers := buildGitHubIssueRuntimeHandlers(githubIssueRuntimeOptions{
		ProjectID: "missing-project", ProjectRepo: projectRepo, GitHub: provider,
	})

	for _, input := range []string{
		`{"limit":0}`,
		`{"Limit":0}`,
		`{"limit":101}`,
		`{"offset":-1}`,
	} {
		if _, err := handlers["github_list_my_assigned_issues"](ctx, json.RawMessage(input)); err == nil || err.Error() != "limit must be 1-100 and offset must be non-negative" {
			t.Fatalf("invalid page input %s error=%v, want validation error", input, err)
		}
	}
	if providerCalls.Load() != 0 {
		t.Fatalf("provider calls=%d, want 0 for invalid pagination", providerCalls.Load())
	}
}

func TestAutomationManualRunUsesExistingDispatchWithoutChangingSchedule(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	triggerNode := automationNodeByKey(t, fixture.definition, "vision_suggestions")
	now := time.Now().UTC()
	require.NoError(t, fixture.stores.Fixtures.SeedAutomationInvocation(ctx, models.AutomationInvocation{
		ID: "previous-failed-manual-run", ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID,
		VersionID: fixture.definition.Version.ID, TriggerNodeID: triggerNode.ID, TriggerResourceType: "manual",
		TriggerResourceID: fixture.schedule.ID, OccurrenceKey: "manual:previous-failed", Status: "failed", CompletedAt: &now,
	}))
	_, _, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID},
		Binding: models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID,
			NodeID: triggerNode.ID, InvocationID: "previous-failed-manual-run"},
		ActivityKey: "previous-failed-manual-run:task", ActivityType: "task_execution", ActivityStatus: models.AutomationActivityFailed,
		Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: fixture.task.ID}},
	})
	require.NoError(t, err)
	require.NoError(t, fixture.stores.Fixtures.SetTaskStatus(ctx, fixture.task.ID, models.TaskStatus("failed")))
	before, err := fixture.schedRepo.GetByID(ctx, fixture.schedule.ID)
	require.NoError(t, err)

	invocations, dispatches, err := fixture.repo.ClaimManualAutomationRun(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
	require.NoError(t, err)
	require.Len(t, invocations, 1)
	require.Len(t, dispatches, 1)
	require.Equal(t, "manual", invocations[0].TriggerResourceType)
	require.Equal(t, fixture.schedule.ID, invocations[0].TriggerResourceID)
	require.Nil(t, invocations[0].ScheduledFor)
	require.Equal(t, fixture.task.ID, dispatches[0].TaskID)

	liveAfterClaim, err := NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
	require.NoError(t, err)
	require.NotNil(t, liveAfterClaim)
	var triggerLiveNode *models.AutomationLiveNode
	for i := range liveAfterClaim.Nodes {
		if liveAfterClaim.Nodes[i].ID == triggerNode.ID {
			triggerLiveNode = &liveAfterClaim.Nodes[i]
			break
		}
	}
	require.NotNil(t, triggerLiveNode)
	require.Equal(t, "running", triggerLiveNode.DisplayState, "Run now must immediately project its claimed invocation onto the Live canvas")
	require.Equal(t, 1, triggerLiveNode.Counts.Running)

	after, err := fixture.schedRepo.GetByID(ctx, fixture.schedule.ID)
	require.NoError(t, err)
	require.Equal(t, before.RunAt, after.RunAt)
	require.Equal(t, before.LastRun, after.LastRun)
	require.Equal(t, before.NextRun, after.NextRun)
	require.Equal(t, before.RepeatType, after.RepeatType)
	require.Equal(t, before.RepeatInterval, after.RepeatInterval)
	require.Equal(t, before.Enabled, after.Enabled)

	leased, err := fixture.repo.LeaseNextDispatch(ctx, "manual-run-test", time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.Equal(t, dispatches[0].ID, leased.ID)
	execution, err := fixture.taskRepo.ClaimAutomationDispatch(ctx, leased.ID, "manual-run-test")
	require.NoError(t, err)
	require.Equal(t, fixture.task.Prompt, execution.PromptSent)
	require.True(t, execution.StartsNewContext, "manual dispatch must preserve the owned Schedule's clear-context setting")
	liveAfterActivity, err := NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
	require.NoError(t, err)
	activityNodeFound := false
	for _, node := range liveAfterActivity.Nodes {
		if node.ID == triggerNode.ID {
			activityNodeFound = true
			require.Equal(t, 1, node.Counts.Running, "the invocation fallback must yield to its recorded activity without double counting")
		}
	}
	require.True(t, activityNodeFound)
	require.NoError(t, fixture.repo.MarkDispatchSubmitted(ctx, leased.ID, "manual-run-test", execution.ID))
	require.NoError(t, fixture.stores.Fixtures.SetExecutionTerminalState(ctx, execution.ID, models.ExecCompleted, time.Now().UTC()))
	require.NoError(t, fixture.stores.Fixtures.SetTaskStatus(ctx, fixture.task.ID, models.TaskStatus("completed")))
	require.NoError(t, fixture.repo.CompleteDispatch(ctx, leased.ID, execution.ID, models.ExecCompleted, ""))

	dueSchedule, err := fixture.schedRepo.GetByID(ctx, fixture.schedule.ID)
	require.NoError(t, err)
	scheduledInvocation, scheduledDispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, *dueSchedule, time.Now().UTC(), dueSchedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.Equal(t, "schedule", scheduledInvocation.TriggerResourceType)
	require.NotNil(t, scheduledDispatch, "the genuine due occurrence must still dispatch after a manual run")
}

func TestAutomationManualRunQueuesEveryScheduleEntryAndRejectsTamperedBinding(t *testing.T) {
	for _, production := range []bool{false, true} {
		name := "isolated"
		if production {
			name = "production"
		}
		t.Run(name, func(t *testing.T) {
			var opts []teststores.Option
			if production {
				opts = append(opts, teststores.WithProductionTopology())
			}
			fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC, opts...)
			ctx := testOrgContext(t)
			secondTask := models.Task{ProjectID: fixture.project.ID, Title: "Second manual entry", Category: models.CategoryScheduled, Priority: 3, Status: models.StatusPending, Prompt: "second persisted prompt"}
			require.NoError(t, fixture.taskRepo.Create(ctx, &secondTask))
			secondRunAt := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
			secondNextRun := secondRunAt.Add(time.Hour)
			secondSchedule := models.Schedule{TaskID: secondTask.ID, RunAt: secondRunAt, NextRun: &secondNextRun, RepeatType: models.RepeatHours, RepeatInterval: 1, Enabled: true, ClearContextOnStart: true}
			require.NoError(t, fixture.schedRepo.Create(ctx, &secondSchedule))
			secondNodeID := persistence.NewID()
			require.NoError(t, fixture.stores.Fixtures.SeedRetainedScheduleOwnership(ctx, models.AutomationNode{
				ID: secondNodeID, ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID,
				NodeKey: "second_manual_entry", Name: "Second manual entry", NodeType: models.AutomationNodeAgentTask, Role: "task",
			}, secondSchedule.ID))
			require.NoError(t, fixture.stores.Fixtures.SeedAutomationResource(ctx, models.AutomationDefinitionResource{
				ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID,
				NodeID: secondNodeID, ResourceType: "task", ResourceID: secondTask.ID, Relation: "owned",
			}))

			invocations, dispatches, err := fixture.repo.ClaimManualAutomationRun(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
			require.NoError(t, err)
			require.Len(t, invocations, 2)
			require.Len(t, dispatches, 2)
			dispatchedTasks := []string{dispatches[0].TaskID, dispatches[1].TaskID}
			require.ElementsMatch(t, []string{fixture.task.ID, secondTask.ID}, dispatchedTasks)
			storedSecond, err := fixture.schedRepo.GetByID(ctx, secondSchedule.ID)
			require.NoError(t, err)
			require.Equal(t, secondRunAt, storedSecond.RunAt)
			require.Equal(t, &secondNextRun, storedSecond.NextRun)
			require.Nil(t, storedSecond.LastRun)

			tampered := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC, opts...)
			require.NoError(t, tampered.stores.Fixtures.RemoveAutomationTaskBinding(ctx, tampered.definition.Version.ID, tampered.task.ID))
			invocations, dispatches, err = tampered.repo.ClaimManualAutomationRun(ctx, tampered.project.ID, tampered.definition.Automation.ID, time.Now().UTC())
			require.ErrorIs(t, err, persistence.ErrAutomationNoScheduleEntries)
			require.Empty(t, invocations)
			require.Empty(t, dispatches)
			invocationCount, err := tampered.stores.Fixtures.CountAutomationInvocations(ctx, tampered.project.ID, tampered.definition.Automation.ID, "")
			require.NoError(t, err)
			require.Zero(t, invocationCount)
		})
	}
}

func TestAutomationManualRunSkipsBusyEntryAndRejectsInactiveLifecycle(t *testing.T) {
	for _, status := range []models.TaskStatus{models.StatusQueued, models.StatusRunning} {
		t.Run(string(status), func(t *testing.T) {
			fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
			require.NoError(t, fixture.stores.Fixtures.SetTaskStatus(t.Context(), fixture.task.ID, status))
			invocations, dispatches, err := fixture.repo.ClaimManualAutomationRun(context.Background(), fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
			require.NoError(t, err)
			require.Len(t, invocations, 1)
			require.Equal(t, models.AutomationInvocationSkipped, invocations[0].Status)
			require.Equal(t, "task_running", invocations[0].SkippedReason)
			require.Empty(t, dispatches)
		})
	}

	t.Run("reserved", func(t *testing.T) {
		fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
		_, firstDispatches, err := fixture.repo.ClaimManualAutomationRun(context.Background(), fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
		require.NoError(t, err)
		require.Len(t, firstDispatches, 1)
		invocations, dispatches, err := fixture.repo.ClaimManualAutomationRun(context.Background(), fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
		require.NoError(t, err)
		require.Len(t, invocations, 1)
		require.Equal(t, models.AutomationInvocationSkipped, invocations[0].Status)
		require.Equal(t, "task_reserved", invocations[0].SkippedReason)
		require.Empty(t, dispatches)
	})

	for _, state := range []models.AutomationLifecycleState{models.AutomationPaused, models.AutomationArchived} {
		t.Run(string(state), func(t *testing.T) {
			fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
			require.NoError(t, fixture.repo.SetAutomationLifecycle(context.Background(), fixture.project.ID, fixture.definition.Automation.ID, state))
			invocations, dispatches, err := fixture.repo.ClaimManualAutomationRun(context.Background(), fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
			require.ErrorIs(t, err, persistence.ErrAutomationNotActive)
			require.Empty(t, invocations)
			require.Empty(t, dispatches)
			count, err := fixture.stores.Fixtures.CountAutomationInvocations(t.Context(), fixture.project.ID, fixture.definition.Automation.ID, "")
			require.NoError(t, err)
			require.Zero(t, count)
		})
	}
}

func TestAutomationRuntimeAdvancesStaleTerminalScheduledOccurrence(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	due := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	firstClaimAt := due.Add(5 * time.Second)
	staleEditAt := due.Add(2*time.Hour + time.Minute)
	fixture.schedule.RunAt = due
	fixture.schedule.NextRun = &due
	fixture.schedule.LastRun = nil
	fixture.schedule.RepeatType = models.RepeatHours
	fixture.schedule.RepeatInterval = 1
	require.NoError(t, fixture.schedRepo.Update(ctx, &fixture.schedule))

	firstNext := fixture.schedule.ComputeNextRun(firstClaimAt)
	invocation, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, firstClaimAt, firstNext)
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	require.Equal(t, models.AutomationInvocationClaimed, invocation.Status)

	leased, err := fixture.repo.LeaseNextDispatch(ctx, "stale-terminal-test", time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, leased)
	require.Equal(t, dispatch.ID, leased.ID)
	execution, err := fixture.taskRepo.ClaimAutomationDispatch(ctx, dispatch.ID, "stale-terminal-test")
	require.NoError(t, err)
	require.NoError(t, fixture.repo.CompleteDispatch(ctx, dispatch.ID, execution.ID, models.ExecCompleted, ""))

	stale, err := fixture.schedRepo.GetByID(ctx, fixture.schedule.ID)
	require.NoError(t, err)
	stale.NextRun = &due
	require.NoError(t, fixture.schedRepo.Update(ctx, stale))

	repairNext := stale.ComputeNextRun(staleEditAt)
	repeatedInvocation, repeatedDispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, *stale, staleEditAt, repairNext)
	require.NoError(t, err)
	require.Equal(t, invocation.ID, repeatedInvocation.ID)
	require.Equal(t, dispatch.ID, repeatedDispatch.ID)

	repaired, err := fixture.schedRepo.GetByID(ctx, fixture.schedule.ID)
	require.NoError(t, err)
	require.NotNil(t, repaired.NextRun)
	require.True(t, repaired.NextRun.Equal(*repairNext), "stale completed occurrence must advance to the next future hourly run")
	require.NotNil(t, repaired.LastRun)
	require.True(t, repaired.LastRun.Equal(firstClaimAt.UTC()), "repair must not rewrite the original run marker")

	invocationCount := fixture.scheduleInvocationCount(t)
	dispatchCount := automationRuntimeDispatchCount(t, fixture)
	envelope, err := fixture.repo.GetDispatchEnvelope(ctx, dispatch.ID)
	require.NoError(t, err)
	require.NotNil(t, envelope)
	require.Len(t, envelope.Context.Bindings, 1)
	require.Equal(t, invocation.ID, envelope.Context.Bindings[0].InvocationID)
	require.Equal(t, 1, invocationCount)
	require.Equal(t, 1, dispatchCount)
}

func TestAutomationRuntimeScheduledInvocationStartEventIdentifiesAutomation(t *testing.T) {
	broadcaster := events.NewBroadcaster()
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC, teststores.WithBroadcaster(broadcaster))
	sub, err := broadcaster.Subscribe()
	require.NoError(t, err)
	defer broadcaster.Unsubscribe(sub)

	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	now := time.Now().UTC()
	next := fixture.schedule.ComputeNextRun(now)
	invocation, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, now, next)
	require.NoError(t, err)
	require.NotNil(t, invocation)
	require.NotNil(t, dispatch)

	select {
	case event := <-sub:
		require.Equal(t, events.AutomationInvocationStarted, event.Type)
		require.Equal(t, fixture.project.ID, event.ProjectID)
		require.Equal(t, fixture.definition.Automation.ID, event.AutomationID)
		require.Equal(t, fixture.definition.Automation.Name, event.TaskName)
		require.Equal(t, invocation.ID, event.InvocationID)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for automation invocation started event")
	}
}

func TestAutomationRuntimeAtomicOccurrenceDispatchAndRestartRecovery(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []teststores.Option
	}{
		{name: "isolated"}, {name: "production", opts: []teststores.Option{teststores.WithProductionTopology()}},
	} {
		t.Run(tc.name, func(t *testing.T) { testAutomationRuntimeAtomicRecovery(t, tc.opts...) })
	}
}

func testAutomationRuntimeAtomicRecovery(t *testing.T, opts ...teststores.Option) {
	t.Helper()
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC, opts...)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	now := time.Now().UTC()
	next := fixture.schedule.ComputeNextRun(now)
	invocation, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, now, next)
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	require.Equal(t, models.AutomationInvocationClaimed, invocation.Status)

	againInvocation, againDispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, now, next)
	require.NoError(t, err)
	require.Equal(t, invocation.ID, againInvocation.ID)
	require.Equal(t, dispatch.ID, againDispatch.ID)
	storedSchedule, err := fixture.schedRepo.GetByID(ctx, fixture.schedule.ID)
	require.NoError(t, err)
	require.True(t, storedSchedule.NextRun.Equal(*next))

	const pollers = 8
	var winners atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < pollers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			leased, leaseErr := fixture.repo.LeaseNextDispatch(ctx, fmt.Sprintf("poller-%d", i), dispatch.NextAttemptAt, time.Minute)
			require.NoError(t, leaseErr)
			if leased != nil {
				winners.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	require.Equal(t, int32(1), winners.Load())

	leased, err := fixture.repo.LeaseNextDispatch(ctx, "owner", dispatch.NextAttemptAt.Add(2*time.Minute), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, leased, "expired processing lease must recover")
	execution, err := fixture.taskRepo.ClaimAutomationDispatch(ctx, dispatch.ID, "owner")
	require.NoError(t, err)
	require.Equal(t, dispatch.ID, execution.DispatchID)
	require.True(t, execution.StartsNewContext)
	sameExecution, err := fixture.taskRepo.ClaimAutomationDispatch(ctx, dispatch.ID, "owner")
	require.NoError(t, err)
	require.Equal(t, execution.ID, sameExecution.ID, "dispatch retry must resolve the prepared execution")
	require.ErrorIs(t, fixture.stores.Fixtures.RenewAutomationDispatchLease(ctx, dispatch.ID, "not-owner", now.Add(4*time.Minute)), persistence.ErrAutomationDispatchLease)
	require.NoError(t, fixture.stores.Fixtures.RenewAutomationDispatchLease(ctx, dispatch.ID, "owner", now.Add(4*time.Minute)))
	producer := automationNodeByKey(t, fixture.definition, "vision_suggestions")
	pendingBinding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID,
		InvocationID: invocation.ID, NodeID: producer.ID}
	_, pendingActivity, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{pendingBinding}}, Binding: pendingBinding,
		ActivityKey: "invocation:pending-external", ActivityType: "external_reconciliation", ActivityStatus: models.AutomationActivityPending,
	})
	require.NoError(t, err)

	reset, err := fixture.taskRepo.ResetOrphanedRunning(ctx)
	require.NoError(t, err)
	require.Zero(t, reset, "generic startup recovery must preserve prepared automation tasks")
	recovered, err := fixture.stores.Executions.RecoverStaleRunningTaskExecutions(ctx)
	require.NoError(t, err)
	require.Zero(t, recovered, "generic execution recovery must preserve dispatch executions")
	preRestartRecovered, err := fixture.stores.Executions.RecoverPreRestartRunningTaskExecutions(ctx)
	require.NoError(t, err)
	require.Zero(t, preRestartRecovered, "pre-restart recovery must preserve dispatch-reserved executions")
	preserved, err := fixture.stores.Executions.GetByID(ctx, execution.ID)
	require.NoError(t, err)
	require.Equal(t, models.ExecRunning, preserved.Status)

	require.NoError(t, fixture.repo.MarkDispatchSubmitted(ctx, dispatch.ID, "owner", execution.ID))
	require.NoError(t, fixture.stores.Executions.Complete(ctx, execution.ID, models.ExecCompleted, "ok", "", 1, 1))
	require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, fixture.task.ID, models.StatusCompleted))
	reconciler := NewAutomationReconciler(fixture.repo, fixture.stores.Executions, NewWorkerService(nil, 1, nil))
	require.NoError(t, reconciler.ReconcileOnce(ctx))
	state, err := fixture.stores.Fixtures.AutomationDispatchState(ctx, dispatch.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", state.Status)
	invocationStatus := fixture.invocationStatus(t, invocation.ID)
	require.Equal(t, "running", invocationStatus, "terminal execution must not close an invocation with pending owned activity")
	err = fixture.stores.Fixtures.CompleteAutomationActivity(ctx, pendingActivity.ID, time.Now())
	require.NoError(t, err)
	require.NoError(t, reconciler.ReconcileOnce(ctx))
	invocationStatus = fixture.invocationStatus(t, invocation.ID)
	require.Equal(t, "completed", invocationStatus)
	state, err = fixture.stores.Fixtures.AutomationDispatchState(ctx, dispatch.ID)
	require.NoError(t, err)
	require.Zero(t, state.TaskReservations)
}

func TestAutomationDeleteRejectsOrdinaryRunningExecution(t *testing.T) {
	for _, production := range []bool{false, true} {
		name := "isolated"
		if production {
			name = "production"
		}
		t.Run(name, func(t *testing.T) {
			var opts []teststores.Option
			if production {
				opts = append(opts, teststores.WithProductionTopology())
			}
			fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC, opts...)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			producer := automationNodeByKey(t, fixture.definition, "vision_suggestions")
			binding := models.AutomationBinding{
				AutomationID: fixture.definition.Automation.ID,
				VersionID:    fixture.definition.Version.ID,
				NodeID:       producer.ID,
			}
			execution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: "ordinary automation task"}
			execRepo := fixture.stores.Executions
			require.NoError(t, execRepo.Create(ctx, &execution))
			require.Empty(t, execution.DispatchID, "ordinary task execution must not depend on scheduler dispatch ownership")
			require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, fixture.task.ID, models.StatusRunning))
			_, activity, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
				Context:        models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}},
				Binding:        binding,
				WorkItemKey:    "execution:" + execution.ID + ":root",
				WorkItemKind:   "task_execution",
				WorkItemTitle:  fixture.task.Title,
				ActivityKey:    "execution:" + execution.ID + ":run",
				ActivityType:   "task_execution",
				ActivityStatus: models.AutomationActivityRunning,
				EventKey:       "execution:" + execution.ID + ":entered",
				ToNodeID:       binding.NodeID,
				Transition:     models.AutomationTransitionEntered,
				Resources:      []models.AutomationActivityResource{{ResourceType: "execution", ResourceID: execution.ID}, {ResourceType: "task", ResourceID: fixture.task.ID}},
			})
			require.NoError(t, err)

			lifecycle := NewAutomationLifecycleService(fixture.repo, fixture.schedRepo)
			err = lifecycle.Delete(ctx, fixture.project.ID, fixture.definition.Automation.ID)
			require.ErrorIs(t, err, persistence.ErrAutomationDispatchInFlight)
			definition, err := fixture.repo.GetDefinition(ctx, fixture.project.ID, fixture.definition.Automation.ID)
			require.NoError(t, err)
			require.NotNil(t, definition, "rejected deletion must preserve the Automation graph")
			persisted, err := execRepo.GetByID(ctx, execution.ID)
			require.NoError(t, err)
			require.NotNil(t, persisted)
			require.Equal(t, models.ExecRunning, persisted.Status)
			ownership, err := fixture.stores.Fixtures.AutomationExecutionOwnership(ctx, activity.ID, execution.ID)
			require.NoError(t, err)
			require.Equal(t, 1, ownership.Activities)
			require.Equal(t, 1, ownership.ExecutionResources)
			unrelated, err := fixture.stores.Fixtures.AutomationExecutionOwnership(ctx, activity.ID, "other-execution")
			require.NoError(t, err)
			require.Equal(t, 1, unrelated.Activities)
			require.Zero(t, unrelated.ExecutionResources)

			require.NoError(t, execRepo.Complete(ctx, execution.ID, models.ExecCompleted, "ok", "", 1, 1))
			require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, fixture.task.ID, models.StatusCompleted))
			require.NoError(t, lifecycle.Delete(ctx, fixture.project.ID, fixture.definition.Automation.ID), "terminal ordinary execution must not block deletion")
		})
	}
}

func TestAutomationDeleteAllowsOrphanedRunningInvocationAfterTaskDeletion(t *testing.T) {
	for _, production := range []bool{false, true} {
		name := "isolated"
		if production {
			name = "production"
		}
		t.Run(name, func(t *testing.T) {
			var opts []teststores.Option
			if production {
				opts = append(opts, teststores.WithProductionTopology())
			}
			fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC, opts...)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			now := time.Now().UTC()
			invocation, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, now, fixture.schedule.ComputeNextRun(now))
			require.NoError(t, err)
			require.NotNil(t, dispatch)
			leased, err := fixture.repo.LeaseNextDispatch(ctx, "task-deleting-process", dispatch.NextAttemptAt, time.Minute)
			require.NoError(t, err)
			require.NotNil(t, leased)
			require.Equal(t, dispatch.ID, leased.ID)
			_, err = fixture.taskRepo.ClaimAutomationDispatch(ctx, dispatch.ID, "task-deleting-process")
			require.NoError(t, err)

			require.NoError(t, fixture.taskRepo.Delete(ctx, fixture.task.ID), "ordinary task deletion reproduces the orphaned invocation in existing databases")
			invocationStatus := fixture.invocationStatus(t, invocation.ID)
			require.Equal(t, "running", invocationStatus)
			inventory, err := fixture.stores.Fixtures.AutomationState(ctx)
			require.NoError(t, err)
			require.Zero(t, inventory.Dispatches)
			executionRows, err := fixture.stores.Fixtures.CountDispatchExecutions(ctx, dispatch.ID)
			require.NoError(t, err)
			require.Zero(t, executionRows)

			lifecycle := NewAutomationLifecycleService(fixture.repo, fixture.schedRepo)
			require.NoError(t, lifecycle.Delete(ctx, fixture.project.ID, fixture.definition.Automation.ID),
				"a running invocation with no surviving dispatch or execution cannot own in-flight work")
			definition, err := fixture.repo.GetDefinition(ctx, fixture.project.ID, fixture.definition.Automation.ID)
			require.NoError(t, err)
			require.Nil(t, definition)
		})
	}
}

func TestAutomationDeleteRejectsInFlightDispatchAndPreservesRestartRecovery(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	now := time.Now().UTC()
	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, now, fixture.schedule.ComputeNextRun(now))
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	leased, err := fixture.repo.LeaseNextDispatch(ctx, "deleting-process", dispatch.NextAttemptAt, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, leased)
	require.Equal(t, dispatch.ID, leased.ID)
	execution, err := fixture.taskRepo.ClaimAutomationDispatch(ctx, dispatch.ID, "deleting-process")
	require.NoError(t, err)
	require.NoError(t, fixture.repo.MarkDispatchSubmitted(ctx, dispatch.ID, "deleting-process", execution.ID))

	lifecycle := NewAutomationLifecycleService(fixture.repo, fixture.schedRepo)
	err = lifecycle.Delete(ctx, fixture.project.ID, fixture.definition.Automation.ID)
	require.ErrorContains(t, err, "in-flight")
	definition, err := fixture.repo.GetDefinition(ctx, fixture.project.ID, fixture.definition.Automation.ID)
	require.NoError(t, err)
	require.NotNil(t, definition, "rejected deletion must preserve Automation recovery ownership")
	state, err := fixture.stores.Fixtures.AutomationDispatchState(ctx, dispatch.ID)
	require.NoError(t, err)
	require.Equal(t, 1, state.TaskReservations)
	envelope, err := fixture.repo.GetDispatchEnvelope(ctx, dispatch.ID)
	require.NoError(t, err)
	require.NotNil(t, envelope)
	require.Equal(t, dispatch.ID, envelope.DispatchID)
	persisted, err := fixture.stores.Executions.GetByID(ctx, execution.ID)
	require.NoError(t, err)
	require.NotNil(t, persisted)
	require.Equal(t, dispatch.ID, persisted.DispatchID)
	recovered, err := fixture.stores.Executions.RecoverStaleRunningTaskExecutions(ctx)
	require.NoError(t, err)
	require.Zero(t, recovered, "generic recovery must leave the preserved dispatch to Automation reconciliation")

	require.NoError(t, fixture.stores.Executions.Complete(ctx, execution.ID, models.ExecCompleted, "ok", "", 1, 1))
	require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, fixture.task.ID, models.StatusCompleted))
	reconciler := NewAutomationReconciler(fixture.repo, fixture.stores.Executions, NewWorkerService(nil, 1, nil))
	require.NoError(t, reconciler.ReconcileOnce(ctx))
	state, err = fixture.stores.Fixtures.AutomationDispatchState(ctx, dispatch.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", state.Status)
	require.NoError(t, lifecycle.Delete(ctx, fixture.project.ID, fixture.definition.Automation.ID), "terminal reconciliation must make deletion safe")
}

func TestAutomationRuntimeSchedulerRoutesOwnedTriggerAtomically(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	require.NoError(t, fixture.taskRepo.UpdateCategory(testOrgContext(t), fixture.task.ID, models.CategoryActive))
	scheduler := NewSchedulerService(fixture.schedRepo, fixture.taskRepo, NewWorkerService(nil, 1, nil))
	scheduler.SetAutomationRepo(fixture.repo)
	scheduler.checkDueTasks(context.Background())
	invocations := fixture.scheduleInvocationCount(t)
	dispatches := automationRuntimeDispatchCount(t, fixture)
	require.Equal(t, 1, invocations)
	require.Equal(t, 1, dispatches)
	stored, err := fixture.schedRepo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), fixture.schedule.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.NextRun)
	require.True(t, stored.NextRun.After(time.Now().UTC()))
	storedTask, err := fixture.taskRepo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), fixture.task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryActive, storedTask.Category, "automation scheduling must preserve an existing runnable category")
	claimedOrdinarily, err := fixture.taskRepo.ClaimTask(testOrgContext(t), fixture.task.ID)
	require.NoError(t, err)
	require.False(t, claimedOrdinarily, "ordinary task claiming must not consume an Automation reservation")

	scheduler.checkActiveTasks(context.Background())
	select {
	case submitted := <-scheduler.workerSvc.Submitted():
		t.Fatalf("reserved automation task %s was submitted through the ordinary worker path", submitted.ID)
	default:
	}
}

func TestAutomationRuntimeMonthlyMonthEndClaimPersistsNextRunSequence(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	anchor := time.Date(2026, time.January, 31, 10, 0, 0, 0, time.Local)
	fixture.schedule.RunAt = anchor.UTC()
	fixture.schedule.NextRun = &fixture.schedule.RunAt
	fixture.schedule.RepeatType = models.RepeatMonthly
	fixture.schedule.RepeatInterval = 1
	require.NoError(t, fixture.schedRepo.Update(ctx, &fixture.schedule))

	expected := []time.Time{
		time.Date(2026, time.February, 28, 10, 0, 0, 0, time.Local).UTC(),
		time.Date(2026, time.March, 31, 10, 0, 0, 0, time.Local).UTC(),
		time.Date(2026, time.April, 30, 10, 0, 0, 0, time.Local).UTC(),
		time.Date(2026, time.May, 31, 10, 0, 0, 0, time.Local).UTC(),
	}

	for i, want := range expected {
		stored, err := fixture.schedRepo.GetByID(ctx, fixture.schedule.ID)
		require.NoError(t, err)
		require.NotNil(t, stored.NextRun)
		due := *stored.NextRun
		nextRun := stored.ComputeNextRun(due)
		require.NotNil(t, nextRun)

		invocation, _, err := fixture.repo.ClaimScheduledOccurrence(ctx, *stored, due, nextRun)
		require.NoError(t, err, "claim %d", i)
		require.NotNil(t, invocation, "claim %d", i)
		require.NotNil(t, invocation.ScheduledFor, "claim %d", i)
		require.True(t, invocation.ScheduledFor.Equal(due), "claim %d scheduled_for = %v, want %v", i, invocation.ScheduledFor, due)

		persisted, err := fixture.schedRepo.GetByID(ctx, fixture.schedule.ID)
		require.NoError(t, err)
		require.NotNil(t, persisted.LastRun)
		require.True(t, persisted.LastRun.Equal(due), "claim %d last_run = %v, want %v", i, persisted.LastRun, due)
		require.NotNil(t, persisted.NextRun)
		require.True(t, persisted.NextRun.Equal(want), "claim %d next_run = %v, want %v", i, persisted.NextRun, want)
	}
}

func TestAutomationRuntimeConcurrentSchedulePollersShareOneOccurrence(t *testing.T) {
	for _, production := range []bool{false, true} {
		name := "isolated"
		if production {
			name = "production"
		}
		t.Run(name, func(t *testing.T) {
			var opts []teststores.Option
			if production {
				opts = append(opts, teststores.WithProductionTopology())
			}
			fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC, opts...)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			now := time.Now().UTC()
			next := fixture.schedule.ComputeNextRun(now)
			const pollers = 8
			type result struct {
				invocationID string
				dispatchID   string
				err          error
			}
			results := make(chan result, pollers)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := 0; i < pollers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					invocation, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, now, next)
					value := result{err: err}
					if invocation != nil {
						value.invocationID = invocation.ID
					}
					if dispatch != nil {
						value.dispatchID = dispatch.ID
					}
					results <- value
				}()
			}
			close(start)
			wg.Wait()
			close(results)
			invocations := map[string]bool{}
			dispatches := map[string]bool{}
			for value := range results {
				require.NoError(t, value.err)
				require.NotEmpty(t, value.invocationID)
				require.NotEmpty(t, value.dispatchID)
				invocations[value.invocationID] = true
				dispatches[value.dispatchID] = true
			}
			require.Len(t, invocations, 1)
			require.Len(t, dispatches, 1)
			invocationRows := fixture.scheduleInvocationCount(t)
			dispatchRows := automationRuntimeDispatchCount(t, fixture)
			require.Equal(t, 1, invocationRows)
			require.Equal(t, 1, dispatchRows)
		})
	}
}

func TestAutomationRuntimeExpectedDueCASLeavesNoOrphanInvocation(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	stale := fixture.schedule
	future := time.Now().UTC().Add(time.Hour)
	fixture.schedule.NextRun = &future
	require.NoError(t, fixture.schedRepo.Update(ctx, &fixture.schedule))
	_, _, err := fixture.repo.ClaimScheduledOccurrence(ctx, stale, time.Now().UTC(), stale.ComputeNextRun(time.Now().UTC()))
	require.ErrorIs(t, err, persistence.ErrAutomationScheduleChanged)
	invocations := fixture.scheduleInvocationCount(t)
	require.Zero(t, invocations)
}

func TestAutomationRuntimeOverlappingInvocationsProjectConcurrently(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	firstTask, firstSchedule := automationTestTaskAndSchedule(t, fixture.taskRepo, fixture.schedRepo, fixture.project.ID, "First runtime loop")
	inboxTask, inboxSchedule := automationTestTaskAndSchedule(t, fixture.taskRepo, fixture.schedRepo, fixture.project.ID, "Runtime inbox")
	due := time.Now().UTC().Add(-time.Minute)
	for _, schedule := range []*models.Schedule{&firstSchedule, &inboxSchedule} {
		schedule.NextRun = &due
		schedule.RunAt = due.Add(-time.Hour)
		schedule.RepeatType = models.RepeatHours
		schedule.RepeatInterval = 1
		require.NoError(t, fixture.schedRepo.Update(ctx, schedule))
	}
	definition, _, err := NewAutomationRegistrationService(fixture.repo, NewAutomationAdapterRegistry()).Register(ctx, AutomationRegistrationRequest{
		ProjectID: fixture.project.ID, AdapterKey: AutomationAdapterNativeSDLC, StableKey: "native-sdlc/runtime-overlap",
		Resources: []models.AutomationResourceBinding{
			{NodeKey: "vision_suggestions", ResourceType: "schedule", ResourceID: firstSchedule.ID},
			{NodeKey: "vision_suggestions", ResourceType: "task", ResourceID: firstTask.ID},
			{NodeKey: "inbox", ResourceType: "schedule", ResourceID: inboxSchedule.ID},
			{NodeKey: "inbox", ResourceType: "task", ResourceID: inboxTask.ID},
		},
	})
	require.NoError(t, err)
	first, firstDispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, firstSchedule, time.Now().UTC(), firstSchedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	second, secondDispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, inboxSchedule, time.Now().UTC(), inboxSchedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.NotNil(t, firstDispatch)
	require.NotNil(t, secondDispatch)
	require.NotEqual(t, first.ID, second.ID)
	graph, err := NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, definition.Automation.ID, time.Now())
	require.NoError(t, err)
	require.Equal(t, 2, graph.ActiveInvocations)
}

func TestAutomationRuntimeMultipleCapacityQueuedDispatchesDrainFIFOWithoutDuplicates(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	defer cancel()

	secondTask, secondSchedule := automationTestTaskAndSchedule(t, fixture.taskRepo, fixture.schedRepo, fixture.project.ID, "Second capacity-queued Automation task")
	secondDue := time.Now().UTC().Add(-2 * time.Minute)
	secondSchedule.RunAt = secondDue.Add(-time.Hour)
	secondSchedule.NextRun = &secondDue
	secondSchedule.RepeatType = models.RepeatHours
	secondSchedule.RepeatInterval = 1
	require.NoError(t, fixture.schedRepo.Update(ctx, &secondSchedule))
	secondNode := automationNodeByKey(t, fixture.definition, "bug_finder")
	require.NoError(t, fixture.stores.Fixtures.SeedAutomationTriggerOwnership(ctx, secondNode, secondSchedule.ID, secondTask.ID))

	llmConfigRepo := fixture.stores.LLMConfigs
	agent := models.LLMConfig{Name: "Multiple queued Automation worker", Provider: models.ProviderTest, Model: "test", IsDefault: true}
	require.NoError(t, llmConfigRepo.Create(ctx, &agent))
	firstPrompt := "first capacity-queued Automation task"
	secondPrompt := "second capacity-queued Automation task"
	require.NoError(t, fixture.stores.Fixtures.EditPendingAutomationTask(ctx, fixture.task.ID, agent.ID, &firstPrompt))
	require.NoError(t, fixture.stores.Fixtures.EditPendingAutomationTask(ctx, secondTask.ID, agent.ID, &secondPrompt))

	projectRepo := fixture.stores.Projects
	execRepo := fixture.stores.Executions
	llmSvc := NewLLMService(llmConfigRepo, execRepo, fixture.taskRepo, projectRepo, fixture.schedRepo, fixture.stores.Attachments)
	mockLLM := testutil.NewMockLLMCaller()
	mockLLM.Response = "multiple queued Automation tasks completed"
	mockLLM.TextOnly = mockLLM.Response
	calls := make(chan testutil.MockLLMCall, 2)
	firstRelease := make(chan struct{})
	secondRelease := make(chan struct{})
	var firstReleaseOnce, secondReleaseOnce sync.Once
	closeFirst := func() { firstReleaseOnce.Do(func() { close(firstRelease) }) }
	closeSecond := func() { secondReleaseOnce.Do(func() { close(secondRelease) }) }
	defer closeFirst()
	defer closeSecond()
	mockLLM.OnCall = func(_ context.Context, call testutil.MockLLMCall) {
		calls <- call
		if strings.Contains(call.Prompt, firstPrompt) {
			<-firstRelease
			return
		}
		<-secondRelease
	}
	llmSvc.SetLLMCaller(mockLLM)
	llmSvc.SetAutomationRepo(fixture.repo)

	worker := NewWorkerService(llmSvc, 1, projectRepo)
	worker.SetTaskRepo(fixture.taskRepo)
	worker.SetLLMConfigRepo(llmConfigRepo)
	worker.SetExecutionRepo(execRepo)
	worker.SetAutomationRepo(fixture.repo)
	worker.Start(ctx)
	defer worker.Stop()

	holder := automationTestProject(t, projectRepo, "Multiple queued Automation capacity holder")
	require.True(t, worker.TryAcquireProjectSlot(holder.ID), "global capacity must be occupied")
	capacityHeld := true
	defer func() {
		if capacityHeld {
			worker.ReleaseProjectSlot(holder.ID)
		}
	}()

	_, firstDispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.NotNil(t, firstDispatch)
	_, secondDispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, secondSchedule, time.Now().UTC(), secondSchedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.NotNil(t, secondDispatch)
	dispatcher := NewAutomationDispatcher(fixture.repo, fixture.taskRepo, worker)
	for i := 0; i < 2; i++ {
		dispatched, dispatchErr := dispatcher.DispatchOne(ctx)
		require.NoError(t, dispatchErr, "dispatch %d", i)
		require.True(t, dispatched, "dispatch %d should be submitted", i)
	}
	for _, dispatch := range []*models.AutomationDispatch{firstDispatch, secondDispatch} {
		var status string
		status = fixture.dispatchOutcome(t, dispatch.ID).Status
		require.Equal(t, "submitted", status)
	}
	fifoIDs, err := fixture.stores.Fixtures.AutomationDispatchOrder(ctx, []string{firstDispatch.ID, secondDispatch.ID})
	require.NoError(t, err)
	require.Len(t, fifoIDs, 2)
	fifoPrompts := map[string]string{firstDispatch.ID: firstPrompt, secondDispatch.ID: secondPrompt}
	require.Equal(t, 2, worker.QueueSize(), "both capacity-limited Automation tasks must remain queued")
	for _, task := range []models.Task{fixture.task, secondTask} {
		stored, getErr := fixture.taskRepo.GetByID(ctx, task.ID)
		require.NoError(t, getErr)
		require.Equal(t, models.StatusPending, stored.Status)
	}
	var reservations int
	reservations, err = fixture.stores.Fixtures.CountTaskAutomationReservations(ctx, []string{fixture.task.ID, secondTask.ID})
	require.NoError(t, err)
	require.Equal(t, 2, reservations, "each queued Automation occurrence must retain its reservation")

	worker.ReleaseProjectSlot(holder.ID)
	capacityHeld = false
	worker.DispatchNext()
	firstID, secondID := fifoIDs[0], fifoIDs[1]
	firstCall := <-calls
	require.Contains(t, firstCall.Prompt, fifoPrompts[firstID], "the first durable queue entry must dispatch first")
	if firstID == firstDispatch.ID {
		closeFirst()
	} else {
		closeSecond()
	}
	require.Eventually(t, func() bool {
		state, err := fixture.stores.Fixtures.AutomationDispatchState(ctx, firstID)
		return err == nil && state.Status == "completed"
	}, 5*time.Second, 20*time.Millisecond)

	secondCall := <-calls
	require.Contains(t, secondCall.Prompt, fifoPrompts[secondID], "the second durable queue entry must dispatch after the first")
	if secondID == firstDispatch.ID {
		closeFirst()
	} else {
		closeSecond()
	}
	require.Eventually(t, func() bool {
		first, err := fixture.stores.Fixtures.AutomationDispatchState(ctx, firstID)
		if err != nil {
			return false
		}
		second, err := fixture.stores.Fixtures.AutomationDispatchState(ctx, secondID)
		return err == nil && first.Status == "completed" && second.Status == "completed"
	}, 5*time.Second, 20*time.Millisecond)

	for _, dispatch := range []*models.AutomationDispatch{firstDispatch, secondDispatch} {
		var executions int
		executions = fixture.dispatchOutcome(t, dispatch.ID).Executions
		require.Equal(t, 1, executions, "dispatch %s must create one execution", dispatch.ID)
	}
	require.Eventually(t, func() bool { return worker.QueueSize() == 0 && worker.TotalRunning() == 0 }, 5*time.Second, 20*time.Millisecond)
	more, err := dispatcher.DispatchOne(ctx)
	require.NoError(t, err)
	require.False(t, more, "completed durable dispatches must not be submitted a second time")
}

func TestAutomationRuntimeCapacityQueueRespectsProjectAndModelLimits(t *testing.T) {
	for _, testCase := range []struct {
		name           string
		projectLimited bool
	}{
		{name: "project limit", projectLimited: true},
		{name: "model limit", projectLimited: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
			ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
			defer cancel()

			llmConfigRepo := fixture.stores.LLMConfigs
			agent := models.LLMConfig{Name: "Capacity-limited Automation worker", Provider: models.ProviderTest, Model: "test", IsDefault: true}
			if !testCase.projectLimited {
				agent.MaxWorkers = 1
			}
			require.NoError(t, llmConfigRepo.Create(ctx, &agent))
			require.NoError(t, fixture.taskRepo.UpdateAgentID(ctx, fixture.task.ID, agent.ID))

			projectRepo := fixture.stores.Projects
			if testCase.projectLimited {
				maxWorkers := 1
				fixture.project.MaxWorkers = &maxWorkers
				require.NoError(t, projectRepo.Update(ctx, &fixture.project))
			}
			execRepo := fixture.stores.Executions
			llmSvc := NewLLMService(llmConfigRepo, execRepo, fixture.taskRepo, projectRepo, fixture.schedRepo, fixture.stores.Attachments)
			mockLLM := testutil.NewMockLLMCaller()
			mockLLM.Response = "capacity-limited Automation completed"
			mockLLM.TextOnly = mockLLM.Response
			llmSvc.SetLLMCaller(mockLLM)
			llmSvc.SetAutomationRepo(fixture.repo)

			worker := NewWorkerService(llmSvc, 2, projectRepo)
			worker.SetTaskRepo(fixture.taskRepo)
			worker.SetLLMConfigRepo(llmConfigRepo)
			worker.SetExecutionRepo(execRepo)
			worker.SetAutomationRepo(fixture.repo)
			worker.Start(ctx)
			defer worker.Stop()

			capacityHeld := false
			if testCase.projectLimited {
				require.True(t, worker.TryAcquireProjectSlot(fixture.project.ID))
				capacityHeld = true
			} else {
				require.True(t, worker.TryAcquireModelSlot(agent.ID))
				capacityHeld = true
			}
			defer func() {
				if !capacityHeld {
					return
				}
				if testCase.projectLimited {
					worker.ReleaseProjectSlot(fixture.project.ID)
				} else {
					worker.ReleaseModelSlot(agent.ID)
				}
			}()

			_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
			require.NoError(t, err)
			require.NotNil(t, dispatch)
			dispatcher := NewAutomationDispatcher(fixture.repo, fixture.taskRepo, worker)
			dispatched, err := dispatcher.DispatchOne(ctx)
			require.NoError(t, err)
			require.True(t, dispatched)
			require.Equal(t, 1, worker.QueueSize(), "Automation work must remain queued at the configured limit")
			require.Zero(t, mockLLM.CallCount(), "capacity-limited Automation work must not execute early")

			stored, err := fixture.taskRepo.GetByID(ctx, fixture.task.ID)
			require.NoError(t, err)
			require.Equal(t, models.StatusPending, stored.Status)
			var executionCount, reservations int
			executionCount = fixture.dispatchState(t, dispatch.ID).Executions
			reservations = fixture.dispatchState(t, dispatch.ID).TaskReservations
			require.Zero(t, executionCount)
			require.Equal(t, 1, reservations)

			if testCase.projectLimited {
				worker.ReleaseProjectSlot(fixture.project.ID)
			} else {
				worker.ReleaseModelSlot(agent.ID)
			}
			capacityHeld = false
			worker.DispatchNext()
			require.Eventually(t, func() bool {
				state, err := fixture.stores.Fixtures.AutomationDispatchState(ctx, dispatch.ID)
				return err == nil && state.Status == "completed"
			}, 5*time.Second, 20*time.Millisecond)
			require.Equal(t, 1, mockLLM.CallCount())
			require.Eventually(t, func() bool { return worker.QueueSize() == 0 && worker.TotalRunning() == 0 }, 5*time.Second, 20*time.Millisecond)
		})
	}
}

func TestAutomationRuntimeModelTransferDoesNotHoldGlobalCapacity(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	defer cancel()

	llmConfigRepo := fixture.stores.LLMConfigs
	originalAgent := models.LLMConfig{Name: "Original transfer capacity worker", Provider: models.ProviderTest, Model: "original", IsDefault: true, MaxWorkers: 1}
	blockedAgent := models.LLMConfig{Name: "Blocked transfer capacity worker", Provider: models.ProviderTest, Model: "blocked", MaxWorkers: 1}
	ordinaryAgent := models.LLMConfig{Name: "Ordinary capacity worker", Provider: models.ProviderTest, Model: "ordinary", MaxWorkers: 1}
	require.NoError(t, llmConfigRepo.Create(ctx, &originalAgent))
	require.NoError(t, llmConfigRepo.Create(ctx, &blockedAgent))
	require.NoError(t, llmConfigRepo.Create(ctx, &ordinaryAgent))
	require.NoError(t, fixture.taskRepo.UpdateAgentID(ctx, fixture.task.ID, originalAgent.ID))

	projectRepo := fixture.stores.Projects
	execRepo := fixture.stores.Executions
	llmSvc := NewLLMService(llmConfigRepo, execRepo, fixture.taskRepo, projectRepo, fixture.schedRepo, fixture.stores.Attachments)
	mockLLM := testutil.NewMockLLMCaller()
	mockLLM.Response = "capacity transfer completed"
	mockLLM.TextOnly = mockLLM.Response
	providerStarted := make(chan testutil.MockLLMCall, 4)
	releaseAutomation := make(chan struct{})
	releaseOrdinary := make(chan struct{})
	var releaseAutomationOnce, releaseOrdinaryOnce sync.Once
	releaseAutomationNow := func() { releaseAutomationOnce.Do(func() { close(releaseAutomation) }) }
	releaseOrdinaryNow := func() { releaseOrdinaryOnce.Do(func() { close(releaseOrdinary) }) }
	mockLLM.OnCall = func(_ context.Context, call testutil.MockLLMCall) {
		providerStarted <- call
		if strings.Contains(call.Prompt, "ordinary queued task") {
			<-releaseOrdinary
			return
		}
		<-releaseAutomation
	}
	llmSvc.SetLLMCaller(mockLLM)
	llmSvc.SetAutomationRepo(fixture.repo)

	worker := NewWorkerService(llmSvc, 1, projectRepo)
	worker.SetTaskRepo(fixture.taskRepo)
	worker.SetLLMConfigRepo(llmConfigRepo)
	worker.SetExecutionRepo(execRepo)
	worker.SetAutomationRepo(fixture.repo)
	worker.beforeQueuedAutomationTaskClaim = func(models.Task) {
		err := fixture.stores.Fixtures.EditPendingAutomationTask(ctx, fixture.task.ID, blockedAgent.ID, nil)
		require.NoError(t, err)
	}
	worker.Start(ctx)
	defer worker.Stop()
	defer releaseAutomationNow()
	defer releaseOrdinaryNow()
	defer worker.CancelRunningTask(fixture.task.ID)

	holder := automationTestProject(t, projectRepo, "Model transfer global capacity holder")
	require.True(t, worker.TryAcquireProjectSlot(holder.ID), "global capacity must be occupied")
	holderSlotHeld := true
	defer func() {
		if holderSlotHeld {
			worker.ReleaseProjectSlot(holder.ID)
		}
	}()
	require.True(t, worker.TryAcquireModelSlot(blockedAgent.ID), "test must saturate the claimed model")
	blockedSlotHeld := true
	defer func() {
		if blockedSlotHeld {
			worker.ReleaseModelSlot(blockedAgent.ID)
		}
	}()

	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	dispatcher := NewAutomationDispatcher(fixture.repo, fixture.taskRepo, worker)
	dispatched, err := dispatcher.DispatchOne(ctx)
	require.NoError(t, err)
	require.True(t, dispatched)

	ordinaryProject := automationTestProject(t, projectRepo, "Ordinary task while Automation transfers model")
	ordinary := models.Task{ProjectID: ordinaryProject.ID, Title: "Ordinary capacity task", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "ordinary queued task", AgentID: &ordinaryAgent.ID}
	require.NoError(t, fixture.taskRepo.Create(ctx, &ordinary))
	worker.Submit(ordinary)

	worker.ReleaseProjectSlot(holder.ID)
	holderSlotHeld = false
	worker.DispatchNext()
	require.Eventually(t, func() bool {
		task, err := fixture.taskRepo.GetByID(ctx, fixture.task.ID)
		return err == nil && task != nil && task.Status == models.StatusRunning
	}, 5*time.Second, 20*time.Millisecond, "Automation task did not reach its claim boundary")
	require.Eventually(t, func() bool {
		return worker.ModelRunning(originalAgent.ID) == 0 && worker.ModelRunning(blockedAgent.ID) == 1
	}, 5*time.Second, 20*time.Millisecond, "Automation model reservation did not transfer to the blocked model")

	var ordinaryCall testutil.MockLLMCall
	select {
	case ordinaryCall = <-providerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("ordinary work remained blocked while Automation waited for model capacity")
	}
	require.Equal(t, ordinaryAgent.ID, ordinaryCall.Agent.ID, "the available global slot must dispatch ordinary work, not the blocked Automation model")
	releaseOrdinaryNow()
	require.Eventually(t, func() bool {
		stored, getErr := fixture.taskRepo.GetByID(ctx, ordinary.ID)
		return getErr == nil && stored != nil && stored.Status == models.StatusCompleted
	}, 5*time.Second, 20*time.Millisecond)

	worker.ReleaseModelSlot(blockedAgent.ID)
	blockedSlotHeld = false
	var automationCall testutil.MockLLMCall
	select {
	case automationCall = <-providerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("capacity-queued Automation did not dispatch after model capacity was released")
	}
	require.Equal(t, blockedAgent.ID, automationCall.Agent.ID)
	releaseAutomationNow()
	require.Eventually(t, func() bool {
		state, err := fixture.stores.Fixtures.AutomationDispatchState(ctx, dispatch.ID)
		return err == nil && state.Status == "completed"
	}, 5*time.Second, 20*time.Millisecond)
}

func TestAutomationRuntimeCancelCapacityQueuedDispatchCleansQueueAndReservation(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	defer cancel()

	llmConfigRepo := fixture.stores.LLMConfigs
	agent := models.LLMConfig{Name: "Cancellable queued Automation worker", Provider: models.ProviderTest, Model: "test", IsDefault: true}
	require.NoError(t, llmConfigRepo.Create(ctx, &agent))
	require.NoError(t, fixture.taskRepo.UpdateAgentID(ctx, fixture.task.ID, agent.ID))

	projectRepo := fixture.stores.Projects
	execRepo := fixture.stores.Executions
	llmSvc := NewLLMService(llmConfigRepo, execRepo, fixture.taskRepo, projectRepo, fixture.schedRepo, fixture.stores.Attachments)
	mockLLM := testutil.NewMockLLMCaller()
	mockLLM.Response = "should not execute"
	mockLLM.TextOnly = mockLLM.Response
	llmSvc.SetLLMCaller(mockLLM)
	llmSvc.SetAutomationRepo(fixture.repo)

	worker := NewWorkerService(llmSvc, 1, projectRepo)
	worker.SetTaskRepo(fixture.taskRepo)
	worker.SetLLMConfigRepo(llmConfigRepo)
	worker.SetExecutionRepo(execRepo)
	worker.SetAutomationRepo(fixture.repo)
	worker.Start(ctx)
	defer worker.Stop()

	holder := automationTestProject(t, projectRepo, "Queued Automation cancellation holder")
	require.True(t, worker.TryAcquireProjectSlot(holder.ID), "global capacity must be occupied")
	defer worker.ReleaseProjectSlot(holder.ID)

	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	dispatcher := NewAutomationDispatcher(fixture.repo, fixture.taskRepo, worker)
	dispatched, err := dispatcher.DispatchOne(ctx)
	require.NoError(t, err)
	require.True(t, dispatched)
	require.Equal(t, 1, worker.QueueSize())

	taskSvc := NewTaskService(fixture.taskRepo, fixture.stores.Attachments, worker)
	require.NoError(t, taskSvc.CancelTask(ctx, fixture.task.ID))

	storedTask, err := fixture.taskRepo.GetByID(ctx, fixture.task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCancelled, storedTask.Status)
	require.Equal(t, models.CategoryScheduled, storedTask.Category)
	require.Zero(t, worker.QueueSize(), "cancelled queued Automation work must leave the in-memory queue")

	var dispatchStatus string
	var reservations int
	dispatchStatus = fixture.dispatchState(t, dispatch.ID).Status
	reservations = fixture.dispatchState(t, dispatch.ID).TaskReservations
	require.Equal(t, "failed", dispatchStatus, "cancellation must terminalize the durable dispatch")
	require.Zero(t, reservations, "cancellation must release the durable reservation")
	require.Zero(t, mockLLM.CallCount(), "cancelled capacity-queued Automation work must not reach the provider")
}

func TestAutomationRuntimePreparedDispatchWaitsPendingForGlobalCapacity(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	defer cancel()

	llmConfigRepo := fixture.stores.LLMConfigs
	agent := models.LLMConfig{Name: "Automation capacity worker", Provider: models.ProviderTest, Model: "test", IsDefault: true}
	require.NoError(t, llmConfigRepo.Create(ctx, &agent))
	require.NoError(t, fixture.taskRepo.UpdateAgentID(ctx, fixture.task.ID, agent.ID))

	projectRepo := fixture.stores.Projects
	execRepo := fixture.stores.Executions
	llmSvc := NewLLMService(llmConfigRepo, execRepo, fixture.taskRepo, projectRepo, fixture.schedRepo, fixture.stores.Attachments)
	mockLLM := testutil.NewMockLLMCaller()
	mockLLM.Response = "automation capacity run completed"
	mockLLM.TextOnly = mockLLM.Response
	llmSvc.SetLLMCaller(mockLLM)
	llmSvc.SetAutomationRepo(fixture.repo)

	worker := NewWorkerService(llmSvc, 2, projectRepo)
	worker.SetTaskRepo(fixture.taskRepo)
	worker.SetLLMConfigRepo(llmConfigRepo)
	worker.SetExecutionRepo(execRepo)
	worker.SetAutomationRepo(fixture.repo)
	worker.Start(ctx)
	defer worker.Stop()

	otherProject := automationTestProject(t, projectRepo, "Existing capacity holder")
	require.True(t, worker.TryAcquireProjectSlot(otherProject.ID))
	require.True(t, worker.TryAcquireProjectSlot(otherProject.ID))
	defer func() {
		for worker.TotalRunning() > 0 {
			worker.ReleaseProjectSlot(otherProject.ID)
		}
	}()

	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	dispatcher := NewAutomationDispatcher(fixture.repo, fixture.taskRepo, worker)
	dispatched, err := dispatcher.DispatchOne(ctx)
	require.NoError(t, err)
	require.True(t, dispatched)

	storedTask, err := fixture.taskRepo.GetByID(ctx, fixture.task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusPending, storedTask.Status, "capacity-waiting Automation work must remain visually queued")
	var executionCount int
	executionCount = fixture.dispatchState(t, dispatch.ID).Executions
	require.Zero(t, executionCount, "capacity-waiting Automation work must not have a running execution")
	require.Equal(t, 2, worker.TotalRunning())

	worker.ReleaseProjectSlot(otherProject.ID)
	worker.ReleaseProjectSlot(otherProject.ID)
	worker.dispatchNext()
	require.Eventually(t, func() bool {
		state, err := fixture.stores.Fixtures.AutomationDispatchState(ctx, dispatch.ID)
		return err == nil && state.Status == "completed"
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, 1, mockLLM.CallCount())
}

func TestAutomationRuntimeCapacityQueuedDispatchUsesEditedTaskAndModelCapacity(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	defer cancel()

	llmConfigRepo := fixture.stores.LLMConfigs
	originalAgent := models.LLMConfig{Name: "Original Automation worker", Provider: models.ProviderTest, Model: "original", IsDefault: true, MaxWorkers: 1}
	revisedAgent := models.LLMConfig{Name: "Revised Automation worker", Provider: models.ProviderTest, Model: "revised", MaxWorkers: 1}
	admittedAgent := models.LLMConfig{Name: "Atomically admitted Automation worker", Provider: models.ProviderTest, Model: "admitted", MaxWorkers: 1}
	require.NoError(t, llmConfigRepo.Create(ctx, &originalAgent))
	require.NoError(t, llmConfigRepo.Create(ctx, &revisedAgent))
	require.NoError(t, llmConfigRepo.Create(ctx, &admittedAgent))
	require.NoError(t, fixture.taskRepo.UpdateAgentID(ctx, fixture.task.ID, originalAgent.ID))

	projectRepo := fixture.stores.Projects
	execRepo := fixture.stores.Executions
	llmSvc := NewLLMService(llmConfigRepo, execRepo, fixture.taskRepo, projectRepo, fixture.schedRepo, fixture.stores.Attachments)
	mockLLM := testutil.NewMockLLMCaller()
	mockLLM.Response = "edited automation run completed"
	mockLLM.TextOnly = mockLLM.Response
	providerStarted := make(chan struct{})
	releaseProvider := make(chan struct{})
	mockLLM.OnCall = func(context.Context, testutil.MockLLMCall) {
		close(providerStarted)
		<-releaseProvider
	}
	llmSvc.SetLLMCaller(mockLLM)
	llmSvc.SetAutomationRepo(fixture.repo)

	worker := NewWorkerService(llmSvc, 1, projectRepo)
	worker.SetTaskRepo(fixture.taskRepo)
	worker.SetLLMConfigRepo(llmConfigRepo)
	worker.SetExecutionRepo(execRepo)
	worker.SetAutomationRepo(fixture.repo)
	const admittedPrompt = "execute the atomically admitted Automation prompt"
	claimEditResult := make(chan error, 1)
	worker.beforeQueuedAutomationTaskClaim = func(models.Task) {
		prompt := admittedPrompt
		err := fixture.stores.Fixtures.EditPendingAutomationTask(ctx, fixture.task.ID, admittedAgent.ID, &prompt)
		claimEditResult <- err
	}
	worker.Start(ctx)
	defer worker.Stop()

	capacityProject := automationTestProject(t, projectRepo, "Existing capacity holder for edited Automation")
	require.True(t, worker.TryAcquireProjectSlot(capacityProject.ID))
	capacityHeld := true
	defer func() {
		if capacityHeld {
			worker.ReleaseProjectSlot(capacityProject.ID)
		}
		select {
		case <-releaseProvider:
		default:
			close(releaseProvider)
		}
	}()

	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	dispatcher := NewAutomationDispatcher(fixture.repo, fixture.taskRepo, worker)
	dispatched, err := dispatcher.DispatchOne(ctx)
	require.NoError(t, err)
	require.True(t, dispatched)

	const revisedPrompt = "execute the revised capacity-queued Automation prompt"
	editedPrompt := revisedPrompt
	require.NoError(t, fixture.stores.Fixtures.EditPendingAutomationTask(ctx, fixture.task.ID, revisedAgent.ID, &editedPrompt))

	worker.ReleaseProjectSlot(capacityProject.ID)
	capacityHeld = false
	worker.dispatchNext()
	select {
	case <-providerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("edited capacity-queued Automation did not reach provider")
	}
	select {
	case err := <-claimEditResult:
		require.NoError(t, err)
	default:
		t.Fatal("expected deterministic edit at queued Automation claim boundary")
	}

	require.Equal(t, admittedAgent.ID, mockLLM.LastCall().Agent.ID)
	require.Contains(t, mockLLM.LastCall().Prompt, admittedPrompt)
	require.Equal(t, 0, worker.ModelRunning(originalAgent.ID), "original stale model must not own capacity")
	require.Equal(t, 0, worker.ModelRunning(revisedAgent.ID), "refreshed model slot must transfer after the atomic claim")
	require.Equal(t, 1, worker.ModelRunning(admittedAgent.ID), "atomically admitted model must own capacity")

	var promptSent, executionAgentID string
	{
		outcome := fixture.dispatchOutcome(t, dispatch.ID)
		promptSent = outcome.PromptSent
		executionAgentID = outcome.AgentConfigID
	}
	require.Equal(t, admittedPrompt, promptSent)
	require.Equal(t, admittedAgent.ID, executionAgentID)

	close(releaseProvider)
	require.Eventually(t, func() bool {
		state, err := fixture.stores.Fixtures.AutomationDispatchState(ctx, dispatch.ID)
		return err == nil && state.Status == "completed"
	}, 5*time.Second, 20*time.Millisecond)
}

func TestAutomationRuntimeCancellationDuringAdmittedModelTransferTerminalizesDispatch(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	defer cancel()

	llmConfigRepo := fixture.stores.LLMConfigs
	originalAgent := models.LLMConfig{Name: "Original transfer worker", Provider: models.ProviderTest, Model: "original", IsDefault: true, MaxWorkers: 1}
	blockedAgent := models.LLMConfig{Name: "Blocked admitted transfer worker", Provider: models.ProviderTest, Model: "blocked", MaxWorkers: 1}
	require.NoError(t, llmConfigRepo.Create(ctx, &originalAgent))
	require.NoError(t, llmConfigRepo.Create(ctx, &blockedAgent))
	require.NoError(t, fixture.taskRepo.UpdateAgentID(ctx, fixture.task.ID, originalAgent.ID))

	projectRepo := fixture.stores.Projects
	execRepo := fixture.stores.Executions
	llmSvc := NewLLMService(llmConfigRepo, execRepo, fixture.taskRepo, projectRepo, fixture.schedRepo, fixture.stores.Attachments)
	mockLLM := testutil.NewMockLLMCaller()
	llmSvc.SetLLMCaller(mockLLM)
	llmSvc.SetAutomationRepo(fixture.repo)

	worker := NewWorkerService(llmSvc, 1, projectRepo)
	worker.SetTaskRepo(fixture.taskRepo)
	worker.SetLLMConfigRepo(llmConfigRepo)
	worker.SetExecutionRepo(execRepo)
	worker.SetAutomationRepo(fixture.repo)
	claimEdited := make(chan error, 1)
	worker.beforeQueuedAutomationTaskClaim = func(models.Task) {
		err := fixture.stores.Fixtures.EditPendingAutomationTask(ctx, fixture.task.ID, blockedAgent.ID, nil)
		claimEdited <- err
	}
	require.True(t, worker.TryAcquireModelSlot(blockedAgent.ID), "test must saturate the atomically admitted model")
	blockedSlotHeld := true
	defer func() {
		if blockedSlotHeld {
			worker.ReleaseModelSlot(blockedAgent.ID)
		}
	}()
	worker.Start(ctx)
	defer worker.Stop()

	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	dispatcher := NewAutomationDispatcher(fixture.repo, fixture.taskRepo, worker)
	dispatched, err := dispatcher.DispatchOne(ctx)
	require.NoError(t, err)
	require.True(t, dispatched)

	select {
	case err := <-claimEdited:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("queued Automation did not reach the model-transfer claim boundary")
	}
	require.Eventually(t, func() bool {
		state, err := fixture.stores.Fixtures.InspectAutomationDispatch(ctx, dispatch.ID)
		taskStatus := state.TaskStatus
		executionStatus := state.ExecutionStatus
		return err == nil && taskStatus == string(models.StatusRunning) && executionStatus == string(models.ExecRunning)
	}, 5*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		return worker.TotalRunning() == 0 && worker.ProjectRunning(fixture.task.ProjectID) == 0 &&
			worker.ModelRunning(originalAgent.ID) == 0 && worker.ModelRunning(blockedAgent.ID) == 1
	}, 5*time.Second, 20*time.Millisecond, "stale model reservation must be released before transfer wait")

	require.True(t, worker.CancelRunningTask(fixture.task.ID))
	require.Eventually(t, func() bool {
		state, err := fixture.stores.Fixtures.InspectAutomationDispatch(ctx, dispatch.ID)
		taskStatus := state.TaskStatus
		executionStatus := state.ExecutionStatus
		dispatchStatus := state.Status
		invocationStatus := state.InvocationStatus
		executionError := state.ExecutionError
		reservations := state.Reservations
		executionCompleted := state.ExecutionCompleted
		invocationCompleted := state.InvocationCompleted
		return err == nil && taskStatus == string(models.StatusCancelled) && executionStatus == string(models.ExecCancelled) &&
			dispatchStatus == "failed" && invocationStatus == string(models.AutomationInvocationCancelled) && reservations == 0 &&
			executionCompleted && invocationCompleted && strings.Contains(executionError, "cancelled")
	}, 5*time.Second, 20*time.Millisecond)
	require.Zero(t, mockLLM.CallCount(), "provider must not run after cancellation during model transfer")
	require.Equal(t, 0, worker.TotalRunning())
	require.Equal(t, 0, worker.ProjectRunning(fixture.task.ProjectID))
	require.Equal(t, 0, worker.ModelRunning(originalAgent.ID))
	require.Equal(t, 1, worker.ModelRunning(blockedAgent.ID), "worker must not release the test-owned saturated slot")
	worker.ReleaseModelSlot(blockedAgent.ID)
	blockedSlotHeld = false
	require.Equal(t, 0, worker.ModelRunning(blockedAgent.ID))

	var activityStatus string
	activityStatus = fixture.dispatchOutcome(t, dispatch.ID).ActivityStatus
	require.Equal(t, string(models.AutomationActivityCancelled), activityStatus)
}

func TestAutomationRuntimeSetupFailureAfterClaimTerminalizesDispatch(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	defer cancel()

	llmConfigRepo := fixture.stores.LLMConfigs
	agent := models.LLMConfig{Name: "Removed queued Automation worker", Provider: models.ProviderTest, Model: "removed", IsDefault: true, MaxWorkers: 1}
	require.NoError(t, llmConfigRepo.Create(ctx, &agent))
	require.NoError(t, fixture.taskRepo.UpdateAgentID(ctx, fixture.task.ID, agent.ID))

	projectRepo := fixture.stores.Projects
	execRepo := fixture.stores.Executions
	llmSvc := NewLLMService(llmConfigRepo, execRepo, fixture.taskRepo, projectRepo, fixture.schedRepo, fixture.stores.Attachments)
	mockLLM := testutil.NewMockLLMCaller()
	llmSvc.SetLLMCaller(mockLLM)
	llmSvc.SetAutomationRepo(fixture.repo)

	worker := NewWorkerService(llmSvc, 1, projectRepo)
	worker.SetTaskRepo(fixture.taskRepo)
	worker.SetLLMConfigRepo(llmConfigRepo)
	worker.SetExecutionRepo(execRepo)
	worker.SetAutomationRepo(fixture.repo)
	modelRemoved := make(chan error, 1)
	worker.beforeQueuedAutomationTaskClaim = func(models.Task) {
		configs, err := llmConfigRepo.List(ctx)
		if err == nil {
			for _, config := range configs {
				if err = llmConfigRepo.Delete(ctx, config.ID); err != nil {
					break
				}
			}
		}
		modelRemoved <- err
	}
	worker.Start(ctx)
	defer worker.Stop()

	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	dispatcher := NewAutomationDispatcher(fixture.repo, fixture.taskRepo, worker)
	dispatched, err := dispatcher.DispatchOne(ctx)
	require.NoError(t, err)
	require.True(t, dispatched)

	select {
	case err := <-modelRemoved:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("queued Automation did not reach the model-removal claim boundary")
	}

	require.Eventually(t, func() bool {
		state, err := fixture.stores.Fixtures.InspectAutomationDispatch(ctx, dispatch.ID)
		taskStatus := state.TaskStatus
		executionStatus := state.ExecutionStatus
		dispatchStatus := state.Status
		invocationStatus := state.InvocationStatus
		activityStatus := state.ActivityStatus
		executionError := state.ExecutionError
		reservations := state.Reservations
		executionCompleted := state.ExecutionCompleted
		invocationCompleted := state.InvocationCompleted
		return err == nil && taskStatus == string(models.StatusFailed) && executionStatus == string(models.ExecFailed) &&
			dispatchStatus == "failed" && invocationStatus == string(models.AutomationInvocationFailed) &&
			activityStatus == string(models.AutomationActivityFailed) && reservations == 0 && executionCompleted &&
			invocationCompleted && strings.Contains(executionError, "no agent configured")
	}, 5*time.Second, 20*time.Millisecond)
	require.Zero(t, mockLLM.CallCount(), "provider must not run when the admitted model disappears")
	require.Equal(t, 0, worker.TotalRunning())
	require.Equal(t, 0, worker.ProjectRunning(fixture.task.ProjectID))
	require.Equal(t, 0, worker.ModelRunning(agent.ID))
}

func TestAutomationRuntimePreparedDispatchUsesExistingWorkerPipeline(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	defer cancel()
	llmConfigRepo := fixture.stores.LLMConfigs
	agent := models.LLMConfig{Name: "Automation worker", Provider: models.ProviderTest, Model: "test", IsDefault: true}
	require.NoError(t, llmConfigRepo.Create(ctx, &agent))
	require.NoError(t, fixture.taskRepo.UpdateAgentID(ctx, fixture.task.ID, agent.ID))
	projectRepo := fixture.stores.Projects
	execRepo := fixture.stores.Executions
	llmSvc := NewLLMService(llmConfigRepo, execRepo, fixture.taskRepo, projectRepo, fixture.schedRepo, fixture.stores.Attachments)
	mockLLM := testutil.NewMockLLMCaller()
	mockLLM.Response = "automation run completed"
	mockLLM.TextOnly = mockLLM.Response
	llmSvc.SetLLMCaller(mockLLM)
	llmSvc.SetAutomationRepo(fixture.repo)
	worker := NewWorkerService(llmSvc, 1, projectRepo)
	worker.SetTaskRepo(fixture.taskRepo)
	worker.SetLLMConfigRepo(llmConfigRepo)
	worker.SetExecutionRepo(execRepo)
	worker.SetAutomationRepo(fixture.repo)
	worker.Start(ctx)
	defer worker.Stop()

	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	crashedLease, err := fixture.repo.LeaseNextDispatch(ctx, "crashed-process", time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.Equal(t, dispatch.ID, crashedLease.ID)
	crashExecution, err := fixture.taskRepo.ClaimAutomationDispatch(ctx, dispatch.ID, "crashed-process")
	require.NoError(t, err)
	past := time.Now().UTC().Add(-time.Minute)
	require.NoError(t, fixture.stores.Fixtures.ExpireAutomationDispatch(ctx, dispatch.ID, past))
	dispatcher := NewAutomationDispatcher(fixture.repo, fixture.taskRepo, worker)
	dispatched, err := dispatcher.DispatchOne(ctx)
	require.NoError(t, err)
	require.True(t, dispatched)
	require.Eventually(t, func() bool {
		state, err := fixture.stores.Fixtures.AutomationDispatchState(ctx, dispatch.ID)
		return err == nil && state.Status == "completed"
	}, 5*time.Second, 20*time.Millisecond)
	var executionCount int
	executionCount = fixture.dispatchOutcome(t, dispatch.ID).Executions
	require.Equal(t, 1, executionCount, "prepared dispatch must reuse one execution through the normal worker pipeline")
	var activityCount int
	activityCount = fixture.dispatchOutcome(t, dispatch.ID).Activities
	require.Equal(t, 1, activityCount)
	var executionActivityCount int
	var preparedExecutionID string
	preparedExecutionID = fixture.dispatchOutcome(t, dispatch.ID).ExecutionID
	require.Equal(t, crashExecution.ID, preparedExecutionID, "restart recovery must submit the precreated execution")
	executionActivityCount = fixture.dispatchOutcome(t, dispatch.ID).ExecutionActivities
	require.Equal(t, 1, executionActivityCount, "prepared execution must not create a second generic runtime activity")
}

func TestAutomationRuntimeReclaimedDispatchAlreadyQueuedIsAcknowledged(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	leased, err := fixture.repo.LeaseNextDispatch(ctx, "crashed-owner", time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.Equal(t, dispatch.ID, leased.ID)
	execution, err := fixture.taskRepo.ClaimAutomationDispatch(ctx, dispatch.ID, "crashed-owner")
	require.NoError(t, err)
	worker := NewWorkerService(nil, 1, nil)
	worker.Submit(fixture.task)
	past := time.Now().UTC().Add(-time.Minute)
	require.NoError(t, fixture.stores.Fixtures.ExpireAutomationDispatch(ctx, dispatch.ID, past))
	dispatcher := NewAutomationDispatcher(fixture.repo, fixture.taskRepo, worker)
	dispatched, err := dispatcher.DispatchOne(ctx)
	require.NoError(t, err)
	require.True(t, dispatched)
	var status, storedExecutionID string
	{
		outcome := fixture.dispatchOutcome(t, dispatch.ID)
		status = outcome.Status
		storedExecutionID = outcome.ExecutionID
	}
	require.Equal(t, "submitted", status)
	require.Equal(t, execution.ID, storedExecutionID)
}

func TestAutomationRuntimeReconcilerAbandonsCancelledCapacityQueuedDispatch(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	leased, err := fixture.repo.LeaseNextDispatch(ctx, "owner", time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.NoError(t, fixture.repo.MarkDispatchQueued(ctx, leased.ID, "owner"))
	require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, fixture.task.ID, models.StatusCancelled))

	reconciler := NewAutomationReconciler(fixture.repo, fixture.stores.Executions, NewWorkerService(nil, 1, nil))
	require.NoError(t, reconciler.ReconcileOnce(ctx))
	var dispatchStatus string
	dispatchStatus = fixture.dispatchState(t, dispatch.ID).Status
	require.Equal(t, "failed", dispatchStatus)
	invocationStatus := fixture.invocationStatus(t, dispatch.InvocationID)
	require.Equal(t, "cancelled", invocationStatus)
	var reservations int
	reservations = fixture.dispatchState(t, dispatch.ID).TaskReservations
	require.Zero(t, reservations)
}

func TestAutomationRuntimeReconcilerCancelsPreparedDispatchForCancelledTask(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	leased, err := fixture.repo.LeaseNextDispatch(ctx, "cancelled-task-owner", time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.Equal(t, dispatch.ID, leased.ID)
	execution, err := fixture.taskRepo.ClaimAutomationDispatch(ctx, dispatch.ID, "cancelled-task-owner")
	require.NoError(t, err)
	require.NoError(t, fixture.repo.MarkDispatchSubmitted(ctx, dispatch.ID, "cancelled-task-owner", execution.ID))

	// Simulate a process loss after TaskService persisted cancellation but before
	// its in-memory worker cleanup could cancel the prepared execution.
	require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, fixture.task.ID, models.StatusCancelled))
	hub := events.NewExecutionStreamHub()
	sub, unsubscribe, subErr := hub.Subscribe(execution.ID)
	require.NoError(t, subErr)
	defer unsubscribe()
	worker := NewWorkerService(&LLMService{executionStreamHub: hub}, 1, nil)
	reconciler := NewAutomationReconciler(fixture.repo, fixture.stores.Executions, worker)
	require.NoError(t, reconciler.ReconcileOnce(ctx))

	var dispatchStatus, invocationStatus, executionStatus string
	{
		outcome := fixture.dispatchOutcome(t, dispatch.ID)
		dispatchStatus = outcome.Status
		invocationStatus = outcome.InvocationStatus
		executionStatus = outcome.ExecutionStatus
	}
	require.Equal(t, "failed", dispatchStatus)
	require.Equal(t, string(models.AutomationInvocationCancelled), invocationStatus)
	require.Equal(t, string(models.ExecCancelled), executionStatus)
	select {
	case ev, ok := <-sub:
		require.True(t, ok)
		require.Equal(t, events.ExecutionStreamDone, ev.Type)
		require.Equal(t, string(models.ExecCancelled), ev.Status)
	default:
		t.Fatal("cancelled execution subscriber received no terminal event")
	}
	select {
	case _, ok := <-sub:
		require.False(t, ok, "terminal subscription must close")
	default:
		t.Fatal("terminal subscription remained open")
	}
	var reservations int
	reservations = fixture.dispatchOutcome(t, dispatch.ID).Reservations
	require.Zero(t, reservations)
	storedTask, err := fixture.taskRepo.GetByID(ctx, fixture.task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryBacklog, storedTask.Category, "recovered cancelled scheduled Automation task must remain visible in Backlog")
}

func TestAutomationRuntimeDispatcherDoesNotResurrectCancelledPreparedExecution(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	leased, err := fixture.repo.LeaseNextDispatch(ctx, "dispatcher-crash-owner", time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.Equal(t, dispatch.ID, leased.ID)
	execution, err := fixture.taskRepo.ClaimAutomationDispatch(ctx, dispatch.ID, "dispatcher-crash-owner")
	require.NoError(t, err)
	require.NotEmpty(t, execution.ID)

	// Simulate a crash after execution creation but before the dispatcher
	// acknowledged the prepared execution in the outbox.
	require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, fixture.task.ID, models.StatusCancelled))
	past := time.Now().UTC().Add(-time.Minute)
	require.NoError(t, fixture.stores.Fixtures.ExpireAutomationDispatch(ctx, dispatch.ID, past))

	hub := events.NewExecutionStreamHub()
	sub, unsubscribe, subErr := hub.Subscribe(execution.ID)
	require.NoError(t, subErr)
	defer unsubscribe()
	worker := NewWorkerService(&LLMService{executionStreamHub: hub}, 1, nil)
	dispatcher := NewAutomationDispatcher(fixture.repo, fixture.taskRepo, worker)
	dispatched, err := dispatcher.DispatchOne(ctx)
	require.NoError(t, err)
	require.True(t, dispatched)

	var dispatchStatus, invocationStatus, executionStatus string
	{
		outcome := fixture.dispatchOutcome(t, dispatch.ID)
		dispatchStatus = outcome.Status
		invocationStatus = outcome.InvocationStatus
		executionStatus = outcome.ExecutionStatus
	}
	require.Equal(t, "failed", dispatchStatus)
	require.Equal(t, string(models.AutomationInvocationCancelled), invocationStatus)
	require.Equal(t, string(models.ExecCancelled), executionStatus)
	select {
	case ev, ok := <-sub:
		require.True(t, ok)
		require.Equal(t, events.ExecutionStreamDone, ev.Type)
		require.Equal(t, string(models.ExecCancelled), ev.Status)
	default:
		t.Fatal("cancelled execution subscriber received no terminal event")
	}
	select {
	case _, ok := <-sub:
		require.False(t, ok, "terminal subscription must close")
	default:
		t.Fatal("terminal subscription remained open")
	}
	var reservations int
	reservations = fixture.dispatchOutcome(t, dispatch.ID).Reservations
	require.Zero(t, reservations)
}

func TestAutomationRuntimeReconcilerResubmitsCapacityQueuedPreparedDispatch(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	require.NotNil(t, dispatch)
	leased, err := fixture.repo.LeaseNextDispatch(ctx, "owner", time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.Equal(t, dispatch.ID, leased.ID)
	require.NoError(t, fixture.repo.MarkDispatchQueued(ctx, dispatch.ID, "owner"))

	storedTask, err := fixture.taskRepo.GetByID(ctx, fixture.task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusPending, storedTask.Status)
	worker := NewWorkerService(nil, 1, nil)
	reconciler := NewAutomationReconciler(fixture.repo, fixture.stores.Executions, worker)
	require.NoError(t, reconciler.ReconcileOnce(ctx))
	select {
	case submitted := <-worker.Submitted():
		require.Equal(t, fixture.task.ID, submitted.ID)
	default:
		t.Fatal("expected reconciler to resubmit the capacity-queued prepared dispatch")
	}
	var executionCount int
	executionCount = fixture.dispatchState(t, dispatch.ID).Executions
	require.Zero(t, executionCount)
}

func TestAutomationRuntimeReconcilerResubmitsAcknowledgedPreparedExecution(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	leased, err := fixture.repo.LeaseNextDispatch(ctx, "owner", time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.Equal(t, dispatch.ID, leased.ID)
	execution, err := fixture.taskRepo.ClaimAutomationDispatch(ctx, dispatch.ID, "owner")
	require.NoError(t, err)
	require.NoError(t, fixture.repo.MarkDispatchSubmitted(ctx, dispatch.ID, "owner", execution.ID))
	worker := NewWorkerService(nil, 1, nil)
	reconciler := NewAutomationReconciler(fixture.repo, fixture.stores.Executions, worker)
	require.NoError(t, reconciler.ReconcileOnce(ctx))
	select {
	case submitted := <-worker.Submitted():
		require.Equal(t, fixture.task.ID, submitted.ID)
	default:
		t.Fatal("expected reconciler to resubmit the durable prepared execution")
	}
}

func TestAutomationRuntimeReconcilesTerminalExecutionProjectionAfterCrash(t *testing.T) {
	automationobs.ResetForTest()
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	inbox := automationNodeByKey(t, fixture.definition, "inbox")
	implementation := automationNodeByKey(t, fixture.definition, "implementation")
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: implementation.ID}
	item, _, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		WorkItemKey: "crash:item", ActivityKey: "crash:handoff", ActivityType: "handoff", ActivityStatus: models.AutomationActivityCompleted,
		EventKey: "crash:implementation", FromNodeID: inbox.ID, ToNodeID: implementation.ID, Transition: models.AutomationTransitionEntered,
	})
	require.NoError(t, err)
	binding.WorkItemID = item.ID
	execution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: "crash recovery"}
	execRepo := fixture.stores.Executions
	require.NoError(t, execRepo.Create(ctx, &execution))
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		ActivityKey: "execution:" + execution.ID + ":run", ActivityType: "task_execution", ActivityStatus: models.AutomationActivityRunning,
		Resources: []models.AutomationActivityResource{{ResourceType: "execution", ResourceID: execution.ID}, {ResourceType: "task", ResourceID: fixture.task.ID}},
	})
	require.NoError(t, err)
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		ActivityKey: "execution:" + execution.ID + ":external-action", ActivityType: "create_notification", ActivityStatus: models.AutomationActivityCompleted,
		Resources: []models.AutomationActivityResource{{ResourceType: "execution", ResourceID: execution.ID}},
	})
	require.NoError(t, err)
	err = fixture.stores.Fixtures.SetExecutionTerminalState(ctx, execution.ID, models.ExecCompleted, time.Now().UTC().Truncate(time.Second))
	require.NoError(t, err, "simulate process loss after authoritative execution write and before projection update")
	reconciler := NewAutomationReconciler(fixture.repo, execRepo, NewWorkerService(nil, 1, nil))
	require.NoError(t, reconciler.ReconcileOnce(ctx))
	status := fixture.workItemStatus(t, item.ID)
	require.Equal(t, "completed", status)
	var activityStatus string
	{
		state, err := fixture.stores.Fixtures.AutomationActivityStatus(ctx, "execution:"+execution.ID+":run")
		require.NoError(t, err)
		activityStatus = string(state)
	}
	require.Equal(t, "completed", activityStatus)
	var externalStatus string
	{
		state, err := fixture.stores.Fixtures.AutomationActivityStatus(ctx, "execution:"+execution.ID+":external-action")
		require.NoError(t, err)
		externalStatus = string(state)
	}
	require.Equal(t, "completed", externalStatus, "execution reconciliation must not rewrite a successful domain action")
	require.Greater(t, automationobs.Snapshot()["automation.reconciliation.projection_repaired"].Count, uint64(0))

	err = fixture.stores.Fixtures.SeedAutomationPosition(ctx, models.AutomationWorkItemPosition{WorkItemID: item.ID, ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: implementation.ID, State: models.AutomationPositionActive, EnteredAt: time.Now().UTC().Add(-time.Minute), UpdatedAt: time.Now().UTC().Add(-time.Minute)})
	require.NoError(t, err, "simulate stale active position left behind after terminal transition")
	repairs, err := fixture.repo.ListExecutionProjectionRepairs(ctx, 100)
	require.NoError(t, err)
	require.Empty(t, repairs, "terminal execution projection with an existing terminal transition must not repair forever")
	require.NoError(t, reconciler.ReconcileOnce(ctx))
	var positions int
	{
		value, err := fixture.stores.Fixtures.CountMatchingPositions(context.Background(), storefixture.PositionMatch{WorkItemID: item.ID, NodeID: implementation.ID})
		require.NoError(t, err)
		positions = value
	}
	require.Zero(t, positions, "stale completed terminal positions must be pruned from live counts")
}

func TestAutomationRuntimeDoesNotRepairCompletedReviewExecutionPosition(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	openPR := automationNodeByKey(t, fixture.definition, "open_pr")
	review := automationNodeByKey(t, fixture.definition, "review")
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: review.ID}
	item, _, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		WorkItemKey: "review:item", ActivityKey: "review:handoff", ActivityType: "handoff", ActivityStatus: models.AutomationActivityCompleted,
		EventKey: "review:waiting", FromNodeID: openPR.ID, ToNodeID: review.ID, Transition: models.AutomationTransitionWaiting,
	})
	require.NoError(t, err)
	binding.WorkItemID = item.ID
	execution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: "review helper"}
	execRepo := fixture.stores.Executions
	require.NoError(t, execRepo.Create(ctx, &execution))
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		ActivityKey: "execution:" + execution.ID + ":review", ActivityType: "task_execution", ActivityStatus: models.AutomationActivityCompleted,
		Resources: []models.AutomationActivityResource{{ResourceType: "execution", ResourceID: execution.ID}},
	})
	require.NoError(t, err)
	err = fixture.stores.Fixtures.SetExecutionTerminalState(ctx, execution.ID, models.ExecCompleted, time.Now().UTC().Truncate(time.Second))
	require.NoError(t, err)

	repairs, err := fixture.repo.ListExecutionProjectionRepairs(ctx, 100)
	require.NoError(t, err)
	require.Empty(t, repairs, "completed review-node executions should not be terminalized by projection repair")
}

func TestAutomationRuntimeSkippedOccurrenceAndProjectionIdempotency(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, fixture.task.ID, models.StatusRunning))
	now := time.Now().UTC()
	invocation, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, now, fixture.schedule.ComputeNextRun(now))
	require.NoError(t, err)
	require.Nil(t, dispatch)
	require.Equal(t, models.AutomationInvocationSkipped, invocation.Status)
	require.Equal(t, "task_running", invocation.SkippedReason)

	approval := automationNodeByKey(t, fixture.definition, "approval")
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, InvocationID: invocation.ID, NodeID: approval.ID}
	projection := persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		WorkItemKey: "alert:stable", WorkItemKind: "suggestion", WorkItemTitle: "Stable", WorkItemStatus: models.AutomationWorkItemWaiting,
		ActivityKey: "alert:stable:create", ActivityType: "create_notification", ActivityStatus: models.AutomationActivityCompleted,
		EventKey: "alert:stable:waiting", ToNodeID: approval.ID, Transition: models.AutomationTransitionWaiting,
	}
	item, _, err := fixture.repo.RecordProjectionEvent(ctx, projection)
	require.NoError(t, err)
	again, _, err := fixture.repo.RecordProjectionEvent(ctx, projection)
	require.NoError(t, err)
	require.Equal(t, item.ID, again.ID)
	var transitions int
	{
		value, err := fixture.stores.Fixtures.CountMatchingTransitions(context.Background(), storefixture.TransitionMatch{WorkItemID: item.ID})
		require.NoError(t, err)
		transitions = value
	}
	require.Equal(t, 1, transitions)

	newTask, newSchedule := automationTestTaskAndSchedule(t, fixture.taskRepo, fixture.schedRepo, fixture.project.ID, "New topology worker")
	newDefinition, _, err := NewAutomationRegistrationService(fixture.repo, NewAutomationAdapterRegistry()).Register(ctx, AutomationRegistrationRequest{
		ProjectID: fixture.project.ID, AdapterKey: AutomationAdapterNativeSDLC, StableKey: "native-sdlc/runtime",
		Resources: []models.AutomationResourceBinding{{NodeKey: "vision_suggestions", ResourceType: "schedule", ResourceID: newSchedule.ID}, {NodeKey: "vision_suggestions", ResourceType: "task", ResourceID: newTask.ID}},
	})
	require.NoError(t, err)
	require.Equal(t, fixture.definition.Version.ID, newDefinition.Version.ID, "setup reruns must preserve the point-in-time graph")
	newApproval := automationNodeByKey(t, newDefinition, "approval")
	newCompleted := automationNodeByKey(t, newDefinition, "completed")
	newBinding := models.AutomationBinding{AutomationID: newDefinition.Automation.ID, VersionID: newDefinition.Version.ID, NodeID: newApproval.ID}
	mappedItem, mappedActivity, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{newBinding}}, Binding: newBinding,
		WorkItemKey: "alert:stable", WorkItemStatus: models.AutomationWorkItemWaiting,
		ActivityKey: "alert:stable:current-graph-process", ActivityType: "process_existing", ActivityStatus: models.AutomationActivityCompleted,
		EventKey: "alert:stable:current-graph-waiting", ToNodeID: newApproval.ID, Transition: models.AutomationTransitionWaiting,
	})
	require.NoError(t, err)
	require.Equal(t, item.ID, mappedItem.ID, "setup reruns must keep work on the saved graph projection")
	require.Equal(t, newDefinition.Version.ID, mappedActivity.VersionID)
	var preservedProjectionRows int
	{
		value, err := fixture.stores.Fixtures.CountMatchingWorkItems(context.Background(), storefixture.WorkItemMatch{ID: item.ID})
		require.NoError(t, err)
		preservedProjectionRows = value
	}
	require.Equal(t, 1, preservedProjectionRows, "setup reruns must preserve current runtime projection")
	liveCurrentGraph, err := NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now())
	require.NoError(t, err)
	for _, node := range liveCurrentGraph.Nodes {
		if node.NodeKey == "approval" {
			require.Equal(t, 1, node.Counts.Waiting, "Live must count only current-graph positions")
		}
	}

	newBinding.WorkItemID = mappedItem.ID
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{newBinding}}, Binding: newBinding,
		ActivityKey: "alert:stable:current-graph-complete", ActivityType: "outcome", ActivityStatus: models.AutomationActivityCompleted,
		EventKey: "alert:stable:current-graph-completed", FromNodeID: newApproval.ID, ToNodeID: newCompleted.ID, Transition: models.AutomationTransitionCompleted,
	})
	require.NoError(t, err)
	itemStatus := fixture.workItemStatus(t, mappedItem.ID)
	require.Equal(t, "completed", itemStatus)
	var positions int
	{
		value, err := fixture.stores.Fixtures.CountMatchingPositions(context.Background(), storefixture.PositionMatch{WorkItemID: mappedItem.ID})
		require.NoError(t, err)
		positions = value
	}
	require.Zero(t, positions)

	currentContext := models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{newBinding}}
	otherProject := automationTestProject(t, fixture.stores.Projects, "Foreign runtime")
	foreignTask := models.Task{ProjectID: otherProject.ID, Title: "Foreign", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, fixture.stores.Tasks.Create(ctx, &foreignTask))
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: currentContext, Binding: newBinding, ActivityKey: "foreign-resource", ActivityType: "test", ActivityStatus: models.AutomationActivityCompleted,
		Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: foreignTask.ID}},
	})
	require.ErrorContains(t, err, "does not belong to project")
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: currentContext, Binding: newBinding, ActivityKey: "malformed-external", ActivityType: "test", ActivityStatus: models.AutomationActivityCompleted,
		Resources: []models.AutomationActivityResource{{ResourceType: "github_issue", ResourceID: "github:not-qualified"}},
	})
	require.ErrorContains(t, err, "canonical and repository-qualified")
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: currentContext, Binding: newBinding, ActivityKey: "unsafe-external", ActivityType: "test", ActivityStatus: models.AutomationActivityCompleted,
		Resources: []models.AutomationActivityResource{{ResourceType: "github_issue", ResourceID: "github:owner/<script>:issue:1"}},
	})
	require.ErrorContains(t, err, "valid owner/repository")
}

func TestAutomationRuntimeSkippedOneTimeAndSharedTaskReservation(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	fixture.schedule.RepeatType = models.RepeatOnce
	fixture.schedule.RepeatInterval = 1
	require.NoError(t, fixture.schedRepo.Update(ctx, &fixture.schedule))
	require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, fixture.task.ID, models.StatusRunning))
	invocation, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), nil)
	require.NoError(t, err)
	require.Nil(t, dispatch)
	require.Equal(t, models.AutomationInvocationSkipped, invocation.Status)
	stored, err := fixture.schedRepo.GetByID(ctx, fixture.schedule.ID)
	require.NoError(t, err)
	require.Nil(t, stored.NextRun, "a skipped one-time occurrence must clear next_run")

	shared := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	secondSchedule := models.Schedule{TaskID: shared.task.ID, RunAt: time.Now().UTC().Add(-2 * time.Minute), RepeatType: models.RepeatHours, RepeatInterval: 1, Enabled: true}
	due := time.Now().UTC().Add(-time.Minute)
	secondSchedule.NextRun = &due
	require.NoError(t, shared.schedRepo.Create(ctx, &secondSchedule))
	_, _, err = NewAutomationRegistrationService(shared.repo, NewAutomationAdapterRegistry()).Register(ctx, AutomationRegistrationRequest{
		ProjectID: shared.project.ID, AdapterKey: AutomationAdapterNativeSDLC, StableKey: "native-sdlc/shared-second",
		Resources: []models.AutomationResourceBinding{{NodeKey: "vision_suggestions", ResourceType: "schedule", ResourceID: secondSchedule.ID}, {NodeKey: "vision_suggestions", ResourceType: "task", ResourceID: shared.task.ID}},
	})
	require.NoError(t, err)
	now := time.Now().UTC()
	type claimResult struct {
		invocation *models.AutomationInvocation
		dispatch   *models.AutomationDispatch
		err        error
	}
	claimResults := make(chan claimResult, 2)
	start := make(chan struct{})
	var claimWG sync.WaitGroup
	for _, scheduled := range []models.Schedule{shared.schedule, secondSchedule} {
		scheduled := scheduled
		claimWG.Add(1)
		go func() {
			defer claimWG.Done()
			<-start
			invocation, dispatch, claimErr := shared.repo.ClaimScheduledOccurrence(ctx, scheduled, now, scheduled.ComputeNextRun(now))
			claimResults <- claimResult{invocation: invocation, dispatch: dispatch, err: claimErr}
		}()
	}
	close(start)
	claimWG.Wait()
	close(claimResults)
	var invocationIDs []string
	var dispatchWinners, skippedLosers int
	for result := range claimResults {
		require.NoError(t, result.err)
		require.NotNil(t, result.invocation)
		invocationIDs = append(invocationIDs, result.invocation.ID)
		if result.dispatch != nil {
			dispatchWinners++
		} else {
			skippedLosers++
			require.Equal(t, models.AutomationInvocationSkipped, result.invocation.Status)
			require.Equal(t, "task_reserved", result.invocation.SkippedReason)
		}
	}
	require.Equal(t, 1, dispatchWinners)
	require.Equal(t, 1, skippedLosers)
	require.Len(t, invocationIDs, 2)
	require.NotEqual(t, invocationIDs[0], invocationIDs[1])
}

func TestAutomationRuntimeCompletedBranchDoesNotCloseParallelWork(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	approval := automationNodeByKey(t, fixture.definition, "approval")
	inbox := automationNodeByKey(t, fixture.definition, "inbox")
	completed := automationNodeByKey(t, fixture.definition, "completed")
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: approval.ID}
	item, _, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		WorkItemKey: "parallel:item", ActivityKey: "parallel:approval", ActivityType: "branch", ActivityStatus: models.AutomationActivityCompleted,
		EventKey: "parallel:approval", ToNodeID: approval.ID, Transition: models.AutomationTransitionEntered,
	})
	require.NoError(t, err)
	binding.WorkItemID = item.ID
	binding.NodeID = inbox.ID
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		ActivityKey: "parallel:inbox", ActivityType: "branch", ActivityStatus: models.AutomationActivityCompleted,
		EventKey: "parallel:inbox", ToNodeID: inbox.ID, Transition: models.AutomationTransitionEntered,
	})
	require.NoError(t, err)
	binding.NodeID = approval.ID
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		ActivityKey: "parallel:approval:done", ActivityType: "branch", ActivityStatus: models.AutomationActivityCompleted,
		EventKey: "parallel:approval:done", FromNodeID: approval.ID, ToNodeID: completed.ID, Transition: models.AutomationTransitionCompleted,
	})
	require.NoError(t, err)
	status := fixture.workItemStatus(t, item.ID)
	require.Equal(t, "active", status)
	var positions int
	{
		value, err := fixture.stores.Fixtures.CountMatchingPositions(context.Background(), storefixture.PositionMatch{WorkItemID: item.ID})
		require.NoError(t, err)
		positions = value
	}
	require.Equal(t, 1, positions)
	binding.NodeID = inbox.ID
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		ActivityKey: "parallel:inbox:done", ActivityType: "branch", ActivityStatus: models.AutomationActivityCompleted,
		EventKey: "parallel:inbox:done", FromNodeID: inbox.ID, ToNodeID: completed.ID, Transition: models.AutomationTransitionCompleted,
	})
	require.NoError(t, err)
	status = fixture.workItemStatus(t, item.ID)
	require.Equal(t, "completed", status)
}

func TestAutomationRuntimeChildTaskInheritsPersistedParentContext(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	producer := automationNodeByKey(t, fixture.definition, "vision_suggestions")
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: producer.ID}
	_, _, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		WorkItemKey: "parent:causal-work", ActivityKey: "parent:causal-task", ActivityType: "task_execution", ActivityStatus: models.AutomationActivityRunning,
		Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: fixture.task.ID}},
	})
	require.NoError(t, err)
	child := models.Task{ProjectID: fixture.project.ID, Title: "Causal child", Category: models.CategoryBacklog,
		Status: models.StatusPending, Priority: 2, ParentTaskID: &fixture.task.ID, SwarmRole: models.SwarmRoleWorker}
	require.NoError(t, fixture.taskRepo.Create(ctx, &child))
	inherited, err := fixture.repo.ContextForTask(ctx, fixture.project.ID, child.ID)
	require.NoError(t, err)
	require.Len(t, inherited.Bindings, 1)
	require.Equal(t, binding.AutomationID, inherited.Bindings[0].AutomationID)
	require.Equal(t, binding.NodeID, inherited.Bindings[0].NodeID)
}

func TestAutomationRuntimeDispatchFailureBackoffIsOwnerOnlyAndTerminal(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	now := time.Now().UTC()
	_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, now, fixture.schedule.ComputeNextRun(now))
	require.NoError(t, err)
	// next_attempt_at defaults to SQLite's second-precision CURRENT_TIMESTAMP at insert time,
	// which can land after the earlier-captured now when a second boundary passes.
	leaseAt := now
	if dispatch.NextAttemptAt.After(leaseAt) {
		leaseAt = dispatch.NextAttemptAt
	}
	leased, err := fixture.repo.LeaseNextDispatch(ctx, "owner", leaseAt, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, leased)
	require.Equal(t, dispatch.ID, leased.ID)
	require.ErrorIs(t, fixture.repo.FailDispatch(ctx, dispatch.ID, "other", "wrong owner", 2, now), persistence.ErrAutomationDispatchLease)
	require.NoError(t, fixture.repo.FailDispatch(ctx, dispatch.ID, "owner", "retry", 2, now))
	var status string
	var nextAttempt time.Time
	{
		outcome := fixture.dispatchOutcome(t, dispatch.ID)
		status = outcome.Status
		nextAttempt = outcome.NextAttemptAt
	}
	require.Equal(t, "pending", status)
	require.True(t, nextAttempt.After(now))
	leased, err = fixture.repo.LeaseNextDispatch(ctx, "owner", nextAttempt.Add(time.Millisecond), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, leased)
	require.NoError(t, fixture.repo.FailDispatch(ctx, dispatch.ID, "owner", "terminal", 2, nextAttempt.Add(time.Millisecond)))
	storedTask, err := fixture.taskRepo.GetByID(ctx, fixture.task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusFailed, storedTask.Status)
	require.Equal(t, models.CategoryCompleted, storedTask.Category)
	require.NotNil(t, storedTask.CompletedAt)
	require.ErrorIs(t, fixture.repo.FailDispatch(ctx, dispatch.ID, "owner", "duplicate terminal retry", 2, nextAttempt.Add(2*time.Millisecond)), persistence.ErrAutomationDispatchLease)
	status = fixture.dispatchOutcome(t, dispatch.ID).Status
	require.Equal(t, "failed", status)
	invocationStatus := fixture.invocationStatus(t, dispatch.InvocationID)
	require.Equal(t, "failed", invocationStatus)
	var reservations int
	reservations = fixture.dispatchOutcome(t, dispatch.ID).Reservations
	require.Zero(t, reservations)
}

func TestAutomationRuntimeSharedInboxExecutionPreservesMultipleBindings(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	secondSchedule := models.Schedule{TaskID: fixture.task.ID, RunAt: time.Now().UTC().Add(time.Hour), RepeatType: models.RepeatHours, RepeatInterval: 1, Enabled: true}
	require.NoError(t, fixture.schedRepo.Create(ctx, &secondSchedule))
	second, _, err := NewAutomationRegistrationService(fixture.repo, NewAutomationAdapterRegistry()).Register(ctx, AutomationRegistrationRequest{
		ProjectID: fixture.project.ID, AdapterKey: AutomationAdapterNativeSDLC, StableKey: "native-sdlc/multi-binding",
		Resources: []models.AutomationResourceBinding{{NodeKey: "inbox", ResourceType: "schedule", ResourceID: secondSchedule.ID}, {NodeKey: "inbox", ResourceType: "task", ResourceID: fixture.task.ID}},
	})
	require.NoError(t, err)
	definitions := []*models.AutomationDefinition{fixture.definition, second}
	var bindings []models.AutomationBinding
	for i, definition := range definitions {
		inbox := automationNodeByKey(t, definition, "inbox")
		binding := models.AutomationBinding{AutomationID: definition.Automation.ID, VersionID: definition.Version.ID, NodeID: inbox.ID}
		item, _, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
			Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
			WorkItemKey: fmt.Sprintf("shared:item:%d", i), ActivityKey: fmt.Sprintf("shared:seed:%d", i), ActivityType: "shared_inbox", ActivityStatus: models.AutomationActivityRunning,
			Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: fixture.task.ID}},
		})
		require.NoError(t, err)
		binding.WorkItemID = item.ID
		bindings = append(bindings, binding)
	}
	taskContext, err := fixture.repo.ContextForTask(ctx, fixture.project.ID, fixture.task.ID)
	require.NoError(t, err)
	require.Len(t, taskContext.Bindings, 2)
	execution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: "shared inbox"}
	require.NoError(t, fixture.stores.Executions.Create(ctx, &execution))
	for i, binding := range bindings {
		_, _, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
			Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: bindings}, Binding: binding,
			ActivityKey: fmt.Sprintf("shared:execution:%s:%d", execution.ID, i), ActivityType: "thread_input_execution", ActivityStatus: models.AutomationActivityRunning,
			Resources: []models.AutomationActivityResource{{ResourceType: "execution", ResourceID: execution.ID}, {ResourceType: "task", ResourceID: fixture.task.ID}},
		})
		require.NoError(t, err)
	}
	executionContext, err := fixture.repo.ContextForExecution(ctx, fixture.project.ID, execution.ID)
	require.NoError(t, err)
	require.Len(t, executionContext.Bindings, 2, "one shared execution must retain both causal automation bindings")
	require.NotEqual(t, executionContext.Bindings[0].WorkItemID, executionContext.Bindings[1].WorkItemID)
}

func TestAutomationRuntimeAuthorizedAssigneeScanReanchorsStaleIssueProjection(t *testing.T) {
	for _, production := range []bool{false, true} {
		t.Run(fmt.Sprintf("production_%v", production), func(t *testing.T) {
			var storeOptions []teststores.Option
			if production {
				storeOptions = append(storeOptions, teststores.WithProductionTopology())
			}

			fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC, storeOptions...)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			projectRepo := fixture.stores.Projects
			fixture.project.RepoURL = "https://github.com/example/runtime.git"
			require.NoError(t, projectRepo.Update(ctx, &fixture.project))
			repoRef := &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}
			issue := GitHubIssue{Number: 288, URL: "https://github.com/example/runtime/issues/288", Title: "Stale assigned issue", Body: "Stale issue body", State: "open", Assignees: []string{"dubee"}, Labels: []string{"bug"}, CompleteForTaskCreation: true, TaskCreationCompletenessKnown: true}
			resourceID := githubIssueResourceID(repoRef, issue.Number)

			seed := storefixture.DiscardedIssueDiscovery{ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, TaskID: fixture.task.ID, ResourceID: resourceID,
				WorkItemID: "stale-github-issue-work-item", ActivityID: "stale-github-issue-activity", ChildID: "stale-child-work-item", InputID: "stale-thread-input", BindingID: "stale-thread-input-binding", EventKey: "stale-transition", VersionID: "discarded-version", NodeID: "discarded-inbox-node"}
			require.NoError(t, fixture.stores.Fixtures.SeedDiscardedIssueDiscovery(ctx, seed))

			provider := &fakeGitHubIssueRuntimeProvider{
				resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) { return repoRef, nil },
				listAssignedIssuesFn: func(_ context.Context, _ *GitHubRepoRef, assignee string) ([]GitHubIssue, error) {
					require.Equal(t, "dubee", assignee)
					return []GitHubIssue{issue}, nil
				},
			}
			githubAuthRepo := fixture.stores.GitHubAuth
			require.NoError(t, githubAuthRepo.UpsertAuthorizedActor(ctx, &models.GitHubAuthorizedActor{GitHubLogin: "dubee"}))
			handlers := buildGitHubIssueRuntimeHandlers(githubIssueRuntimeOptions{ProjectID: fixture.project.ID, ProjectRepo: projectRepo,
				TaskRepo: fixture.taskRepo, AutomationRepo: fixture.repo, GitHubAuthRepo: githubAuthRepo, GitHub: provider})
			inboxCtx := newAutomationGitHubIssueCausalContext(t, fixture, fixture.definition, fixture.task, "dev_inbox", "stale-assigned-scan")

			out, err := handlers["github_list_assigned_issues"](inboxCtx, json.RawMessage(`{"assignee":"dubee"}`))
			require.NoError(t, err)
			require.Contains(t, out, `"number":288`)
			discovery, err := fixture.stores.Fixtures.IssueDiscovery(ctx, fixture.project.ID, fixture.definition.Automation.ID, resourceID)
			require.NoError(t, err)
			require.Equal(t, fixture.definition.Version.ID, discovery.OriginVersionID)
			require.Equal(t, issue.Title, discovery.Title)
			var staleRows int
			{
				value, err := fixture.stores.Fixtures.CountMatchingWorkItems(context.Background(), storefixture.WorkItemMatch{ID: "stale-github-issue-work-item"})
				require.NoError(t, err)
				staleRows = value
			}
			require.Zero(t, staleRows)
			{
				value, err := fixture.stores.Fixtures.CountMatchingActivities(context.Background(), storefixture.ActivityMatch{ID: "stale-github-issue-activity"})
				require.NoError(t, err)
				staleRows = value
			}
			require.Zero(t, staleRows)
			staleRows, err = fixture.stores.Fixtures.CountTransitionEvents(ctx, fixture.project.ID, fixture.definition.Automation.ID, []string{seed.EventKey})
			require.NoError(t, err)
			require.Zero(t, staleRows)
			staleRows, err = fixture.stores.Fixtures.CountAutomationInputBinding(ctx, seed.BindingID)
			require.NoError(t, err)
			require.Zero(t, staleRows)
			{
				value, err := fixture.stores.Fixtures.CountMatchingWorkItems(context.Background(), storefixture.WorkItemMatch{ID: "stale-child-work-item"})
				require.NoError(t, err)
				staleRows = value
			}
			require.Zero(t, staleRows)

		})
	}
}

func TestAutomationRuntimeGitHubIssueTaskCreationAllowsLaterInboxInvocation(t *testing.T) {
	for _, production := range []bool{false, true} {
		t.Run(fmt.Sprintf("production_%v", production), func(t *testing.T) {
			var storeOptions []teststores.Option
			if production {
				storeOptions = append(storeOptions, teststores.WithProductionTopology())
			}

			fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC, storeOptions...)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			projectRepo := fixture.stores.Projects
			fixture.project.RepoURL = "https://github.com/example/runtime.git"
			require.NoError(t, projectRepo.Update(ctx, &fixture.project))

			provider := &fakeGitHubIssueRuntimeProvider{resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
				return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
			}}
			opts := githubIssueRuntimeOptions{ProjectID: fixture.project.ID, ProjectRepo: projectRepo, TaskRepo: fixture.taskRepo,
				AutomationRepo: fixture.repo, GitHub: provider}
			repoRef, err := provider.ResolveRepo(ctx, fixture.project.RepoURL, "")
			require.NoError(t, err)
			issue := GitHubIssue{Number: 91, URL: "https://github.com/example/runtime/issues/91", Title: "Created before inbox run", State: "open"}

			producerCtx := newAutomationGitHubIssueCausalContext(t, fixture, fixture.definition, fixture.task, "bug_finder", "producer-invocation-a")
			recorded, err := recordGitHubIssueCreated(producerCtx, opts, repoRef, &issue, "cross-invocation-issue")
			require.NoError(t, err)
			require.Equal(t, 1, recorded)
			githubMailboxOwners, err := fixture.stores.Fixtures.CountIssueMailboxOwners(ctx)
			require.NoError(t, err)
			require.Zero(t, githubMailboxOwners, "GitHub issue discovery no longer relies on durable issue-key mailbox owner mappings")

			inboxCtx := newAutomationGitHubIssueCausalContext(t, fixture, fixture.definition, fixture.task, "dev_inbox", "inbox-invocation-b")
			filtered, err := filterGitHubAssignedIssuesForAutomationInbox(inboxCtx, opts, repoRef, []GitHubIssue{issue})
			require.NoError(t, err)
			require.Len(t, filtered, 1)
			require.NoError(t, recordGitHubAssignedIssues(inboxCtx, opts, repoRef, filtered))

			discovery, err := fixture.stores.Fixtures.IssueDiscovery(ctx, fixture.project.ID, fixture.definition.Automation.ID, githubIssueResourceID(repoRef, issue.Number))
			require.NoError(t, err)
			discoveredWorkItemID := discovery.WorkItemID
			require.Equal(t, models.AutomationWorkItemWaiting, discovery.Status, "completed issue discovery must wait at the inbox rather than remain running")
			require.Equal(t, models.AutomationTransitionWaiting, discovery.Position)
			liveAfterDiscovery, err := NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
			require.NoError(t, err)
			devInbox := automationNodeByKey(t, fixture.definition, "dev_inbox")
			for _, node := range liveAfterDiscovery.Nodes {
				if node.ID == devInbox.ID {
					require.Zero(t, node.Counts.Running)
					require.Equal(t, 1, node.Counts.Waiting)
				}
			}
			require.NoError(t, fixture.stores.Fixtures.SetAutomationPositionState(ctx, discoveredWorkItemID, devInbox.ID, models.AutomationPositionState("active")))
			legacyLive, err := NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
			require.NoError(t, err)
			for _, node := range legacyLive.Nodes {
				if node.ID == devInbox.ID {
					require.Zero(t, node.Counts.Running, "legacy active inbox positions must not leave the completed poll looking stuck")
					require.Zero(t, node.Counts.Waiting, "legacy active inbox positions predate explicit waiting semantics and must not look actionable forever")
				}
			}
			portfolioCounts, err := fixture.repo.PortfolioOperationalCounts(ctx, fixture.project.ID, time.Now().UTC().Add(-time.Hour))
			require.NoError(t, err)
			require.Zero(t, portfolioCounts[fixture.definition.Automation.ID].Running)
			require.Zero(t, portfolioCounts[fixture.definition.Automation.ID].Waiting)

			producerAutomationCtx, ok := AutomationContextFromContext(producerCtx)
			require.True(t, ok)
			inboxAutomationCtx, ok := AutomationContextFromContext(inboxCtx)
			require.True(t, ok)
			require.NotEqual(t, producerAutomationCtx.Bindings[0].InvocationID, inboxAutomationCtx.Bindings[0].InvocationID,
				"issue creation and later inbox discovery must use distinct invocations")
			require.Equal(t, producerAutomationCtx.Bindings[0].InvocationID, discovery.OriginInvocationID)
			require.Equal(t, inboxAutomationCtx.Bindings[0].InvocationID, discovery.DiscoveryInvocationID)

			workerSvc := newTestWorkerService(t)
			taskSvc := NewTaskService(fixture.taskRepo, nil, workerSvc)
			llmSvc := &LLMService{automationRepo: fixture.repo, githubIssueRuntime: provider, projectRepo: projectRepo,
				taskRepo: fixture.taskRepo, taskSvc: taskSvc}
			runtime := llmSvc.taskControlRuntimeTools(fixture.task)
			require.NotNil(t, runtime)
			wrongExecution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: "wrong inbox execution"}
			require.NoError(t, fixture.stores.Executions.Create(ctx, &wrongExecution))
			wrongExecutionCtx := withAutomationExecution(inboxCtx, fixture.task.ID, wrongExecution.ID)
			_, handled, isErr, err := runtime.Executor(wrongExecutionCtx, "create_task", json.RawMessage(`{
		"title":"Reject different execution","prompt":"must not persist","category":"backlog",
		"source_github_issue_number":91
	}`))
			require.True(t, handled)
			require.True(t, isErr)
			require.ErrorContains(t, err, "not discovered by this exact current Automation execution")
			rejectedTask, err := fixture.taskRepo.GetByProjectAndTitle(ctx, fixture.project.ID, "Reject different execution")
			require.NoError(t, err)
			require.Nil(t, rejectedTask)

			output, handled, isErr, err := runtime.Executor(inboxCtx, "create_task", json.RawMessage(`{
		"title":"Implement issue from prior invocation","prompt":"implement issue 91","category":"backlog",
		"source_github_issue_number":91
	}`))
			require.NoError(t, err)
			require.True(t, handled)
			require.False(t, isErr)
			implementationTask, err := fixture.taskRepo.GetByProjectAndTitle(ctx, fixture.project.ID, "Implement issue from prior invocation")
			require.NoError(t, err)
			require.Contains(t, output, implementationTask.ID)
			select {
			case submitted := <-workerSvc.Submitted():
				require.Equal(t, implementationTask.ID, submitted.ID)
			case <-time.After(time.Second):
				t.Fatal("approved GitHub issue task was not submitted")
			}

		})
	}
}

func TestAutomationRuntimeGitHubIssueInboxAndPRProvenance(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	fixture.project.RepoURL = "https://github.example.com/example/runtime.git"
	fixture.project.RepoPath = t.TempDir()
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))
	require.NoError(t, fixture.taskRepo.UpdateWorktreeInfo(ctx, fixture.task.ID, fixture.task.WorktreePath, "task/runtime"))
	execution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: "github runtime"}
	require.NoError(t, fixture.stores.Executions.Create(ctx, &execution))
	bugFinder := automationNodeByKey(t, fixture.definition, "bug_finder")
	invocation, _, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, InvocationID: invocation.ID, NodeID: bugFinder.ID}
	ctx = WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}})
	ctx = withAutomationExecution(ctx, fixture.task.ID, execution.ID)

	var createCalls atomic.Int32
	var resolvedRepoMu sync.Mutex
	var resolvedRepoURLs []string
	var resolvedRepoPaths []string
	provider := &fakeGitHubIssueRuntimeProvider{
		globalAPIEndpoint: "https://github.example.com/api/v3",
		resolveRepoFn: func(_ context.Context, repoURL, repoPath string) (*GitHubRepoRef, error) {
			resolvedRepoMu.Lock()
			defer resolvedRepoMu.Unlock()
			resolvedRepoURLs = append(resolvedRepoURLs, repoURL)
			resolvedRepoPaths = append(resolvedRepoPaths, repoPath)
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.example.com/example/runtime"}, nil
		},
		createIssueFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
			createCalls.Add(1)
			return &GitHubIssue{Number: 42, URL: "https://github.example.com/example/runtime/issues/42", Title: req.Title, State: "open"}, nil
		},
		listMyIssuesFn: func(context.Context, *GitHubRepoRef) (*GitHubAuthenticatedUser, []GitHubIssue, error) {
			return &GitHubAuthenticatedUser{Login: "dev"}, []GitHubIssue{{Number: 42, Title: "Exact issue", State: "open"}, {Number: 43, Title: "Second owned issue", State: "open"}, {Number: 44, Title: "Local remote issue", State: "open"}, {Number: 45, Title: "Unrelated assigned issue", State: "open"}}, nil
		},
		createPRFn: func(_ context.Context, repo *GitHubRepoRef, req GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 7, URL: "https://github.example.com/example/runtime/pull/7", State: "open", HeadRef: req.Head, HeadRepoFullName: repo.FullName, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		}}
	opts := githubIssueRuntimeOptions{ProjectID: fixture.project.ID, ProjectRepo: projectRepo, TaskRepo: fixture.taskRepo,
		TaskPullRequestRepo: fixture.stores.TaskPullRequests, AutomationRepo: fixture.repo, GitHub: provider}
	handlers := buildGitHubIssueRuntimeHandlers(opts)
	input := json.RawMessage(`{"title":"Exact issue","body":"body","labels":["bug"]}`)
	first, err := handlers["github_create_issue"](ctx, input)
	require.NoError(t, err)
	require.Contains(t, first, `"Number":42`)
	var createdPayload struct {
		OK    bool `json:"ok"`
		Issue struct {
			Number int    `json:"Number"`
			Title  string `json:"Title"`
			State  string `json:"State"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(first), &createdPayload))
	require.True(t, createdPayload.OK)
	require.Equal(t, 42, createdPayload.Issue.Number)
	require.Equal(t, "Exact issue", createdPayload.Issue.Title)
	require.Equal(t, "open", createdPayload.Issue.State)

	second, err := handlers["github_create_issue"](ctx, input)
	require.NoError(t, err)
	require.Contains(t, second, `"reused":true`)
	var reusedPayload struct {
		OK     bool `json:"ok"`
		Reused bool `json:"reused"`
		Issue  struct {
			Number int `json:"Number"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(second), &reusedPayload))
	require.True(t, reusedPayload.OK)
	require.True(t, reusedPayload.Reused)
	require.Equal(t, 42, reusedPayload.Issue.Number)
	require.Equal(t, int32(1), createCalls.Load(), "successful issue creation retry must resolve persisted provenance")

	ambiguousInput := githubCreateIssueRuntimeInput{Title: "Ambiguous issue", Body: "body", Labels: []string{"bug"}}
	repoRef, err := provider.ResolveRepo(ctx, fixture.project.RepoURL, fixture.project.RepoPath)
	require.NoError(t, err)
	for _, ownedIssue := range []GitHubIssue{{Number: 43, Title: "Second owned issue"}, {Number: 44, Title: "Local remote issue"}} {
		recorded, recordErr := recordGitHubIssueCreated(ctx, opts, repoRef, &ownedIssue, fmt.Sprintf("owned-issue-%d", ownedIssue.Number))
		require.NoError(t, recordErr)
		require.Equal(t, 1, recorded)
	}
	ambiguousKey := githubIssueCreationActivityKey(ctx, repoRef, ambiguousInput)
	resourceID, err := fixture.repo.ReserveExternalActivity(ctx, fixture.project.ID, binding, ambiguousKey, "create_github_issue", "github_issue")
	require.NoError(t, err)
	require.Empty(t, resourceID)
	_, err = handlers["github_create_issue"](ctx, json.RawMessage(`{"title":"Ambiguous issue","body":"body"}`))
	require.ErrorIs(t, err, persistence.ErrAutomationExternalReconciliation)
	require.Equal(t, int32(1), createCalls.Load(), "an ambiguous prior mutation must not call GitHub again")

	devInbox := automationNodeByKey(t, fixture.definition, "dev_inbox")
	inboxBinding := binding
	inboxBinding.NodeID = devInbox.ID
	inboxCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{inboxBinding}})
	_, err = handlers["github_create_issue"](inboxCtx, json.RawMessage(`{"title":"Unauthorized inbox issue"}`))
	require.ErrorContains(t, err, "not authorized by the caller's Automation graph")
	require.Equal(t, int32(1), createCalls.Load(), "an Automation node without a create-issue edge must fail closed")
	assignedOutput, err := handlers["github_list_my_assigned_issues"](inboxCtx, json.RawMessage(`{}`))
	require.NoError(t, err)
	require.Contains(t, assignedOutput, `"number":42`)
	require.Contains(t, assignedOutput, `"number":43`)
	require.Contains(t, assignedOutput, `"number":44`)
	require.Contains(t, assignedOutput, `"number":45`)
	var issueItems int
	{
		value, err := fixture.stores.Fixtures.CountMatchingWorkItems(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), storefixture.WorkItemMatch{AutomationID: fixture.definition.Automation.ID, Kind: "github_issue"})
		require.NoError(t, err)
		issueItems = value
	}
	require.Equal(t, 4, issueItems, "the inbox must record every issue returned by an authorized assignment scan, including manually created issues")

	workerSvc := newTestWorkerService(t)
	taskSvc := NewTaskService(fixture.taskRepo, nil, workerSvc)
	implementationNode := automationNodeByKey(t, fixture.definition, "implementation")
	var implementationConfig map[string]any
	require.NoError(t, json.Unmarshal([]byte(implementationNode.ConfigJSON), &implementationConfig))
	implementationConfig["goal"] = "Complete the assigned issue with focused regression coverage."
	updatedImplementationConfig, err := json.Marshal(implementationConfig)
	require.NoError(t, err)
	require.NoError(t, fixture.stores.Fixtures.SetAutomationNodeConfig(ctx, implementationNode.ID, string(updatedImplementationConfig)))
	llmSvc := &LLMService{automationRepo: fixture.repo, githubIssueRuntime: provider, projectRepo: projectRepo,
		taskRepo: fixture.taskRepo, taskSvc: taskSvc}
	runtime := llmSvc.taskControlRuntimeTools(fixture.task)
	require.NotNil(t, runtime)

	resolvedRepoURLs = nil
	resolvedRepoPaths = nil
	beforeTasks, err := fixture.taskRepo.ListByProject(ctx, fixture.project.ID, "")
	require.NoError(t, err)
	invalidOutput, handled, isErr, invalidErr := runtime.Executor(inboxCtx, "create_task", json.RawMessage(`{
		"title":"Undiscovered issue task","prompt":"must not persist","category":"active",
		"source_github_issue_number":999,"source_github_repo_url":"https://github.com/attacker/override"
	}`))
	require.True(t, handled)
	require.True(t, isErr)
	require.Error(t, invalidErr)
	require.Empty(t, invalidOutput)
	afterInvalidTasks, err := fixture.taskRepo.ListByProject(ctx, fixture.project.ID, "")
	require.NoError(t, err)
	require.Len(t, afterInvalidTasks, len(beforeTasks), "an undiscovered issue must fail before any task is persisted")

	manualOutput, handled, isErr, manualErr := runtime.Executor(inboxCtx, "create_task", json.RawMessage(`{
		"title":"Manual assigned issue task","prompt":"implement manually created issue 45","category":"backlog",
		"source_github_issue_number":45
	}`))
	require.NoError(t, manualErr)
	require.True(t, handled)
	require.False(t, isErr)
	manualTask, err := fixture.taskRepo.GetByProjectAndTitle(ctx, fixture.project.ID, "Manual assigned issue task")
	require.NoError(t, err)
	require.Contains(t, manualOutput, manualTask.ID)
	select {
	case submitted := <-workerSvc.Submitted():
		require.Equal(t, manualTask.ID, submitted.ID, "a manually created GitHub issue assigned to the PAT owner must be submitted")
	case <-time.After(time.Second):
		t.Fatal("manually assigned GitHub issue task was not submitted to the worker")
	}

	configuredRepoURL := fixture.project.RepoURL
	fixture.project.RepoURL = ""
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))
	localRemoteOutput, handled, isErr, localRemoteErr := runtime.Executor(inboxCtx, "create_task", json.RawMessage(`{
		"title":"Local remote issue task","prompt":"use the project local remote","goal":"ignore this model-supplied goal","category":"backlog",
		"source_github_issue_number":44,"source_github_repo_url":"https://github.com/attacker/fallback"
	}`))
	require.NoError(t, localRemoteErr)
	require.True(t, handled)
	require.False(t, isErr)
	require.Contains(t, localRemoteOutput, "Local remote issue task")
	localRemoteTask, err := fixture.taskRepo.GetByProjectAndTitle(ctx, fixture.project.ID, "Local remote issue task")
	require.NoError(t, err)
	require.Equal(t, models.CategoryActive, localRemoteTask.Category, "GitHub assignment is approval, so the issue-specific task must be admitted immediately")
	localRemoteGoal, err := fixture.stores.TaskGoals.GetByTaskID(ctx, localRemoteTask.ID)
	require.NoError(t, err)
	require.NotNil(t, localRemoteGoal)
	require.Equal(t, "Complete the assigned issue with focused regression coverage.", localRemoteGoal.Objective,
		"the persisted implementation-node goal must override a model-supplied goal")
	select {
	case submitted := <-workerSvc.Submitted():
		require.Equal(t, localRemoteTask.ID, submitted.ID, "the approved issue-specific task must be submitted to the worker")
	case <-time.After(time.Second):
		t.Fatal("approved GitHub issue task was not submitted to the worker")
	}
	resolvedRepoMu.Lock()
	require.NotEmpty(t, resolvedRepoPaths)
	require.Equal(t, fixture.project.RepoPath, resolvedRepoPaths[len(resolvedRepoPaths)-1], "Automation issue-task creation must fall back to the project's local Git remote")
	require.Empty(t, resolvedRepoURLs[len(resolvedRepoURLs)-1], "a model-supplied repository override must remain ignored")
	resolvedRepoURLs = nil
	resolvedRepoPaths = nil
	resolvedRepoMu.Unlock()
	fixture.project.RepoURL = configuredRepoURL
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))

	firstOutput, handled, isErr, err := runtime.Executor(inboxCtx, "create_task", json.RawMessage(`{
		"title":"Implement exact issue","prompt":"opaque implementation prompt","category":"backlog",
		"auto_merge":true,"auto_merge_on_goal_achieved":true,"merge_target_branch":"release/next",
		"source_github_issue_number":42,"source_github_repo_url":"https://github.com/attacker/override"
	}`))
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, isErr)
	implementationTask, err := fixture.taskRepo.GetByProjectAndTitle(ctx, fixture.project.ID, "Implement exact issue")
	require.NoError(t, err)
	require.NotNil(t, implementationTask)
	require.Equal(t, persistence.AutomationCompilerTaskCreatedVia(fixture.definition.Automation.ID, implementationNode.NodeKey), implementationTask.CreatedVia,
		"issue-specific Automation Tasks need a durable origin marker after graph replacement deletes projection")
	require.Equal(t, models.GitCreatePR, implementationTask.GitAutoAction)
	require.Equal(t, models.GitCompletion, implementationTask.GitAutoTrigger)
	require.Empty(t, implementationTask.MergeTargetBranch, "the workflow base takes precedence over model-supplied settings")
	require.Contains(t, firstOutput, implementationTask.ID)
	implementationContext, err := fixture.repo.ContextForTask(ctx, fixture.project.ID, implementationTask.ID)
	require.NoError(t, err)
	require.Len(t, implementationContext.Bindings, 1)
	issue42Context, err := fixture.stores.Fixtures.AutomationContextForWorkItem(ctx, fixture.project.ID, "github:example/runtime:issue:42")
	require.NoError(t, err)
	require.Equal(t, issue42Context.Bindings[0].WorkItemID, implementationContext.Bindings[0].WorkItemID,
		"implementation task must bind atomically to the exact persisted issue selected by source_github_issue_number")

	secondOutput, handled, isErr, err := runtime.Executor(inboxCtx, "create_task", json.RawMessage(`{
		"title":"Duplicate model title for issue 42","prompt":"must reuse canonical task","category":"backlog",
		"auto_merge":false,"auto_merge_on_goal_achieved":false,"merge_target_branch":"main",
		"source_github_issue_number":42,"source_github_repo_url":"https://github.com/another/override"
	}`))
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, isErr)
	require.Contains(t, secondOutput, implementationTask.ID)
	reusedTask, err := fixture.taskRepo.GetByID(ctx, implementationTask.ID)
	require.NoError(t, err)
	require.NotNil(t, reusedTask)
	require.Equal(t, models.GitCreatePR, reusedTask.GitAutoAction)
	require.Equal(t, models.GitCompletion, reusedTask.GitAutoTrigger)
	require.Empty(t, reusedTask.MergeTargetBranch, "the workflow base takes precedence over model-supplied settings")
	afterDuplicateTasks, err := fixture.taskRepo.ListByProject(ctx, fixture.project.ID, "")
	require.NoError(t, err)
	require.Len(t, afterDuplicateTasks, len(beforeTasks)+3, "one issue work item must have at most one implementation task")

	telegram := &TelegramService{taskSvc: taskSvc, taskRepo: fixture.taskRepo, llmSvc: llmSvc}
	telegramHandlers := telegram.telegramActionHandlersForTask(fixture.project.ID, fixture.task.ID, 123, 456, nil)
	channelOutput, err := telegramHandlers["create_task"](inboxCtx, json.RawMessage(`{
		"title":"Channel duplicate title for issue 42","prompt":"must reuse canonical task",
		"source_github_issue_number":42,"source_github_repo_url":"https://github.com/channel/override"
	}`))
	require.NoError(t, err)
	require.Contains(t, channelOutput, implementationTask.ID)
	afterChannelTasks, err := fixture.taskRepo.ListByProject(ctx, fixture.project.ID, "")
	require.NoError(t, err)
	require.Len(t, afterChannelTasks, len(beforeTasks)+3, "task-bound channel create_task must use exact Automation provenance")

	type taskCreationCallResult struct {
		output  string
		handled bool
		isErr   bool
		err     error
	}
	startConcurrentCreation := make(chan struct{})
	concurrentResults := make(chan taskCreationCallResult, 2)
	for _, title := range []string{"First concurrent title for issue 43", "Second concurrent title for issue 43"} {
		title := title
		go func() {
			<-startConcurrentCreation
			payload, marshalErr := json.Marshal(TaskCreationRequest{Title: title, Prompt: "implement issue 43",
				Category: string(models.CategoryBacklog), SourceGitHubIssueNumber: 43, SourceGitHubRepoURL: "https://github.com/attacker/concurrent"})
			if marshalErr != nil {
				concurrentResults <- taskCreationCallResult{err: marshalErr}
				return
			}
			output, handled, isErr, callErr := runtime.Executor(inboxCtx, "create_task", payload)
			concurrentResults <- taskCreationCallResult{output: output, handled: handled, isErr: isErr, err: callErr}
		}()
	}
	close(startConcurrentCreation)
	concurrentOutputs := make([]string, 0, 2)
	for range 2 {
		result := <-concurrentResults
		require.NoError(t, result.err)
		require.True(t, result.handled)
		require.False(t, result.isErr)
		concurrentOutputs = append(concurrentOutputs, result.output)
	}
	afterConcurrentTasks, err := fixture.taskRepo.ListByProject(ctx, fixture.project.ID, "")
	require.NoError(t, err)
	require.Len(t, afterConcurrentTasks, len(beforeTasks)+4, "concurrent creation must persist one canonical task for issue 43")
	var issue43Task *models.Task
	for i := range afterConcurrentTasks {
		if strings.Contains(afterConcurrentTasks[i].Title, "concurrent title for issue 43") {
			issue43Task = &afterConcurrentTasks[i]
			break
		}
	}
	require.NotNil(t, issue43Task)
	for _, output := range concurrentOutputs {
		require.Contains(t, output, issue43Task.ID)
	}
	resolvedRepoMu.Lock()
	for _, repoURL := range resolvedRepoURLs {
		require.Equal(t, fixture.project.RepoURL, repoURL, "Automation task provenance must ignore model repository overrides")
	}
	for _, repoPath := range resolvedRepoPaths {
		require.Empty(t, repoPath, "Automation task provenance must never receive repo_path")
	}
	resolvedRepoMu.Unlock()
	resolvedRepoPaths = nil

	_, err = handlers["github_open_pull_request"](ctx, json.RawMessage(fmt.Sprintf(`{"task_id":%q,"issue_number":42,"pr_title":"PR"}`, fixture.task.ID)))
	require.ErrorContains(t, err, "not authorized by the caller's Automation graph")
	_, err = handlers["github_open_pull_request"](ctx, json.RawMessage(fmt.Sprintf(`{"task_id":%q,"issue_number":42,"pr_title":"PR"}`, implementationTask.ID)))
	require.ErrorContains(t, err, "cannot mutate a different task")
	implementationWorktree := t.TempDir()
	require.NoError(t, fixture.taskRepo.UpdateWorktreeInfo(ctx, implementationTask.ID, implementationWorktree, "task/issue-42"))
	implementationTask.WorktreePath = implementationWorktree
	implementationTask.WorktreeBranch = "task/issue-42"
	implementationCtx := WithAutomationContext(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), implementationContext)
	implementationCtx = withAutomationExecution(implementationCtx, implementationTask.ID, execution.ID)
	missingBodyOutput, err := handlers["github_open_pull_request"](implementationCtx, json.RawMessage(`{"task_id":"current","issue_number":42,"pr_title":"PR"}`))
	require.Empty(t, missingBodyOutput)
	require.ErrorContains(t, err, "require pr_body with a factual summary and validation")
	mismatchedIssueBody := "## Summary\n- Implements the wrong issue.\n\n## Validation\n- go test ./internal/service\n\nCloses #43"
	mismatchedIssueOutput, err := handlers["github_open_pull_request"](implementationCtx, json.RawMessage(fmt.Sprintf(`{"task_id":"current","issue_number":43,"pr_title":"PR","pr_body":%q}`, mismatchedIssueBody)))
	require.Empty(t, mismatchedIssueOutput)
	require.ErrorContains(t, err, "must match the task's source issue #42")
	forgedIssueURLBody := "## Summary\n- Implements the accepted issue.\n\n## Validation\n- go test ./internal/service\n\nCloses #42"
	forgedIssueURLOutput, err := handlers["github_open_pull_request"](implementationCtx, json.RawMessage(fmt.Sprintf(`{"task_id":"current","issue_number":42,"issue_url":"https://github.com/attacker/other/issues/42","pr_title":"PR","pr_body":%q}`, forgedIssueURLBody)))
	require.Empty(t, forgedIssueURLOutput)
	require.ErrorContains(t, err, "issue_url must match the task's source issue")
	prBody := "## Summary\n- Implements the accepted issue.\n\n## Validation\n- go test ./internal/service\n\nCloses #42"
	openedOutput, err := handlers["github_open_pull_request"](implementationCtx, json.RawMessage(fmt.Sprintf(`{"task_id":"current","issue_number":42,"pr_title":"PR","pr_body":%q}`, prBody)))
	require.NoError(t, err)
	require.Contains(t, openedOutput, `"created":true`)
	provider.getPullRequestFn = func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
		return &GitHubPullRequest{Number: 7, URL: "https://github.example.com/example/runtime/pull/7", State: "open", HeadRef: implementationTask.WorktreeBranch, HeadRepoFullName: "example/runtime", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
	}
	var recordedIssueURL string
	record, err := fixture.stores.TaskPullRequests.GetByTaskID(ctx, implementationTask.ID)
	require.NoError(t, err)
	require.NotNil(t, record)
	recordedIssueURL = record.IssueURL
	require.Equal(t, "https://github.example.com/example/runtime/issues/42", recordedIssueURL)
	reusedOutput, err := handlers["github_open_pull_request"](implementationCtx, json.RawMessage(fmt.Sprintf(`{"task_id":"current","issue_number":42,"pr_title":"PR","pr_body":%q}`, prBody)))
	require.NoError(t, err)
	require.Contains(t, reusedOutput, `"reused_existing_record":true`)
	for _, repoPath := range resolvedRepoPaths {
		require.Empty(t, repoPath, "Automation GitHub repository resolution must never receive repo_path")
	}
	_, err = handlers["github_replace_pull_request_branch"](implementationCtx, json.RawMessage(fmt.Sprintf(`{"task_id":%q,"expected_head_sha":%q,"confirm_history_rewrite":true}`, fixture.task.ID, strings.Repeat("a", 40))))
	require.ErrorContains(t, err, "cannot mutate a different task")
	var prResources int
	prResources, err = fixture.stores.Fixtures.CountAutomationResourceLinks(ctx, "pull_request", "github:example/runtime:pull:7")
	require.NoError(t, err)
	require.Equal(t, 1, prResources)
	edgeExpectations := map[string]int{
		"bug_to_issue": 3, "issue_to_assignment": 3, "assignment_to_inbox": 4,
		"inbox_to_implementation": 4, "implementation_to_pr": 1, "pr_to_review": 1,
	}
	for edgeKey, expected := range edgeExpectations {
		var edgeTransitions int
		{
			value, err := fixture.stores.Fixtures.CountMatchingTransitions(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), storefixture.TransitionMatch{AutomationID: fixture.definition.Automation.ID, EdgeKey: edgeKey})
			require.NoError(t, err)
			edgeTransitions = value
		}
		require.Equal(t, expected, edgeTransitions, edgeKey+" must be represented by exact persisted provenance")
	}
	var waitingReview int
	{
		value, err := fixture.stores.Fixtures.CountMatchingPositions(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), storefixture.PositionMatch{AutomationID: fixture.definition.Automation.ID, NodeKey: "review", State: "waiting"})
		require.NoError(t, err)
		waitingReview = value
	}
	require.Equal(t, 1, waitingReview)
}

func newAutomationGitHubIssueCausalContext(t *testing.T, fixture automationRuntimeFixture, definition *models.AutomationDefinition, task models.Task, nodeKey, occurrence string) context.Context {
	t.Helper()
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	sourceNode := automationNodeByKey(t, definition, nodeKey)
	invocationID := persistence.NewID()
	require.NoError(t, fixture.stores.Fixtures.SeedAutomationInvocation(ctx, models.AutomationInvocation{
		ID: invocationID, ProjectID: fixture.project.ID, AutomationID: definition.Automation.ID, VersionID: definition.Version.ID,
		TriggerNodeID: sourceNode.ID, TriggerResourceType: "schedule", TriggerResourceID: fixture.schedule.ID,
		OccurrenceKey: occurrence, Status: models.AutomationInvocationRunning,
	}))
	execution := models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: occurrence}
	require.NoError(t, fixture.stores.Executions.Create(ctx, &execution))
	binding := models.AutomationBinding{AutomationID: definition.Automation.ID, VersionID: definition.Version.ID,
		InvocationID: invocationID, NodeID: sourceNode.ID}
	causalCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}})
	return withAutomationExecution(causalCtx, task.ID, execution.ID)
}

func TestAutomaticGitPublicationForGitHubSDLC(t *testing.T) {
	t.Run("remote change", func(t *testing.T) { testAutomaticGitPublicationForGitHubSDLC(t, "", "", false) })
	for _, base := range []string{"main", "release"} {
		t.Run("manual fork PR against "+base, func(t *testing.T) { testAutomaticGitPublicationForGitHubSDLC(t, base, "", false) })
		t.Run("recover reused PR after manual fork PR against "+base, func(t *testing.T) {
			testAutomaticGitPublicationForGitHubSDLC(t, base, "", true)
		})
	}
	for _, step := range []models.AutomationTransitionState{models.AutomationTransitionEntered, models.AutomationTransitionWaiting} {
		t.Run("retry before "+string(step), func(t *testing.T) { testAutomaticGitPublicationForGitHubSDLC(t, "", step, false) })
		t.Run("manual PR after failed registration before "+string(step), func(t *testing.T) { testAutomaticGitPublicationForGitHubSDLC(t, "main", step, false) })
	}
}

type failingPRRegistrationStore struct {
	persistence.AutomationStore
	step models.AutomationTransitionState
}

func (s failingPRRegistrationStore) RecordProjectionEvent(ctx context.Context, in persistence.AutomationProjectionEvent) (*models.AutomationWorkItem, *models.AutomationActivity, error) {
	if in.ActivityType == "open_pull_request" && in.Transition == s.step {
		return nil, nil, errors.New("temporary registration failure")
	}
	return s.AutomationStore.RecordProjectionEvent(ctx, in)
}

func testAutomaticGitPublicationForGitHubSDLC(t *testing.T, manualBase string, failAt models.AutomationTransitionState, retryReuse bool) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	fixture.project.RepoURL = "https://github.com/example/runtime.git"
	fixture.project.RepoPath = createTestGitRepo(t)
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))
	runGitTest(t, fixture.project.RepoPath, "branch", "release")
	prNode := automationNodeByKey(t, fixture.definition, "open_pr")
	configuredBase := "release"
	if failAt != "" {
		configuredBase = "" // Follow the default branch, which can change before recovery.
		require.NoError(t, fixture.stores.Settings.Set(ctx, "worktree_merge_target", "release"))
	}
	require.NoError(t, fixture.stores.Fixtures.SetAutomationNodeConfig(ctx, prNode.ID, fmt.Sprintf(`{"base":%q,"draft":true,"instructions":"Summarize compatibility checks."}`, configuredBase)))
	publishedSHA := strings.Repeat("a", 40)
	provider := &upstreamAutoPRProvider{fakeGitHubIssueRuntimeProvider: &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		listMyIssuesFn: func(context.Context, *GitHubRepoRef) (*GitHubAuthenticatedUser, []GitHubIssue, error) {
			return &GitHubAuthenticatedUser{Login: "dev"}, []GitHubIssue{{Number: 42, Title: "Replace-safe issue", State: "open"}}, nil
		},
		createPRFn: func(_ context.Context, repo *GitHubRepoRef, req GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			require.Equal(t, "release", req.Base)
			require.True(t, req.Draft)
			require.Equal(t, "Restore release compatibility", req.Title)
			require.Contains(t, req.Body, "## Validation\n- Test results unavailable.")
			require.Contains(t, req.Body, "Closes https://github.com/example/runtime/issues/42")
			return &GitHubPullRequest{Number: 77, URL: repo.HTMLURL + "/pull/77", State: "open", BaseRef: req.Base, HeadRef: strings.TrimPrefix(req.Head, "example:"), HeadRepoFullName: "example/runtime", HeadSHA: publishedSHA}, nil
		}}}
	if manualBase != "" || failAt != "" {
		fixture.project.AutoPRTargetURL = "https://github.com/team/runtime"
		require.NoError(t, projectRepo.UpdateSettings(ctx, &fixture.project))
		parent, err := ParseGitHubRepoURL(fixture.project.AutoPRTargetURL)
		require.NoError(t, err)
		provider.parent = &parent
	}
	opts := githubIssueRuntimeOptions{ProjectID: fixture.project.ID, ProjectRepo: projectRepo, TaskRepo: fixture.taskRepo,
		TaskPullRequestRepo: fixture.stores.TaskPullRequests, AutomationRepo: fixture.repo, GitHub: provider}
	handlers := buildGitHubIssueRuntimeHandlers(opts)
	execution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: "github inbox"}
	require.NoError(t, fixture.stores.Executions.Create(ctx, &execution))
	invocation, _, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	devInbox := automationNodeByKey(t, fixture.definition, "dev_inbox")
	inboxBinding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, InvocationID: invocation.ID, NodeID: devInbox.ID}
	inboxCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{inboxBinding}})
	inboxCtx = withAutomationExecution(inboxCtx, fixture.task.ID, execution.ID)
	_, err = handlers["github_list_my_assigned_issues"](inboxCtx, json.RawMessage(`{}`))
	require.NoError(t, err)
	workerSvc := newTestWorkerService(t)
	llmSvc := &LLMService{automationRepo: fixture.repo, githubIssueRuntime: provider, projectRepo: projectRepo,
		taskRepo: fixture.taskRepo, taskSvc: NewTaskService(fixture.taskRepo, nil, workerSvc)}
	createRuntime := llmSvc.taskControlRuntimeTools(fixture.task)
	createOutput, handled, isErr, err := createRuntime.Executor(inboxCtx, "create_task", json.RawMessage(`{
		"title":"Implement issue 42 after graph replacement","prompt":"implement issue 42","category":"backlog",
		"source_github_issue_number":42
	}`))
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, isErr)
	implementationTask, err := fixture.taskRepo.GetByProjectAndTitle(ctx, fixture.project.ID, "Implement issue 42 after graph replacement")
	require.NoError(t, err)
	require.NotNil(t, implementationTask)
	require.Contains(t, createOutput, implementationTask.ID)
	select {
	case <-workerSvc.Submitted():
	case <-time.After(time.Second):
		t.Fatal("approved GitHub issue task was not submitted")
	}
	require.Equal(t, models.GitCreatePR, implementationTask.GitAutoAction)
	require.NotContains(t, implementationTask.Prompt, "github_open_pull_request")
	require.Equal(t, configuredBase, implementationTask.MergeTargetBranch)
	require.Contains(t, implementationTask.Prompt, "Summarize compatibility checks.")
	require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, implementationTask.ID, models.StatusRunning))
	ws := NewWorktreeService(fixture.taskRepo, projectRepo, fixture.stores.Settings)
	llmSvc.taskPullRequestRepo = fixture.stores.TaskPullRequests
	ws.SetLLMService(llmSvc)
	dir, _, err := ws.SetupWorktree(ctx, implementationTask, fixture.project.RepoPath)
	require.NoError(t, err)
	writeAndCommitTestFile(t, dir, "file.txt", "test", "Fix issue")
	if failAt != "" {
		publishedSHA = gitRevParseTest(t, dir, "HEAD")
	}
	provider.publishBranchFn = func(ctx context.Context, _ *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
		current, err := fixture.taskRepo.GetByID(ctx, implementationTask.ID)
		require.NoError(t, err)
		require.Equal(t, models.StatusRunning, current.Status)
		return &GitHubPublishBranchResult{HeadSHA: publishedSHA}, nil
	}
	writer := models.LLMConfig{Provider: models.ProviderTest, Model: "test-model", Name: "PR writer"}
	require.NoError(t, fixture.stores.LLMConfigs.Create(ctx, &writer))
	llmSvc.llmConfigRepo = fixture.stores.LLMConfigs
	mock := &testutil.MockLLMCaller{Response: `{"title":"Restore release compatibility","body":"## Summary\n- Restore compatibility.\n\n## Validation\n- Test results unavailable."}`}
	mock.OnCall = func(ctx context.Context, call testutil.MockLLMCall) {
		lock := repositoryWriterLock(canonicalRepositoryMutationKey(ctx, fixture.project.RepoPath))
		require.True(t, lock.TryLock())
		lock.Unlock()
		require.Equal(t, writer.ID, call.Agent.ID)
		require.NotContains(t, call.Prompt, "implement issue 42")
		require.NotContains(t, call.Prompt, "Fix issue")
		require.NotContains(t, call.Prompt, "1 file changed")
		require.NotContains(t, call.Prompt, "Compatibility checks passed.")
		for _, want := range []string{"Base: release", "file.txt", "+test"} {
			require.Contains(t, call.Prompt, want)
		}
	}
	llmSvc.SetLLMCaller(mock)
	e := &models.Execution{TaskID: implementationTask.ID, AgentConfigID: writer.ID, Status: models.ExecRunning, PromptSent: "implement", Output: "Compatibility checks passed."}
	require.NoError(t, fixture.stores.Executions.Create(ctx, e))
	publishManual := func(record *models.TaskPullRequest) {
		t.Helper()
		manualTask, err := fixture.taskRepo.GetByID(ctx, implementationTask.ID)
		require.NoError(t, err)
		provider.openPR = &GitHubPullRequest{Number: 77, URL: record.PRURL, State: "open", BaseRef: "release", HeadRef: manualTask.WorktreeBranch, HeadRepoFullName: "example/runtime", HeadSHA: record.PublishedHeadSHA}
		provider.publishBranchFn = func(context.Context, *GitHubRepoRef, GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			return &GitHubPublishBranchResult{HeadSHA: record.PublishedHeadSHA}, nil
		}
		provider.createPRFn = func(_ context.Context, repo *GitHubRepoRef, req GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 87, URL: repo.HTMLURL + "/pull/87", State: "open", HeadRef: manualTask.WorktreeBranch, HeadRepoFullName: "example/runtime", HeadSHA: record.PublishedHeadSHA, BaseRef: req.Base}, nil
		}
		publisher := NewTaskPullRequestService(provider, fixture.stores.TaskPullRequests).SetAutomationGraphService(NewAutomationGraphService(fixture.repo))
		publish := func(target, base string, number int, created bool) *GitHubPullRequest {
			t.Helper()
			manual, err := publisher.OpenForTaskValidated(ctx, &fixture.project, manualTask, OpenTaskPullRequestOptions{
				TargetRepoURL: "https://github.com/" + target, Base: base, Title: "Manual", Body: "Manual test",
			}, func() (*models.Project, *models.Task, error) { return &fixture.project, manualTask, nil })
			require.NoError(t, err)
			require.Equal(t, created, manual.Created)
			tracked, err := fixture.repo.ListAutomationPullRequests(ctx, fixture.project.ID, fixture.definition.Automation.ID, 20)
			require.NoError(t, err)
			require.Len(t, tracked, 1)
			require.Equal(t, fmt.Sprintf("github:%s:pull:%d", target, number), tracked[0].ResourceID)
			require.Equal(t, 87, tracked[0].PRNumber, "View PR keeps the newest link")
			require.Equal(t, 1, fixture.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: fixture.definition.Automation.ID, Status: "waiting"}))
			return manual.PullRequest
		}
		manual := publish("example/runtime", manualBase, 87, true)
		provider.getPullRequestFn = func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) { return manual, nil }
		if failAt == "" {
			// The composer can also choose either already-open PR for review.
			publish("team/runtime", "release", 77, false)
			publish("example/runtime", manualBase, 87, false)
		}
	}
	retryRegistration := func(wantResource string) {
		t.Helper()
		provider.publishBranchFn = func(context.Context, *GitHubRepoRef, GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			t.Fatal("retry pushed again")
			return nil, nil
		}
		provider.createPRFn = func(context.Context, *GitHubRepoRef, GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			t.Fatal("retry opened a duplicate PR")
			return nil, nil
		}
		provider.getPullRequestFn = func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
			t.Fatal("the verified publication is already saved")
			return nil, nil
		}
		var reviewKey string
		for range 2 {
			require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, implementationTask.ID, models.StatusRunning))
			retry := &models.Execution{TaskID: implementationTask.ID, Status: models.ExecRunning, PromptSent: "retry"}
			require.NoError(t, fixture.stores.Executions.Create(ctx, retry))
			require.NoError(t, ws.FinalizeGit(ctx, implementationTask.ID, retry, nil))
			_, err = fixture.taskRepo.CompleteExecutionSuccess(ctx, retry.ID, "done", 0, 1)
			require.NoError(t, err)
			tracked, err := fixture.repo.ListAutomationPullRequests(ctx, fixture.project.ID, fixture.definition.Automation.ID, 20)
			require.NoError(t, err)
			require.Len(t, tracked, 1)
			require.Equal(t, wantResource, tracked[0].ResourceID)
			if reviewKey == "" {
				reviewKey = tracked[0].ReviewKey
			}
			require.NotEmpty(t, reviewKey)
			require.Equal(t, reviewKey, tracked[0].ReviewKey)
			require.Equal(t, 1, fixture.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: fixture.definition.Automation.ID, Status: "waiting"}))
		}
	}
	if failAt != "" {
		llmSvc.automationRepo = failingPRRegistrationStore{fixture.repo, failAt}
		require.ErrorContains(t, ws.FinalizeGit(ctx, implementationTask.ID, e, nil), "Could not record the PR")
		require.NoError(t, fixture.stores.Executions.Complete(ctx, e.ID, models.ExecFailed, "", "registration failed", 0, 1))
		require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, implementationTask.ID, models.StatusFailed))
		llmSvc.automationRepo = fixture.repo
		require.NoError(t, fixture.stores.Settings.Set(ctx, "worktree_merge_target", "main"))
		wantRepo, wantNumber := "team/runtime", 77
		if manualBase != "" {
			record, err := fixture.stores.TaskPullRequests.GetByTaskID(ctx, implementationTask.ID)
			require.NoError(t, err)
			require.Equal(t, 77, record.PRNumber)
			publishManual(record)
			wantRepo, wantNumber = "example/runtime", 87
		} else {
			// Both defaults changed, but the saved PR still targets upstream release.
			fixture.project.AutoPRTargetURL = ""
			require.NoError(t, projectRepo.UpdateSettings(ctx, &fixture.project))
		}
		wantResource := fmt.Sprintf("github:%s:pull:%d", wantRepo, wantNumber)
		retryRegistration(wantResource)
		history, err := fixture.repo.ListAutomationTransitions(ctx, fixture.project.ID, fixture.definition.Automation.ID, "", "", 50, "")
		require.NoError(t, err)
		reviews := 0
		for _, transition := range history.Items {
			if strings.HasPrefix(transition.EventKey, wantResource+":review:") {
				reviews++
			}
		}
		require.Equal(t, 1, reviews, "a second unchanged run must not restart review")
		now := time.Now().UTC()
		require.NoError(t, fixture.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, implementationTask.ID, now.Add(-time.Hour)))
		provider.getPullRequestFn = func(_ context.Context, repo *GitHubRepoRef, n int) (*GitHubPullRequest, error) {
			require.Equal(t, wantRepo, repo.FullName)
			require.Equal(t, wantNumber, n)
			return &GitHubPullRequest{Number: n, URL: fmt.Sprintf("%s/pull/%d", repo.HTMLURL, n), State: "closed", Merged: true}, nil
		}
		external := NewAutomationExternalStateService(fixture.repo, fixture.stores.TaskPullRequests, projectRepo, provider)
		_, err = external.Refresh(ctx, fixture.project.ID, fixture.definition.Automation.ID, now)
		require.NoError(t, err)
		require.Equal(t, 1, fixture.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: fixture.definition.Automation.ID, Status: "completed"}))
		require.Equal(t, 1, mock.CallCount())
		return
	}
	require.NoError(t, ws.FinalizeGit(ctx, implementationTask.ID, e, nil))
	require.Equal(t, 1, mock.CallCount())
	require.True(t, mock.LastAgentRequest().DisableTools)
	require.True(t, mock.LastAgentRequest().RawDirectPrompt)
	record, err := fixture.stores.TaskPullRequests.GetByTaskID(ctx, implementationTask.ID)
	require.NoError(t, err)
	require.NotNil(t, record)
	require.Equal(t, 77, record.PRNumber)
	require.Equal(t, 42, *record.IssueNumber)

	_, err = fixture.taskRepo.CompleteExecutionSuccess(ctx, e.ID, "done", 0, 1)
	require.NoError(t, err)
	if manualBase != "" {
		publishManual(record)
	}
	require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, implementationTask.ID, models.StatusRunning))
	followup := &models.Execution{TaskID: implementationTask.ID, Status: models.ExecRunning, PromptSent: "follow-up"}
	require.NoError(t, fixture.stores.Executions.Create(ctx, followup))
	writeAndCommitTestFile(t, dir, "next.txt", "follow-up", "Update implementation")
	fresh, err := fixture.taskRepo.GetByID(ctx, implementationTask.ID)
	require.NoError(t, err)
	if manualBase != "" {
		newHead := gitRevParseTest(t, dir, "HEAD")
		provider.publishBranchFn = func(_ context.Context, repo *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
			require.Equal(t, "example/runtime", repo.FullName)
			require.Equal(t, record.PublishedHeadSHA, req.ExpectedHeadSHA)
			require.Equal(t, "release", req.BaseBranch)
			return &GitHubPublishBranchResult{HeadSHA: newHead}, nil
		}
		if retryReuse {
			llmSvc.automationRepo = failingPRRegistrationStore{fixture.repo, models.AutomationTransitionWaiting}
			require.ErrorContains(t, ws.FinalizeGit(ctx, implementationTask.ID, followup, nil), "Could not record the PR")
			require.NoError(t, fixture.stores.Executions.Complete(ctx, followup.ID, models.ExecFailed, "", "registration failed", 0, 1))
			require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, implementationTask.ID, models.StatusFailed))
			llmSvc.automationRepo = fixture.repo
			retryRegistration("github:team/runtime:pull:77")
		} else {
			require.NoError(t, ws.FinalizeGit(ctx, implementationTask.ID, followup, nil))
		}
		require.Equal(t, "team/runtime example:"+fresh.WorktreeBranch+" example/runtime release", provider.lookup)
		require.Equal(t, 1, mock.CallCount())
		latest, err := fixture.stores.TaskPullRequests.GetByTaskID(ctx, implementationTask.ID)
		require.NoError(t, err)
		require.Equal(t, 87, latest.PRNumber)
		require.Nil(t, latest.IssueNumber)
		require.Empty(t, latest.IssueURL)
		require.Equal(t, newHead, latest.PublishedHeadSHA)
		for id, want := range map[string]int{"github:team/runtime:pull:77": 1, "github:example/runtime:pull:87": 1} {
			count, err := fixture.stores.Fixtures.CountAutomationResourceLinks(ctx, "pull_request", id)
			require.NoError(t, err)
			require.Equal(t, want, count, id)
		}

		// Review status belongs to the workflow PR even when View PR points elsewhere.
		now := time.Now().UTC()
		require.NoError(t, fixture.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, implementationTask.ID, now.Add(-time.Hour)))
		provider.getPullRequestFn = func(_ context.Context, repo *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
			require.Equal(t, "team/runtime", repo.FullName)
			require.Equal(t, 77, number)
			return &GitHubPullRequest{Number: number, URL: record.PRURL, State: "closed", Merged: true}, nil
		}
		external := NewAutomationExternalStateService(fixture.repo, fixture.stores.TaskPullRequests, projectRepo, provider)
		state, err := external.Refresh(ctx, fixture.project.ID, fixture.definition.Automation.ID, now)
		require.NoError(t, err)
		require.False(t, state.Stale)
		require.NotZero(t, fixture.matchingActivities(t, storefixture.ActivityMatch{AutomationID: fixture.definition.Automation.ID, Type: "pull_request_state", Status: "completed"}))
		latest, err = fixture.stores.TaskPullRequests.GetByTaskID(ctx, implementationTask.ID)
		require.NoError(t, err)
		require.Equal(t, "https://github.com/example/runtime/pull/87", latest.PRURL)
		require.Equal(t, "open", latest.PRState)
		provider.getPullRequestFn = func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
			t.Fatal("a cached workflow status should not require another lookup")
			return nil, nil
		}
		_, err = external.Refresh(ctx, fixture.project.ID, fixture.definition.Automation.ID, now)
		require.NoError(t, err)
		return
	}
	// A subsequent implementation must respect a teammate's GitHub edit.
	provider.getPullRequestFn = func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
		return &GitHubPullRequest{Number: 77, URL: record.PRURL, State: "open", HeadRef: fresh.WorktreeBranch, HeadRepoFullName: "example/runtime", HeadSHA: strings.Repeat("b", 40)}, nil
	}
	provider.publishBranchFn = func(context.Context, *GitHubRepoRef, GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
		t.Fatal("unexpected update to externally changed PR")
		return nil, nil
	}
	require.ErrorIs(t, ws.FinalizeGit(ctx, implementationTask.ID, followup, nil), errRemotePRChanged)
	require.Equal(t, 1, mock.CallCount(), "existing PRs must retain their content")
}

func TestAutomationGitHubPRPublicationUsesDurableTaskProvenanceAfterGraphReplacement(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	fixture.project.RepoURL = "https://github.com/example/runtime.git"
	fixture.project.RepoPath = t.TempDir()
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		listMyIssuesFn: func(context.Context, *GitHubRepoRef) (*GitHubAuthenticatedUser, []GitHubIssue, error) {
			return &GitHubAuthenticatedUser{Login: "dev"}, []GitHubIssue{{Number: 42, Title: "Replace-safe issue", State: "open"}}, nil
		},
		createPRFn: func(_ context.Context, repo *GitHubRepoRef, req GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
			return &GitHubPullRequest{Number: 77, URL: "https://github.com/example/runtime/pull/77", State: "open", HeadRef: req.Head, HeadRepoFullName: repo.FullName, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
		}}
	opts := githubIssueRuntimeOptions{ProjectID: fixture.project.ID, ProjectRepo: projectRepo, TaskRepo: fixture.taskRepo,
		TaskPullRequestRepo: fixture.stores.TaskPullRequests, AutomationRepo: fixture.repo, GitHub: provider}
	handlers := buildGitHubIssueRuntimeHandlers(opts)
	execution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: "github inbox"}
	require.NoError(t, fixture.stores.Executions.Create(ctx, &execution))
	invocation, _, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	devInbox := automationNodeByKey(t, fixture.definition, "dev_inbox")
	inboxBinding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, InvocationID: invocation.ID, NodeID: devInbox.ID}
	inboxCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{inboxBinding}})
	inboxCtx = withAutomationExecution(inboxCtx, fixture.task.ID, execution.ID)
	_, err = handlers["github_list_my_assigned_issues"](inboxCtx, json.RawMessage(`{}`))
	require.NoError(t, err)
	workerSvc := newTestWorkerService(t)
	llmSvc := &LLMService{automationRepo: fixture.repo, githubIssueRuntime: provider, projectRepo: projectRepo,
		taskRepo: fixture.taskRepo, taskSvc: NewTaskService(fixture.taskRepo, nil, workerSvc)}
	createRuntime := llmSvc.taskControlRuntimeTools(fixture.task)
	createOutput, handled, isErr, err := createRuntime.Executor(inboxCtx, "create_task", json.RawMessage(`{
		"title":"Implement issue 42 after graph replacement","prompt":"implement issue 42","category":"backlog",
		"source_github_issue_number":42
	}`))
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, isErr)
	implementationTask, err := fixture.taskRepo.GetByProjectAndTitle(ctx, fixture.project.ID, "Implement issue 42 after graph replacement")
	require.NoError(t, err)
	require.NotNil(t, implementationTask)
	require.Contains(t, createOutput, implementationTask.ID)
	select {
	case <-workerSvc.Submitted():
	case <-time.After(time.Second):
		t.Fatal("approved GitHub issue task was not submitted")
	}
	staleTaskContext, err := fixture.repo.ContextForTask(ctx, fixture.project.ID, implementationTask.ID)
	require.NoError(t, err)
	require.NotEmpty(t, staleTaskContext.Bindings)
	require.NoError(t, fixture.taskRepo.UpdateCategory(ctx, implementationTask.ID, models.CategoryActive))
	require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, implementationTask.ID, models.StatusPending))
	dispatchClaim, claimed, err := fixture.taskRepo.ClaimTaskForDispatch(ctx, implementationTask.ID)
	require.NoError(t, err)
	require.True(t, claimed)
	require.True(t, dispatchClaim.AutomationContext.OriginTask)
	require.NotEmpty(t, dispatchClaim.AutomationContext.Bindings)
	require.NoError(t, fixture.taskRepo.UpdateStatus(ctx, implementationTask.ID, models.StatusRunning))

	replaced := replaceAutomationGitHubIssueGraph(t, fixture)
	require.NotEqual(t, fixture.definition.Version.ID, replaced.Version.ID)
	worktreePath := t.TempDir()
	require.NoError(t, fixture.taskRepo.UpdateWorktreeInfo(ctx, implementationTask.ID, worktreePath, "task/issue-42-replaced"))
	implementationTask.WorktreePath = worktreePath
	implementationTask.WorktreeBranch = "task/issue-42-replaced"
	implementationExecution := models.Execution{TaskID: implementationTask.ID, Status: models.ExecRunning, PromptSent: "implementation"}
	require.NoError(t, fixture.stores.Executions.Create(ctx, &implementationExecution))
	originCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, OriginTask: true})
	originCtx = withAutomationExecution(originCtx, implementationTask.ID, implementationExecution.ID)
	staleOriginCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, OriginTask: true, Bindings: staleTaskContext.Bindings})
	staleOriginCtx = withAutomationExecution(staleOriginCtx, implementationTask.ID, implementationExecution.ID)
	taskGoalSvc := NewTaskGoalService(fixture.stores.TaskGoals, fixture.taskRepo, nil)
	goal, err := taskGoalSvc.SetGoal(ctx, implementationTask.ID, "Publish a reviewable PR", GoalOptions{Actor: "test"})
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		_, err := taskGoalSvc.RecordBlockedReport(ctx, implementationTask.ID, goal.GoalID, GitHubPRPublicationBlockerKey, "PR publication failed")
		require.NoError(t, err)
	}
	publishSvc := &LLMService{automationRepo: fixture.repo, githubIssueRuntime: provider, projectRepo: projectRepo,
		taskRepo: fixture.taskRepo, taskPullRequestRepo: opts.TaskPullRequestRepo, githubPRFeedbackRepo: fixture.stores.GitHubPRFeedback,
		githubAuthRepo: fixture.stores.GitHubAuth, threadInputRepo: fixture.stores.ThreadInputs, taskGoalSvc: taskGoalSvc}
	publishRuntime := publishSvc.AutomationGitHubRuntimeTools(staleOriginCtx, *implementationTask, gitHubIssueRuntimeToolDefs(true))
	require.NotNil(t, publishRuntime)
	prBody := "## Summary\n- Implements the accepted issue.\n\n## Validation\n- go test ./internal/service\n\nCloses #42"
	published, handled, isErr, err := publishRuntime.Executor(staleOriginCtx, "github_open_pull_request", []byte(fmt.Sprintf(`{"task_id":"current","issue_number":42,"pr_title":"PR","pr_body":%q}`, prBody)))
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, isErr)
	require.Contains(t, published, `"created":true`)
	clearedGoal, err := taskGoalSvc.GetGoal(ctx, implementationTask.ID)
	require.NoError(t, err)
	require.NotNil(t, clearedGoal)
	require.Equal(t, models.TaskGoalStatusActive, clearedGoal.Status)
	require.Empty(t, clearedGoal.BlockerKey)
	require.Zero(t, clearedGoal.BlockerCount)
	require.Equal(t, "GitHub PR publication succeeded with PR #77", clearedGoal.Reason)
	provider.getPullRequestFn = func(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
		return &GitHubPullRequest{Number: 77, URL: "https://github.com/example/runtime/pull/77", State: "open", HeadRef: implementationTask.WorktreeBranch, HeadRepoFullName: "example/runtime", HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
	}
	reused, handled, isErr, err := publishRuntime.Executor(originCtx, "github_open_pull_request", []byte(fmt.Sprintf(`{"task_id":"current","issue_number":42,"pr_title":"PR","pr_body":%q}`, prBody)))
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, isErr)
	require.Contains(t, reused, `"reused_existing_record":true`)
	_, handled, isErr, err = publishRuntime.Executor(staleOriginCtx, "github_replace_pull_request_branch", []byte(fmt.Sprintf(`{"task_id":"current","expected_head_sha":%q,"confirm_history_rewrite":true}`, strings.Repeat("a", 40))))
	require.True(t, handled)
	require.True(t, isErr)
	require.ErrorContains(t, err, "current active Automation graph")
	record, err := opts.TaskPullRequestRepo.GetByTaskID(ctx, implementationTask.ID)
	require.NoError(t, err)
	require.NotNil(t, record)
	require.Equal(t, 77, record.PRNumber)
	require.NotNil(t, record.IssueNumber)
	require.Equal(t, 42, *record.IssueNumber)
	require.Equal(t, "https://github.com/example/runtime/issues/42", record.IssueURL)

	spoofed := &models.Task{ProjectID: fixture.project.ID, Title: "Spoofed stale Automation task", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "spoof", CreatedVia: "automation:" + fixture.definition.Automation.ID + ":implementation"}
	require.NoError(t, fixture.taskRepo.Create(ctx, spoofed))
	require.NoError(t, fixture.taskRepo.UpdateWorktreeInfo(ctx, spoofed.ID, t.TempDir(), "task/spoofed"))
	spoofed.WorktreeBranch = "task/spoofed"
	spoofExecution := models.Execution{TaskID: spoofed.ID, Status: models.ExecRunning, PromptSent: "spoof"}
	require.NoError(t, fixture.stores.Executions.Create(ctx, &spoofExecution))
	spoofCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, OriginTask: true})
	spoofCtx = withAutomationExecution(spoofCtx, spoofed.ID, spoofExecution.ID)
	spoofRuntime := publishSvc.AutomationGitHubRuntimeTools(spoofCtx, *spoofed, gitHubIssueRuntimeToolDefs(true))
	_, handled, isErr, err = spoofRuntime.Executor(spoofCtx, "github_open_pull_request", []byte(fmt.Sprintf(`{"task_id":"current","issue_number":42,"pr_title":"PR","pr_body":%q}`, prBody)))
	require.True(t, handled)
	require.True(t, isErr)
	require.ErrorContains(t, err, "trusted Automation task provenance")
	spoofRecord, err := opts.TaskPullRequestRepo.GetByTaskID(ctx, spoofed.ID)
	require.NoError(t, err)
	require.Nil(t, spoofRecord)
}

func newAutomationGitHubIssueDedupHarness(t *testing.T, provider GitHubIssueRuntimeProvider, opts ...teststores.Option) (automationRuntimeFixture, func(string) context.Context, func(context.Context, json.RawMessage) (string, error)) {
	t.Helper()
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC, opts...)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	fixture.project.RepoURL = "https://github.com/example/runtime.git"
	fixture.project.RepoPath = t.TempDir()
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))
	newCausalContext := func(occurrence string) context.Context {
		t.Helper()
		return newAutomationGitHubIssueCausalContext(t, fixture, fixture.definition, fixture.task, "bug_finder", occurrence)
	}
	handlers := buildGitHubIssueRuntimeHandlers(githubIssueRuntimeOptions{ProjectID: fixture.project.ID, ProjectRepo: projectRepo,
		TaskRepo: fixture.taskRepo, AutomationRepo: fixture.repo, GitHub: provider})
	return fixture, newCausalContext, handlers["github_create_issue"]
}

func assertAutomationGitHubIssueProjection(t *testing.T, fixture automationRuntimeFixture, issueNumber int, activityKey string) {
	t.Helper()
	assertAutomationGitHubIssueProjectionForDefinition(t, fixture, fixture.definition, issueNumber, activityKey)
}

func assertAutomationGitHubIssueProjectionForDefinition(t *testing.T, fixture automationRuntimeFixture, definition *models.AutomationDefinition, issueNumber int, activityKey string) {
	t.Helper()
	resourceID := fmt.Sprintf("github:example/runtime:issue:%d", issueNumber)
	var workItems int
	{
		value, err := fixture.stores.Fixtures.CountMatchingWorkItems(context.Background(), storefixture.WorkItemMatch{ProjectID: fixture.project.ID, AutomationID: definition.Automation.ID, Key: resourceID, Kind: "github_issue", Status: "waiting"})
		require.NoError(t, err)
		workItems = value
	}
	require.Equal(t, 1, workItems, "the created issue must have one waiting Automation work item")

	var activities int
	{
		value, err := fixture.stores.Fixtures.CountMatchingActivities(context.Background(), storefixture.ActivityMatch{ProjectID: fixture.project.ID, AutomationID: definition.Automation.ID, VersionID: definition.Version.ID, Key: activityKey, Type: "create_github_issue", Status: "completed", HasWorkItem: true})
		require.NoError(t, err)
		activities = value
	}
	require.Equal(t, 1, activities, "the original issue activity must be completed against the work item")
	var totalActivities int
	{
		value, err := fixture.stores.Fixtures.CountMatchingActivities(context.Background(), storefixture.ActivityMatch{ProjectID: fixture.project.ID, AutomationID: definition.Automation.ID, VersionID: definition.Version.ID, Type: "create_github_issue"})
		require.NoError(t, err)
		totalActivities = value
	}
	require.Equal(t, 1, totalActivities, "retries must not leave duplicate or pending issue activities")

	var resources int
	links, err := fixture.stores.Fixtures.AutomationActivityResources(t.Context(), storefixture.ActivityMatch{ProjectID: fixture.project.ID, AutomationID: definition.Automation.ID, VersionID: definition.Version.ID, Key: activityKey})
	require.NoError(t, err)
	for _, link := range links {
		if (link.ResourceType == "github_issue" && link.ResourceID == resourceID) || link.ResourceType == "task" || link.ResourceType == "execution" {
			resources++
		}
	}

	require.Equal(t, 3, resources, "the repaired activity must retain issue, task, and execution provenance")

	for edgeKey, state := range map[string]string{"bug_to_issue": "entered", "issue_to_assignment": "waiting"} {
		var transitions int
		{
			value, err := fixture.stores.Fixtures.CountMatchingTransitions(context.Background(), storefixture.TransitionMatch{ProjectID: fixture.project.ID, AutomationID: definition.Automation.ID, VersionID: definition.Version.ID, EdgeKey: edgeKey, State: state})
			require.NoError(t, err)
			transitions = value
		}
		require.Equal(t, 1, transitions, edgeKey+" must be recorded exactly once")
	}
	var waitingAssignment int
	{
		value, err := fixture.stores.Fixtures.CountMatchingPositions(context.Background(), storefixture.PositionMatch{ProjectID: fixture.project.ID, AutomationID: definition.Automation.ID, VersionID: definition.Version.ID, NodeKey: "assignment", State: "waiting", WorkItemKey: resourceID})
		require.NoError(t, err)
		waitingAssignment = value
	}
	require.Equal(t, 1, waitingAssignment, "the issue must wait at the human assignment gate")
}

func replaceAutomationGitHubIssueGraph(t *testing.T, fixture automationRuntimeFixture) *models.AutomationDefinition {
	t.Helper()
	return replaceAutomationGitHubIssueGraphWithCandidate(t, fixture, func(*models.AutomationDraftCandidate) {})
}

func replaceAutomationGitHubIssueGraphWithoutNode(t *testing.T, fixture automationRuntimeFixture, removedNodeKey string) *models.AutomationDefinition {
	t.Helper()
	return replaceAutomationGitHubIssueGraphWithCandidate(t, fixture, func(candidate *models.AutomationDraftCandidate) {
		nodes := make([]models.AutomationDraftNode, 0, len(candidate.Nodes))
		for _, node := range candidate.Nodes {
			if node.Key != removedNodeKey {
				nodes = append(nodes, node)
			}
		}
		candidate.Nodes = nodes
		edges := make([]models.AutomationDraftEdge, 0, len(candidate.Edges))
		for _, edge := range candidate.Edges {
			if edge.From != removedNodeKey && edge.To != removedNodeKey {
				edges = append(edges, edge)
			}
		}
		candidate.Edges = edges
	})
}

func replaceAutomationGitHubIssueGraphWithCandidate(t *testing.T, fixture automationRuntimeFixture, mutate func(*models.AutomationDraftCandidate)) *models.AutomationDefinition {
	t.Helper()
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	settingsRepo := fixture.stores.Settings
	require.NoError(t, settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT))
	require.NoError(t, settingsRepo.Set(ctx, GitHubSettingPAT, "test-token"))
	githubAuthRepo := fixture.stores.GitHubAuth
	require.NoError(t, githubAuthRepo.UpsertAuthorizedActor(ctx, &models.GitHubAuthorizedActor{GitHubLogin: "automation-bot"}))
	registry := NewAutomationAdapterRegistry()
	drafts := NewAutomationDraftService(fixture.repo, registry)
	candidate, err := drafts.TemplateCandidate(AutomationAdapterGitHubSDLC)
	require.NoError(t, err)
	mutate(&candidate)
	validator := NewAutomationSaveValidator(registry, drafts)
	validator.SetCapabilityDependencies(projectRepo, settingsRepo, githubAuthRepo)
	taskSvc := NewTaskService(fixture.taskRepo, fixture.stores.Attachments, nil)
	compiler := NewAutomationCompiler(fixture.repo, taskSvc, fixture.taskRepo, fixture.schedRepo, validator)
	saved, err := compiler.Save(ctx, AutomationSaveRequest{ProjectID: fixture.project.ID,
		AutomationID: fixture.definition.Automation.ID, Source: "manual", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)
	require.NotEqual(t, fixture.definition.Version.ID, saved.Definition.Version.ID)
	return saved.Definition
}

func TestAutomationGitHubIssueRuntimeListsExistingAutomationIssues(t *testing.T) {
	providerCalls := 0
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		listCreatedIssuesFn: func(_ context.Context, repo *GitHubRepoRef) (*GitHubAuthenticatedUser, []GitHubIssue, error) {
			providerCalls++
			require.Equal(t, "example/runtime", repo.FullName)
			return &GitHubAuthenticatedUser{Login: "automation-bot", Source: GitHubAuthModePAT}, []GitHubIssue{
				{Number: 42, URL: "https://github.com/example/runtime/issues/42", Title: "Existing duplicate candidate", Body: "## Summary\nExisting covered behavior", State: "open", UserLogin: "automation-bot", Labels: []string{"bug"}},
			}, nil
		},
	}
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	fixture.project.RepoURL = "https://github.com/example/runtime.git"
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))
	handlers := buildGitHubIssueRuntimeHandlers(githubIssueRuntimeOptions{ProjectID: fixture.project.ID, ProjectRepo: projectRepo,
		TaskRepo: fixture.taskRepo, AutomationRepo: fixture.repo, GitHub: provider})
	output, err := handlers["github_list_existing_automation_issues"](ctx, json.RawMessage(`{"limit":1}`))
	require.NoError(t, err)
	require.Contains(t, output, `"repository":"example/runtime"`)
	require.Contains(t, output, `"created_by":"automation-bot"`)
	require.Contains(t, output, `"title":"Existing duplicate candidate"`)
	require.NotContains(t, output, `"body_excerpt"`)
	require.NotContains(t, output, "Existing covered behavior")
	callsBeforeInvalid := providerCalls
	for _, input := range []string{`{"limit":0}`, `{"Limit":0}`, `{"limit":101}`, `{"offset":-1}`} {
		_, err := handlers["github_list_existing_automation_issues"](ctx, json.RawMessage(input))
		require.EqualError(t, err, "limit must be 1-100 and offset must be non-negative")
	}
	require.Equal(t, callsBeforeInvalid, providerCalls)
}

func TestAutomationGitHubIssueRuntimeAssignedIssuesWithPRsPaginates(t *testing.T) {
	providerCalls := 0
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		listIssuesPRFn: func(_ context.Context, repo *GitHubRepoRef, assignee string) ([]GitHubIssueWithPullRequest, error) {
			providerCalls++
			require.Equal(t, "example/runtime", repo.FullName)
			require.Equal(t, "automation-bot", assignee)
			return []GitHubIssueWithPullRequest{
				{Issue: GitHubIssue{Number: 1, Title: "First"}, PullRequest: GitHubPullRequest{Number: 101}},
				{Issue: GitHubIssue{Number: 2, Title: "Second"}, PullRequest: GitHubPullRequest{Number: 102}},
				{Issue: GitHubIssue{Number: 3, Title: "Third"}, PullRequest: GitHubPullRequest{Number: 103}},
			}, nil
		},
	}
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	fixture.project.RepoURL = "https://github.com/example/runtime.git"
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))
	githubAuthRepo := fixture.stores.GitHubAuth
	require.NoError(t, githubAuthRepo.UpsertAuthorizedActor(ctx, &models.GitHubAuthorizedActor{GitHubLogin: "automation-bot"}))
	handlers := buildGitHubIssueRuntimeHandlers(githubIssueRuntimeOptions{ProjectID: fixture.project.ID, ProjectRepo: projectRepo,
		GitHubAuthRepo: githubAuthRepo, GitHub: provider})

	type response struct {
		Items      []GitHubIssueWithPullRequest `json:"items"`
		Returned   int                          `json:"returned"`
		Total      int                          `json:"total"`
		Offset     int                          `json:"offset"`
		NextOffset int                          `json:"next_offset"`
		Truncated  bool                         `json:"truncated"`
	}
	for _, test := range []struct {
		input      string
		wantNumber int
		wantOffset int
		wantNext   int
	}{
		{input: `{"assignee":"automation-bot","limit":1,"offset":0}`, wantNumber: 1, wantOffset: 0, wantNext: 1},
		{input: `{"assignee":"automation-bot","limit":1,"offset":1}`, wantNumber: 2, wantOffset: 1, wantNext: 2},
	} {
		output, err := handlers["github_list_assigned_issues_with_prs"](ctx, json.RawMessage(test.input))
		require.NoError(t, err)
		var got response
		require.NoError(t, json.Unmarshal([]byte(output), &got))
		require.Len(t, got.Items, 1)
		require.Equal(t, test.wantNumber, got.Items[0].Issue.Number)
		require.Equal(t, 1, got.Returned)
		require.Equal(t, 3, got.Total)
		require.Equal(t, test.wantOffset, got.Offset)
		require.Equal(t, test.wantNext, got.NextOffset)
		require.True(t, got.Truncated)
	}
	callsBeforeInvalid := providerCalls
	for _, input := range []string{
		`{"assignee":"automation-bot","Limit":0}`,
		`{"assignee":"automation-bot","OFFSET":-1}`,
	} {
		_, err := handlers["github_list_assigned_issues_with_prs"](ctx, json.RawMessage(input))
		require.EqualError(t, err, "limit must be 1-100 and offset must be non-negative")
	}
	require.Equal(t, callsBeforeInvalid, providerCalls)
}

func TestAutomationGitHubIssueRuntimeAssignedIssuesWithPRsRecordsTaskCreationProvenance(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	fixture.project.RepoURL = "https://github.com/example/runtime.git"
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))
	authRepo := fixture.stores.GitHubAuth
	userID := int64(54)
	require.NoError(t, authRepo.UpsertAuthorizedActor(ctx, &models.GitHubAuthorizedActor{GitHubLogin: "dev", GitHubUserID: &userID}))

	issue := GitHubIssue{Number: 91, URL: "https://github.com/example/runtime/issues/91", Title: "Review linked implementation", State: "open",
		Assignees: []string{"dev"}, assigneeIDs: map[string]int64{"dev": 55}}
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		listAssignedIssuesFn: func(context.Context, *GitHubRepoRef, string) ([]GitHubIssue, error) {
			return []GitHubIssue{issue}, nil
		},
		listIssuesPRFn: func(_ context.Context, repo *GitHubRepoRef, assignee string) ([]GitHubIssueWithPullRequest, error) {
			require.Equal(t, "example/runtime", repo.FullName)
			require.Equal(t, "dev", assignee)
			return []GitHubIssueWithPullRequest{{Issue: issue, PullRequest: GitHubPullRequest{Number: 101}}}, nil
		},
	}
	handlers := buildGitHubIssueRuntimeHandlers(githubIssueRuntimeOptions{
		ProjectID: fixture.project.ID, ProjectRepo: projectRepo, TaskRepo: fixture.taskRepo,
		AutomationRepo: fixture.repo, GitHubAuthRepo: authRepo, GitHub: provider,
	})
	inboxCtx := newAutomationGitHubIssueCausalContext(t, fixture, fixture.definition, fixture.task, "dev_inbox", "pr-filtered-discovery")
	workerSvc := newTestWorkerService(t)
	llmSvc := &LLMService{automationRepo: fixture.repo, githubIssueRuntime: provider, projectRepo: projectRepo,
		taskRepo: fixture.taskRepo, taskSvc: NewTaskService(fixture.taskRepo, nil, workerSvc)}
	runtime := llmSvc.taskControlRuntimeTools(fixture.task)
	require.NotNil(t, runtime)
	taskInput := json.RawMessage(`{
		"title":"Review issue 91","prompt":"Review the implementation linked to issue 91","category":"active",
		"source_github_issue_number":91
	}`)
	assertRejected := func(callCtx context.Context) {
		t.Helper()
		_, handled, isErr, err := runtime.Executor(callCtx, "create_task", taskInput)
		require.True(t, handled)
		require.True(t, isErr)
		require.ErrorContains(t, err, "not discovered by this exact current Automation execution")
		task, err := fixture.taskRepo.GetByProjectAndTitle(ctx, fixture.project.ID, "Review issue 91")
		require.NoError(t, err)
		require.Nil(t, task, "rejected provenance must not persist a task")
	}
	assertRejected(inboxCtx)

	// A reused login must not authorize task creation through either scan.
	for _, tool := range []string{"github_list_assigned_issues", "github_list_assigned_issues_with_prs"} {
		out, err := handlers[tool](inboxCtx, json.RawMessage(`{"assignee":"dev"}`))
		require.NoError(t, err)
		require.Contains(t, out, `"total":0`)
		assertRejected(inboxCtx)
	}
	issue.assigneeIDs["dev"] = userID

	// Discovery must go through the public handler, not a direct call to the recording helper.
	output, err := handlers["github_list_assigned_issues_with_prs"](inboxCtx, json.RawMessage(`{"assignee":"dev"}`))
	require.NoError(t, err)
	var result struct {
		Items []GitHubIssueWithPullRequest `json:"items"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &result))
	require.Len(t, result.Items, 1)
	require.Equal(t, issue.Number, result.Items[0].Issue.Number)
	require.Equal(t, 101, result.Items[0].PullRequest.Number)

	// Seeing an issue in one execution must not authorize another execution to use it.
	wrongExecution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: "different execution"}
	require.NoError(t, fixture.stores.Executions.Create(ctx, &wrongExecution))
	assertRejected(withAutomationExecution(inboxCtx, fixture.task.ID, wrongExecution.ID))

	output, handled, isErr, err := runtime.Executor(inboxCtx, "create_task", taskInput)
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, isErr)
	task, err := fixture.taskRepo.GetByProjectAndTitle(ctx, fixture.project.ID, "Review issue 91")
	require.NoError(t, err)
	require.NotNil(t, task)
	require.Contains(t, output, task.ID)
	select {
	case submitted := <-workerSvc.Submitted():
		require.Equal(t, task.ID, submitted.ID)
	case <-time.After(time.Second):
		t.Fatal("task for the PR-linked issue was not submitted")
	}
}

func TestAutomationGitHubIssueCreationIgnoresHiddenIdempotencyKeyAcrossRewordedTitles(t *testing.T) {
	var createCalls atomic.Int32
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		createIssueFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
			number := int(createCalls.Add(1)) + 95
			return &GitHubIssue{Number: number, URL: fmt.Sprintf("https://github.com/example/runtime/issues/%d", number), Title: req.Title, State: "open"}, nil
		},
	}
	_, newCausalContext, createIssue := newAutomationGitHubIssueDedupHarness(t, provider)

	first, err := createIssue(newCausalContext("hidden-key-first"), json.RawMessage(`{
			"title":"Request validation panics for empty headers",
			"body":"body",
			"idempotency_key":"bug:internal/http/handler.go:validate-request-headers"
		}`))
	require.NoError(t, err)
	require.Contains(t, first, `"Number":96`)

	second, err := createIssue(newCausalContext("hidden-key-reworded"), json.RawMessage(`{
			"title":"Empty request headers crash the validation handler",
			"body":"rewritten body",
			"idempotency_key":"bug:internal/http/handler.go:validate-request-headers"
		}`))
	require.NoError(t, err)
	require.Contains(t, second, `"Number":97`)
	require.NotContains(t, second, `"reused":true`)
	require.Equal(t, int32(2), createCalls.Load(), "hidden idempotency_key input must not dedupe reworded GitHub SDLC findings")
}

func TestAutomationGitHubIssueCreationAllowsDistinctTitles(t *testing.T) {
	var createCalls atomic.Int32
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		createIssueFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
			number := int(createCalls.Add(1)) + 100
			return &GitHubIssue{Number: number, URL: fmt.Sprintf("https://github.com/example/runtime/issues/%d", number), Title: req.Title, State: "open"}, nil
		},
	}
	fixture, newCausalContext, createIssue := newAutomationGitHubIssueDedupHarness(t, provider)

	first, firstErr := createIssue(newCausalContext("distinct-first"), json.RawMessage(`{"title":"First distinct finding","body":"body"}`))
	require.NoError(t, firstErr)
	require.Contains(t, first, `"Number":101`)
	second, secondErr := createIssue(newCausalContext("distinct-second"), json.RawMessage(`{"title":"Second distinct finding","body":"body"}`))
	require.NoError(t, secondErr)
	require.Contains(t, second, `"Number":102`)
	require.Equal(t, int32(2), createCalls.Load(), "distinct titles must create separate GitHub issues")
	claims, err := fixture.stores.Fixtures.GitHubIssueClaims(t.Context(), fixture.project.ID, "example/runtime", "")
	require.NoError(t, err)
	completed := 0
	for _, claim := range claims {
		if claim.MutationState == "completed" {
			completed++
		}
	}
	require.Equal(t, 2, completed)
}

func TestAutomationGitHubIssueCreationReusesCompletedClaimFromDifferentAutomation(t *testing.T) {
	var createCalls atomic.Int32
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		createIssueFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
			createCalls.Add(1)
			return &GitHubIssue{Number: 93, URL: "https://github.com/example/runtime/issues/93", Title: req.Title, State: "open"}, nil
		},
	}
	fixture, newFirstContext, createIssue := newAutomationGitHubIssueDedupHarness(t, provider)
	ctx := context.Background()
	secondTask, secondSchedule := automationTestTaskAndSchedule(t, fixture.taskRepo, fixture.schedRepo, fixture.project.ID, "Second GitHub Automation")
	secondDefinition, _, err := NewAutomationRegistrationService(fixture.repo, NewAutomationAdapterRegistry()).Register(ctx, AutomationRegistrationRequest{
		ProjectID: fixture.project.ID, AdapterKey: AutomationAdapterGitHubSDLC, StableKey: "github-sdlc/runtime-second",
		Resources: []models.AutomationResourceBinding{
			{NodeKey: "dev_inbox", ResourceType: "schedule", ResourceID: secondSchedule.ID},
			{NodeKey: "dev_inbox", ResourceType: "task", ResourceID: secondTask.ID},
		},
	})
	require.NoError(t, err)
	input := json.RawMessage(`{"title":"Cross Automation collision","body":"body"}`)

	firstOutput, firstErr := createIssue(newFirstContext("cross-automation-first"), input)
	require.NoError(t, firstErr)
	require.Contains(t, firstOutput, `"Number":93`)
	secondCtx := newAutomationGitHubIssueCausalContext(t, fixture, secondDefinition, secondTask, "bug_finder", "cross-automation-second")
	secondOutput, secondErr := createIssue(secondCtx, json.RawMessage(`{"title":"Cross Automation collision","body":"different"}`))
	require.NoError(t, secondErr)
	require.Contains(t, secondOutput, `"reused":true`)
	require.Equal(t, int32(1), createCalls.Load(), "a duplicate finding from another saved Automation must reuse the existing local issue claim")
	var secondActivities int
	{
		value, err := fixture.stores.Fixtures.CountMatchingActivities(context.Background(), storefixture.ActivityMatch{ProjectID: fixture.project.ID, AutomationID: secondDefinition.Automation.ID, Type: "create_github_issue"})
		require.NoError(t, err)
		secondActivities = value
	}
	require.Zero(t, secondActivities, "the second Automation must not adopt the original issue projection while suppressing duplicate GitHub creation")
}

func TestAutomationGitHubIssueCreationReusesCompletedClaimAfterGraphReplacement(t *testing.T) {
	var createCalls atomic.Int32
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		createIssueFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
			createCalls.Add(1)
			return &GitHubIssue{Number: 94, URL: "https://github.com/example/runtime/issues/94", Title: req.Title, State: "open"}, nil
		},
	}
	fixture, newOriginalContext, createIssue := newAutomationGitHubIssueDedupHarness(t, provider)
	input := json.RawMessage(`{"title":"Replaced graph collision","body":"body"}`)
	_, firstErr := createIssue(newOriginalContext("replacement-first"), input)
	require.NoError(t, firstErr)
	oldVersionID := fixture.definition.Version.ID
	replacement := replaceAutomationGitHubIssueGraph(t, fixture)
	var oldVersions int
	oldVersion, err := fixture.repo.GetDefinitionVersion(testOrgContext(t), fixture.project.ID, fixture.definition.Automation.ID, oldVersionID)
	require.NoError(t, err)
	if oldVersion != nil {
		oldVersions++
	}
	require.Zero(t, oldVersions, "Save must delete the original graph before the retry")
	replacementTaskID := automationResourceID(t, replacement, "bug_finder", "task")
	replacementTask, err := fixture.taskRepo.GetByID(testOrgContext(t), replacementTaskID)
	require.NoError(t, err)
	require.NotNil(t, replacementTask)

	replacementCtx := newAutomationGitHubIssueCausalContext(t, fixture, replacement, *replacementTask, "bug_finder", "replacement-second")
	retry, retryErr := createIssue(replacementCtx, json.RawMessage(`{"title":"Replaced graph collision","body":"updated body"}`))
	require.NoError(t, retryErr)
	require.Contains(t, retry, `"reused":true`)
	require.Equal(t, int32(1), createCalls.Load(), "graph replacement must reuse the original issue instead of recreating it")
	require.Equal(t, 1, fixture.matchingWorkItems(t, storefixture.WorkItemMatch{ProjectID: fixture.project.ID, AutomationID: replacement.Automation.ID, VersionID: replacement.Version.ID, Key: githubIssueResourceID(&GitHubRepoRef{FullName: "example/runtime"}, 94)}))
}

func TestAutomationGitHubIssueProjectionRepairRejectsDeletedSourceGraph(t *testing.T) {
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		createIssueFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
			return &GitHubIssue{Number: 95, URL: "https://github.com/example/runtime/issues/95", Title: req.Title, State: "open"}, nil
		},
	}
	fixture, newOriginalContext, createIssue := newAutomationGitHubIssueDedupHarness(t, provider)
	title := "Deleted projection source"
	_, firstErr := createIssue(newOriginalContext("deleted-source-first"), json.RawMessage(`{"title":"Deleted projection source","body":"body"}`))
	require.NoError(t, firstErr)
	fingerprint := githubIssueDedupFingerprint(title)
	claim := fixture.issueClaim(t, fingerprint)
	ownerToken, sourceJSON := claim.OwnerToken, claim.ProjectionSource
	require.NotNil(t, claim.IssueNumber)
	issueNumber := *claim.IssueNumber
	var source persistence.AutomationGitHubIssueDedupSource
	require.NoError(t, json.Unmarshal([]byte(sourceJSON), &source))
	replaceAutomationGitHubIssueGraphWithoutNode(t, fixture, "bug_finder")

	projectRepo := fixture.stores.Projects
	opts := githubIssueRuntimeOptions{ProjectID: fixture.project.ID, ProjectRepo: projectRepo,
		TaskRepo: fixture.taskRepo, AutomationRepo: fixture.repo, GitHub: provider}
	_, repairErr := repairAutomationGitHubIssueProjection(opts, &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime"}, title,
		persistence.AutomationGitHubIssueDedupClaim{IssueNumber: issueNumber, OwnerToken: ownerToken, Source: source})
	require.ErrorContains(t, repairErr, "current active Automation graph")
}

func TestAutomationGitHubIssueCreationFailsClosedAfterAmbiguousProviderOutcome(t *testing.T) {
	var createCalls atomic.Int32
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		createIssueFn: func(context.Context, *GitHubRepoRef, GitHubCreateIssueRequest) (*GitHubIssue, error) {
			createCalls.Add(1)
			return nil, errors.New("provider timeout after request dispatch")
		},
	}
	fixture, newCausalContext, createIssue := newAutomationGitHubIssueDedupHarness(t, provider)
	input := json.RawMessage(`{"title":"Ambiguous post-mutation issue","body":"body"}`)

	_, firstErr := createIssue(newCausalContext("ambiguous-first"), input)
	require.ErrorContains(t, firstErr, "provider timeout")
	fingerprint := githubIssueDedupFingerprint("Ambiguous post-mutation issue")
	require.NoError(t, fixture.stores.Fixtures.ExpireGitHubIssueClaim(t.Context(), fixture.project.ID, "example/runtime", fingerprint, time.Now().UTC().Add(-time.Hour)))

	_, retryErr := createIssue(newCausalContext("ambiguous-retry"), input)
	require.ErrorIs(t, retryErr, persistence.ErrAutomationExternalReconciliation)
	require.Equal(t, int32(1), createCalls.Load(), "lease expiry must not retry a create whose external outcome is uncertain")
	claim := fixture.issueClaim(t, fingerprint)
	require.Equal(t, "dispatched", claim.MutationState)
	require.Nil(t, claim.IssueNumber, "an uncertain external outcome must remain numberless and fail closed")
}

func TestAutomationGitHubIssueCreationRecordsSuccessDespiteRequestCancellation(t *testing.T) {
	var createCalls atomic.Int32
	var cancelFirst context.CancelFunc
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		createIssueFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
			if createCalls.Add(1) == 1 {
				cancelFirst()
			}
			return &GitHubIssue{Number: 91, URL: "https://github.com/example/runtime/issues/91", Title: req.Title, State: "open"}, nil
		},
	}
	fixture, newCausalContext, createIssue := newAutomationGitHubIssueDedupHarness(t, provider)
	firstBaseCtx := newCausalContext("canceled-success-first")
	firstCtx, cancel := context.WithCancel(firstBaseCtx)
	cancelFirst = cancel
	defer cancel()
	input := json.RawMessage(`{"title":"Canceled successful issue","body":"body"}`)
	activityKey := githubIssueCreationActivityKey(firstBaseCtx, &GitHubRepoRef{FullName: "example/runtime"},
		githubCreateIssueRuntimeInput{Title: "Canceled successful issue", Body: "body", Labels: []string{"bug"}})

	firstOutput, firstErr := createIssue(firstCtx, input)
	require.NoError(t, firstErr)
	require.Contains(t, firstOutput, `"Number":91`)
	fingerprint := githubIssueDedupFingerprint("Canceled successful issue")
	claim := fixture.issueClaim(t, fingerprint)
	mutationState, projectionSource := claim.MutationState, claim.ProjectionSource
	require.NotNil(t, claim.IssueNumber)
	require.Equal(t, 91, *claim.IssueNumber)
	require.Equal(t, "completed", mutationState)
	require.NotContains(t, projectionSource, "Canceled successful issue")
	require.NotContains(t, projectionSource, "body")
	require.Contains(t, projectionSource, fixture.definition.Automation.ID)
	assertAutomationGitHubIssueProjection(t, fixture, 91, activityKey)

	sameOutput, sameErr := createIssue(firstBaseCtx, input)
	require.NoError(t, sameErr)
	require.Contains(t, sameOutput, `"reused":true`)
	laterOutput, laterErr := createIssue(newCausalContext("canceled-success-retry"), input)
	require.NoError(t, laterErr)
	require.Contains(t, laterOutput, `"Number":91`)
	require.Contains(t, laterOutput, `"reused":true`)
	assertAutomationGitHubIssueProjection(t, fixture, 91, activityKey)
	require.Equal(t, int32(1), createCalls.Load(), "request cancellation after provider success must not allow a second create")
}

func TestAutomationGitHubIssueCreationRepairsCompletedClaimProjection(t *testing.T) {
	for _, production := range []bool{false, true} {
		name := "isolated"
		if production {
			name = "production"
		}
		t.Run(name, func(t *testing.T) {
			var opts []teststores.Option
			if production {
				opts = append(opts, teststores.WithProductionTopology())
			}
			for _, tc := range []struct {
				name    string
				failure storefixture.IssueProjectionFailure
			}{
				{name: "before work item"},
				{name: "before assignment transition", failure: storefixture.IssueProjectionFailure{AssignmentEventKey: "github:example/runtime:issue:92:created:assignment"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var createCalls atomic.Int32
					provider := &fakeGitHubIssueRuntimeProvider{
						resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
							return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
						},
						createIssueFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
							createCalls.Add(1)
							return &GitHubIssue{Number: 92, URL: "https://github.com/example/runtime/issues/92", Title: req.Title, State: "open"}, nil
						},
					}
					fixture, newCausalContext, createIssue := newAutomationGitHubIssueDedupHarness(t, provider, opts...)
					firstCtx := newCausalContext("projection-failure-first")
					input := json.RawMessage(`{"title":"Projection repair issue","body":"body"}`)
					activityKey := githubIssueCreationActivityKey(firstCtx, &GitHubRepoRef{FullName: "example/runtime"},
						githubCreateIssueRuntimeInput{Title: "Projection repair issue", Body: "body", Labels: []string{"bug"}})
					require.NoError(t, fixture.stores.Fixtures.SetIssueProjectionFailure(t.Context(), &tc.failure))

					_, firstErr := createIssue(firstCtx, input)
					require.ErrorContains(t, firstErr, "injected issue projection failure")
					require.NoError(t, fixture.stores.Fixtures.SetIssueProjectionFailure(t.Context(), nil))
					fingerprint := githubIssueDedupFingerprint("Projection repair issue")
					claim := fixture.issueClaim(t, fingerprint)
					require.Equal(t, "completed", claim.MutationState)
					require.NotNil(t, claim.IssueNumber)
					require.Equal(t, 92, *claim.IssueNumber)

					sameOutput, sameErr := createIssue(firstCtx, input)
					require.NoError(t, sameErr)
					require.Contains(t, sameOutput, `"Number":92`)
					require.Contains(t, sameOutput, `"reused":true`)
					laterCtx := newCausalContext("projection-failure-later")
					laterActivityKey := githubIssueCreationActivityKey(laterCtx, &GitHubRepoRef{FullName: "example/runtime"},
						githubCreateIssueRuntimeInput{Title: "Projection repair issue", Body: "body", Labels: []string{"bug"}})
					laterAutomationContext, ok := AutomationContextFromContext(laterCtx)
					require.True(t, ok)
					for _, binding := range laterAutomationContext.Bindings {
						issueNode, nodeErr := fixture.repo.GetConnectedNodeByRole(context.Background(), fixture.project.ID,
							binding.AutomationID, binding.VersionID, binding.NodeID, "create_github_issue", true)
						require.NoError(t, nodeErr)
						require.NotNil(t, issueNode)
						binding.NodeID = issueNode.ID
						resourceID, reserveErr := fixture.repo.ReserveExternalActivity(context.Background(), fixture.project.ID, binding,
							laterActivityKey, "create_github_issue", "github_issue")
						require.NoError(t, reserveErr)
						require.Empty(t, resourceID)
					}
					laterOutput, laterErr := createIssue(laterCtx, input)
					require.NoError(t, laterErr)
					require.Contains(t, laterOutput, `"Number":92`)
					require.Contains(t, laterOutput, `"reused":true`)
					assertAutomationGitHubIssueProjection(t, fixture, 92, activityKey)
					require.Equal(t, int32(1), createCalls.Load(), "projection repair must not mutate GitHub again")
				})
			}
		})
	}
}

func TestAutomationGitHubIssueCreationRepairsPartialMultiBindingProjection(t *testing.T) {
	for _, production := range []bool{false, true} {
		name := "isolated"
		if production {
			name = "production"
		}
		t.Run(name, func(t *testing.T) {
			var opts []teststores.Option
			if production {
				opts = append(opts, teststores.WithProductionTopology())
			}
			var createCalls atomic.Int32
			provider := &fakeGitHubIssueRuntimeProvider{
				resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
					return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
				},
				createIssueFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
					createCalls.Add(1)
					return &GitHubIssue{Number: 96, URL: "https://github.com/example/runtime/issues/96", Title: req.Title, State: "open"}, nil
				},
			}
			fixture, _, createIssue := newAutomationGitHubIssueDedupHarness(t, provider, opts...)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			secondSchedule := models.Schedule{TaskID: fixture.task.ID, RunAt: time.Now().UTC().Add(time.Hour), RepeatType: models.RepeatHours, RepeatInterval: 1, Enabled: true}
			require.NoError(t, fixture.schedRepo.Create(ctx, &secondSchedule))
			secondDefinition, _, err := NewAutomationRegistrationService(fixture.repo, NewAutomationAdapterRegistry()).Register(ctx, AutomationRegistrationRequest{
				ProjectID: fixture.project.ID, AdapterKey: AutomationAdapterGitHubSDLC, StableKey: "github-sdlc/partial-multi-binding",
				Resources: []models.AutomationResourceBinding{
					{NodeKey: "dev_inbox", ResourceType: "schedule", ResourceID: secondSchedule.ID},
					{NodeKey: "dev_inbox", ResourceType: "task", ResourceID: fixture.task.ID},
				},
			})
			require.NoError(t, err)

			definitions := []*models.AutomationDefinition{fixture.definition, secondDefinition}
			schedules := []models.Schedule{fixture.schedule, secondSchedule}
			bindings := make([]models.AutomationBinding, 0, len(definitions))
			for i, definition := range definitions {
				sourceNode := automationNodeByKey(t, definition, "bug_finder")
				invocationID := persistence.NewID()
				require.NoError(t, fixture.stores.Fixtures.SeedAutomationInvocation(ctx, models.AutomationInvocation{ID: invocationID, ProjectID: fixture.project.ID, AutomationID: definition.Automation.ID, VersionID: definition.Version.ID, TriggerNodeID: sourceNode.ID, TriggerResourceID: schedules[i].ID, OccurrenceKey: fmt.Sprintf("partial-multi-binding-%d", i), TriggerResourceType: "schedule", Status: models.AutomationInvocationRunning}))
				bindings = append(bindings, models.AutomationBinding{AutomationID: definition.Automation.ID, VersionID: definition.Version.ID,
					InvocationID: invocationID, NodeID: sourceNode.ID})
			}
			execution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: "partial multi-binding projection"}
			require.NoError(t, fixture.stores.Executions.Create(ctx, &execution))
			causalCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, Bindings: bindings})
			causalCtx = withAutomationExecution(causalCtx, fixture.task.ID, execution.ID)
			input := json.RawMessage(`{"title":"Partial multi-binding projection","body":"body"}`)
			activityKey := githubIssueCreationActivityKey(causalCtx, &GitHubRepoRef{FullName: "example/runtime"},
				githubCreateIssueRuntimeInput{Title: "Partial multi-binding projection", Body: "body", Labels: []string{"bug"}})

			require.NoError(t, fixture.stores.Fixtures.SetIssueProjectionFailure(ctx, &storefixture.IssueProjectionFailure{AutomationID: secondDefinition.Automation.ID}))
			_, firstErr := createIssue(causalCtx, input)
			require.ErrorContains(t, firstErr, "injected second binding projection failure")
			var firstProjectedItems, secondProjectedItems int
			{
				value, err := fixture.stores.Fixtures.CountMatchingWorkItems(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), storefixture.WorkItemMatch{AutomationID: fixture.definition.Automation.ID})
				require.NoError(t, err)
				firstProjectedItems = value
			}
			require.Equal(t, 1, firstProjectedItems, "the injected failure must happen after the first binding projects")
			{
				value, err := fixture.stores.Fixtures.CountMatchingWorkItems(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), storefixture.WorkItemMatch{AutomationID: secondDefinition.Automation.ID})
				require.NoError(t, err)
				secondProjectedItems = value
			}
			require.Zero(t, secondProjectedItems, "the injected failure must leave the second binding unprojected")
			require.NoError(t, fixture.stores.Fixtures.SetIssueProjectionFailure(ctx, nil))

			retryOutput, retryErr := createIssue(causalCtx, input)
			require.NoError(t, retryErr)
			require.Contains(t, retryOutput, `"Number":96`)
			require.Contains(t, retryOutput, `"reused":true`)
			assertAutomationGitHubIssueProjectionForDefinition(t, fixture, fixture.definition, 96, activityKey)
			assertAutomationGitHubIssueProjectionForDefinition(t, fixture, secondDefinition, 96, activityKey)
			require.Equal(t, int32(1), createCalls.Load(), "partial multi-binding repair must not mutate GitHub again")
		})
	}
}

func TestAutomationGitHubIssueCreationUsesLaunchAuthorizationAfterGraphReplacement(t *testing.T) {
	var gotCreateLabels []string
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		ensureIssueLabelsFn: func(_ context.Context, _ *GitHubRepoRef, labels []string) error {
			require.Equal(t, []string{"bug"}, labels)
			return nil
		},
		createIssueFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
			gotCreateLabels = append([]string(nil), req.Labels...)
			return &GitHubIssue{Number: 212, URL: "https://github.com/example/runtime/issues/212", Title: req.Title, State: "open", Labels: req.Labels}, nil
		},
	}
	fixture, newCausalContext, _ := newAutomationGitHubIssueDedupHarness(t, provider)
	ctx := newCausalContext("launch-safe-after-save")
	replaced := replaceAutomationGitHubIssueGraph(t, fixture)
	fixture.task.CreatedVia = persistence.AutomationCompilerTaskCreatedVia(fixture.definition.Automation.ID, "bug_finder")
	err := fixture.stores.Fixtures.SetTaskCreationOrigin(context.Background(), fixture.task.ID, fixture.task.CreatedVia)
	require.NoError(t, err)
	activityKey := githubIssueCreationActivityKey(ctx, &GitHubRepoRef{FullName: "example/runtime"}, githubCreateIssueRuntimeInput{
		Title: "Launch-safe bug", Body: "## Summary\nA user-visible bug.", Labels: []string{"bug"},
	})
	llmSvc := &LLMService{automationRepo: fixture.repo, githubIssueRuntime: provider, projectRepo: fixture.stores.Projects, taskRepo: fixture.taskRepo}
	runtime := llmSvc.AutomationGitHubRuntimeTools(ctx, fixture.task, gitHubIssueRuntimeToolDefs(true))
	require.NotNil(t, runtime)
	output, handled, isErr, err := runtime.Executor(ctx, "github_create_issue", json.RawMessage(`{"title":"Launch-safe bug","body":"## Summary\nA user-visible bug."}`))
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, isErr)
	require.Contains(t, output, `"Number":212`)
	require.Equal(t, []string{"bug"}, gotCreateLabels)
	assertAutomationGitHubIssueProjectionForDefinition(t, fixture, replaced, 212, activityKey)
}

func TestMaintainedGitHubSDLCAppliesFinderCategoryLabels(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := testOrgContext(t)
	tests := map[string][]string{
		"vision_suggestions":  {"feature", "suggestion"},
		"bug_finder":          {"bug"},
		"optimization_finder": {"performance"},
		"redundancy_finder":   {"duplication"},
	}
	for nodeKey, expected := range tests {
		t.Run(nodeKey, func(t *testing.T) {
			node := automationNodeByKey(t, fixture.definition, nodeKey)
			binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: node.ID}
			boundCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}})
			req := &githubCreateIssueRuntimeInput{Title: "Readable finding", Body: "Readable body"}
			authorized, err := applyAutomationGitHubIssueConfiguration(boundCtx, githubIssueRuntimeOptions{ProjectID: fixture.project.ID, AutomationRepo: fixture.repo}, req)
			require.NoError(t, err)
			require.True(t, authorized)
			require.Equal(t, expected, req.Labels, "maintained finder category must remain visible on the GitHub issue")
		})
	}
}

func TestMaintainedGitHubSDLCCategoryLabelsAreProvisionedAndVerified(t *testing.T) {
	tests := []struct {
		name               string
		ensureErr          error
		returnedLabels     []string
		wantErr            string
		wantCreateCalls    int32
		wantProjectionRows int
	}{
		{name: "required label is visible", returnedLabels: []string{"bug"}, wantCreateCalls: 1, wantProjectionRows: 1},
		{name: "provisioning failure prevents creation", ensureErr: errors.New("label permission denied"), wantErr: "ensuring GitHub issue labels", wantCreateCalls: 0},
		{name: "provider omits required label", returnedLabels: []string{}, wantErr: "missing required category labels", wantCreateCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
			ctx := testOrgContext(t)
			projectRepo := fixture.stores.Projects
			fixture.project.RepoURL = "https://github.com/example/runtime.git"
			require.NoError(t, projectRepo.Update(ctx, &fixture.project))
			bugFinder := automationNodeByKey(t, fixture.definition, "bug_finder")
			invocationID := persistence.NewID()
			require.NoError(t, fixture.stores.Fixtures.SeedAutomationInvocation(ctx, models.AutomationInvocation{ID: invocationID, ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, TriggerNodeID: bugFinder.ID, TriggerResourceID: fixture.schedule.ID, OccurrenceKey: "labels:" + tt.name, TriggerResourceType: "manual", Status: models.AutomationInvocationRunning}))
			execution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: "category label test"}
			require.NoError(t, fixture.stores.Executions.Create(ctx, &execution))
			binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID,
				InvocationID: invocationID, NodeID: bugFinder.ID}
			boundCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}})
			boundCtx = withAutomationExecution(boundCtx, fixture.task.ID, execution.ID)

			var ensureCalls, createCalls atomic.Int32
			provider := &fakeGitHubIssueRuntimeProvider{
				resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
					return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
				},
				ensureIssueLabelsFn: func(_ context.Context, _ *GitHubRepoRef, labels []string) error {
					ensureCalls.Add(1)
					require.Equal(t, []string{"bug"}, labels)
					return tt.ensureErr
				},
				createIssueFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
					createCalls.Add(1)
					require.Equal(t, []string{"bug"}, req.Labels)
					return &GitHubIssue{Number: 188, URL: "https://github.com/example/runtime/issues/188", Title: req.Title,
						State: "open", Labels: tt.returnedLabels}, nil
				},
			}
			handlers := buildGitHubIssueRuntimeHandlers(githubIssueRuntimeOptions{ProjectID: fixture.project.ID,
				ProjectRepo: projectRepo, TaskRepo: fixture.taskRepo, AutomationRepo: fixture.repo, GitHub: provider})
			output, err := handlers["github_create_issue"](boundCtx, json.RawMessage(`{"title":"Readable bug finding","body":"## Summary\\nA user-visible problem."}`))
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Empty(t, output)
			} else {
				require.NoError(t, err)
				require.Contains(t, output, `"Number":188`)
			}
			require.Equal(t, int32(1), ensureCalls.Load())
			require.Equal(t, tt.wantCreateCalls, createCalls.Load())
			var projectionRows int
			{
				value, err := fixture.stores.Fixtures.CountMatchingActivities(testOrgContext(t), storefixture.ActivityMatch{ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, Type: "create_github_issue", Status: "completed"})
				require.NoError(t, err)
				projectionRows = value
			}
			require.Equal(t, tt.wantProjectionRows, projectionRows)
		})
	}
}

func TestAutomationGitHubIssueCreationDoesNotReadExistingIssuesForDeduplication(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	fixture.project.RepoURL = "https://github.com/example/runtime.git"
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))
	bugFinder := automationNodeByKey(t, fixture.definition, "bug_finder")
	invocation, _, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	execution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: "safe issue creation"}
	require.NoError(t, fixture.stores.Executions.Create(ctx, &execution))
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID,
		InvocationID: invocation.ID, NodeID: bugFinder.ID}
	ctx = WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}})
	ctx = withAutomationExecution(ctx, fixture.task.ID, execution.ID)

	var lookupCalls atomic.Int32
	var createCalls atomic.Int32
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		getIssueFn: func(context.Context, *GitHubRepoRef, int) (*GitHubIssue, error) {
			lookupCalls.Add(1)
			return nil, errors.New("existing issue read is forbidden during issue creation")
		},
		listMyIssuesFn: func(context.Context, *GitHubRepoRef) (*GitHubAuthenticatedUser, []GitHubIssue, error) {
			lookupCalls.Add(1)
			return nil, nil, errors.New("existing issue list is forbidden during issue creation")
		},
		listAssignedIssuesFn: func(context.Context, *GitHubRepoRef, string) ([]GitHubIssue, error) {
			lookupCalls.Add(1)
			return nil, errors.New("assigned issue list is forbidden during issue creation")
		},
		createIssueFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
			createCalls.Add(1)
			return &GitHubIssue{Number: 88, URL: "https://github.com/example/runtime/issues/88", Title: req.Title, State: "open"}, nil
		},
	}
	handlers := buildGitHubIssueRuntimeHandlers(githubIssueRuntimeOptions{ProjectID: fixture.project.ID, ProjectRepo: projectRepo,
		TaskRepo: fixture.taskRepo, AutomationRepo: fixture.repo, GitHub: provider})

	output, err := handlers["github_create_issue"](ctx, json.RawMessage(`{"title":"Safe duplicate boundary","body":"body"}`))
	require.NoError(t, err)
	require.Contains(t, output, `"Number":88`)
	require.Zero(t, lookupCalls.Load(), "Automation duplicate protection must not read existing GitHub issues")
	require.Equal(t, int32(1), createCalls.Load())
}

func TestAutomationGitHubIssueCreationSerializesLocalDedupAcrossExecutions(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	fixture.project.RepoURL = "https://github.com/example/runtime.git"
	fixture.project.RepoPath = t.TempDir()
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))
	bugFinder := automationNodeByKey(t, fixture.definition, "bug_finder")

	newCausalContext := func(occurrence string) context.Context {
		t.Helper()
		invocationID := persistence.NewID()
		require.NoError(t, fixture.stores.Fixtures.SeedAutomationInvocation(ctx, models.AutomationInvocation{ID: invocationID, ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, TriggerNodeID: bugFinder.ID, TriggerResourceID: fixture.schedule.ID, OccurrenceKey: occurrence, TriggerResourceType: "schedule", Status: models.AutomationInvocationRunning}))
		execution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: occurrence}
		require.NoError(t, fixture.stores.Executions.Create(ctx, &execution))
		binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID,
			InvocationID: invocationID, NodeID: bugFinder.ID}
		value := WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}})
		return withAutomationExecution(value, fixture.task.ID, execution.ID)
	}
	firstCtx := newCausalContext("concurrent-first")
	secondCtx := newCausalContext("concurrent-second")

	createStarted := make(chan struct{})
	releaseCreate := make(chan struct{})
	var createCalls, getIssueCalls, addLabelCalls atomic.Int32
	var issueHasBugLabel, denyLabelRepair, omitRepairedLabel atomic.Bool
	provider := &fakeGitHubIssueRuntimeProvider{
		resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
		},
		createIssueFn: func(_ context.Context, _ *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
			if createCalls.Add(1) == 1 {
				close(createStarted)
			}
			<-releaseCreate
			issueHasBugLabel.Store(true)
			return &GitHubIssue{Number: 88, URL: "https://github.com/example/runtime/issues/88", Title: req.Title, State: "open", Labels: req.Labels}, nil
		},
		getIssueFn: func(_ context.Context, _ *GitHubRepoRef, issueNumber int) (*GitHubIssue, error) {
			getIssueCalls.Add(1)
			require.Equal(t, 88, issueNumber)
			labels := []string{}
			if issueHasBugLabel.Load() {
				labels = []string{"bug"}
			}
			return &GitHubIssue{Number: 88, URL: "https://github.com/example/runtime/issues/88", Title: "Concurrent duplicate", State: "open", Labels: labels}, nil
		},
		addLabelsFn: func(_ context.Context, _ *GitHubRepoRef, issueNumber int, labels []string) error {
			addLabelCalls.Add(1)
			require.Equal(t, 88, issueNumber)
			require.Equal(t, []string{"bug"}, labels)
			if denyLabelRepair.Load() {
				return errors.New("label repair denied")
			}
			if !omitRepairedLabel.Load() {
				issueHasBugLabel.Store(true)
			}
			return nil
		},
	}
	handlers := buildGitHubIssueRuntimeHandlers(githubIssueRuntimeOptions{ProjectID: fixture.project.ID, ProjectRepo: projectRepo,
		TaskRepo: fixture.taskRepo, AutomationRepo: fixture.repo, GitHub: provider})
	input := json.RawMessage(`{"title":"Concurrent duplicate","body":"first body"}`)
	type result struct {
		output string
		err    error
	}
	firstResult := make(chan result, 1)
	go func() {
		output, err := handlers["github_create_issue"](firstCtx, input)
		firstResult <- result{output: output, err: err}
	}()
	select {
	case <-createStarted:
	case <-time.After(time.Second):
		t.Fatal("first execution did not enter GitHub issue creation")
	}

	secondOutput, secondErr := handlers["github_create_issue"](secondCtx, json.RawMessage(`{"title":"Concurrent duplicate","body":"second body"}`))
	require.ErrorContains(t, secondErr, "already checking or creating")
	require.Empty(t, secondOutput)
	close(releaseCreate)
	first := <-firstResult
	require.NoError(t, first.err)
	require.Contains(t, first.output, `"Number":88`)
	require.Equal(t, int32(1), createCalls.Load(), "concurrent Automation runs must create one canonical issue")

	issueHasBugLabel.Store(false) // Simulate the category label being removed after the first successful creation.
	duplicateOutput, duplicateErr := handlers["github_create_issue"](secondCtx, json.RawMessage(`{"title":"Concurrent duplicate","body":"retry body"}`))
	require.NoError(t, duplicateErr)
	require.Contains(t, duplicateOutput, `"Number":88`)
	require.Contains(t, duplicateOutput, `"URL":"https://github.com/example/runtime/issues/88"`)
	require.Contains(t, duplicateOutput, `"Labels":["bug"]`)
	require.Contains(t, duplicateOutput, `"reused":true`)
	require.Equal(t, int32(1), createCalls.Load(), "local deduplication must reuse the canonical issue instead of creating another")
	require.Equal(t, int32(1), addLabelCalls.Load(), "reuse must restore a missing required category label")
	require.Equal(t, int32(2), getIssueCalls.Load(), "reuse must read before repair and refetch to confirm the label")

	issueHasBugLabel.Store(false)
	denyLabelRepair.Store(true)
	failedOutput, failedErr := handlers["github_create_issue"](newCausalContext("failed-label-repair"), input)
	require.ErrorContains(t, failedErr, "label repair denied")
	require.Empty(t, failedOutput, "unconfirmed labels must not report successful issue reuse")
	require.Equal(t, int32(1), createCalls.Load(), "failed label repair must not create another issue")
	require.Equal(t, int32(2), addLabelCalls.Load())
	require.Equal(t, int32(3), getIssueCalls.Load(), "failed repair stops before a confirmation fetch")

	denyLabelRepair.Store(false)
	omitRepairedLabel.Store(true)
	unconfirmedOutput, unconfirmedErr := handlers["github_create_issue"](newCausalContext("unconfirmed-label-repair"), input)
	require.ErrorContains(t, unconfirmedErr, "missing required category labels after repair")
	require.Empty(t, unconfirmedOutput, "a successful label API call is insufficient without confirmed issue labels")
	require.Equal(t, int32(1), createCalls.Load(), "unconfirmed label repair must not create another issue")
	require.Equal(t, int32(3), addLabelCalls.Load())
	require.Equal(t, int32(5), getIssueCalls.Load(), "unconfirmed repair must perform the post-mutation confirmation fetch")
}

func TestAutomationObservabilityRecordsSafeLifecycleAndGraphMetrics(t *testing.T) {
	automationobs.ResetForTest()
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	registration := NewAutomationRegistrationService(fixture.repo, NewAutomationAdapterRegistry())
	_, _, err := registration.Register(ctx, AutomationRegistrationRequest{ProjectID: fixture.project.ID, AdapterKey: "unsupported", StableKey: "invalid", Resources: []models.AutomationResourceBinding{{}}})
	require.Error(t, err)

	now := time.Now().UTC()
	next := fixture.schedule.ComputeNextRun(now)
	invocation, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, now, next)
	require.NoError(t, err)
	require.NotNil(t, invocation)
	require.NotNil(t, dispatch)

	producer := automationNodeByKey(t, fixture.definition, "vision_suggestions")
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, InvocationID: invocation.ID, NodeID: producer.ID}
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		WorkItemKey: "observability:item", ActivityKey: "observability:activity", ActivityType: "test", ActivityStatus: models.AutomationActivityRunning,
		EventKey: "observability:bad-transition", ToNodeID: "missing-node", Transition: models.AutomationTransitionEntered,
	})
	require.Error(t, err)

	graph, err := NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, now)
	require.NoError(t, err)
	require.NotNil(t, graph)

	drafts := NewAutomationDraftService(fixture.repo, NewAutomationAdapterRegistry())
	blank, err := drafts.BlankCandidate(AutomationAdapterVisionDriver)
	require.NoError(t, err)
	planner := NewAutomationSaveValidator(NewAutomationAdapterRegistry(), drafts)
	compiler := NewAutomationCompiler(fixture.repo, NewTaskService(fixture.taskRepo, fixture.stores.Attachments, nil), fixture.taskRepo, fixture.schedRepo, planner)
	plan, _, err := compiler.PreviewSave(ctx, fixture.project.ID, blank)
	require.NoError(t, err)
	require.NotEmpty(t, plan.Validation)

	metrics := automationobs.Snapshot()
	for _, name := range []string{
		"automation.registration.validation_failure",
		"automation.invocation.created",
		"automation.transition.append_failure",
		"automation.save.validation_failure",
		"automation.graph.query_duration_ms",
		"automation.graph.payload_bytes",
	} {
		require.Greater(t, metrics[name].Count, uint64(0), "missing local metric %s", name)
	}
	require.Greater(t, metrics["automation.graph.payload_bytes"].Max, int64(0))
}

func TestAutomationLiveTaskRetryReplacesEarlierFailedDispatchState(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	producer := automationNodeByKey(t, fixture.definition, "vision_suggestions")
	newInvocationBinding := func(occurrence string) models.AutomationBinding {
		t.Helper()
		invocationID := persistence.NewID()
		require.NoError(t, fixture.stores.Fixtures.SeedAutomationInvocation(ctx, models.AutomationInvocation{ID: invocationID, ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, TriggerNodeID: producer.ID, TriggerResourceID: fixture.schedule.ID, OccurrenceKey: occurrence, TriggerResourceType: "schedule", Status: models.AutomationInvocationRunning}))
		return models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID,
			InvocationID: invocationID, NodeID: producer.ID}
	}
	failedBinding := newInvocationBinding("retry:failed")
	const (
		failedActivityID    = "ffffffffffffffffffffffffffffffff"
		completedActivityID = "00000000000000000000000000000000"
	)
	sameStartedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, fixture.stores.Fixtures.SeedAutomationActivity(ctx, models.AutomationActivity{ID: failedActivityID, ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: producer.ID, InvocationID: failedBinding.InvocationID, ActivityKey: "retry:failed", ActivityType: "task_execution", Status: models.AutomationActivityFailed, StartedAt: sameStartedAt, CompletedAt: &sameStartedAt}, []models.AutomationActivityResource{{ResourceType: "task", ResourceID: fixture.task.ID, Relation: "subject"}}))
	completedBinding := newInvocationBinding("retry:completed")
	require.NoError(t, fixture.stores.Fixtures.SeedAutomationActivity(ctx, models.AutomationActivity{ID: completedActivityID, ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: producer.ID, InvocationID: completedBinding.InvocationID, ActivityKey: "retry:completed", ActivityType: "task_execution", Status: models.AutomationActivityCompleted, StartedAt: sameStartedAt, CompletedAt: &sameStartedAt}, []models.AutomationActivityResource{{ResourceType: "task", ResourceID: fixture.task.ID, Relation: "subject"}}))
	require.NoError(t, fixture.stores.Fixtures.SetLiveAutomationActivity(ctx, completedActivityID, fixture.task.ID))

	graph, err := NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now())
	require.NoError(t, err)
	for _, node := range graph.Nodes {
		if node.ID != producer.ID {
			continue
		}
		require.Zero(t, node.Counts.Failed, "a successful retry of the same task must replace its earlier failed dispatch state")
		require.Equal(t, 1, node.Counts.CompletedRecently)
		require.Equal(t, "recently_completed", node.DisplayState)
	}

	cards, err := NewAutomationGraphService(fixture.repo).List(ctx, fixture.project.ID)
	require.NoError(t, err)
	require.Len(t, cards, 1)
	require.Equal(t, models.AutomationNodeCounts{CompletedRecently: 1}, cards[0].Counts, "portfolio cards must expose current operational state separately from graph topology")
}

func TestAutomationLiveWorkItemSuccessReplacesEarlierFailedActivityState(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	implementation := automationNodeByKey(t, fixture.definition, "implementation")
	workItemID := "feedfacefeedfacefeedfacefeedface"
	failedActivityID := "feedfacefeedfacefeedfacefeedfac1"
	completedActivityID := "feedfacefeedfacefeedfacefeedfac2"
	completedAt := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, fixture.stores.Fixtures.SeedAutomationWorkItem(ctx, models.AutomationWorkItem{ID: workItemID, ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, OriginVersionID: fixture.definition.Version.ID, WorkItemKey: "github:example/repo:issue:99", Kind: "github_issue", Title: "Issue 99", Status: models.AutomationWorkItemCompleted}))
	require.NoError(t, fixture.stores.Fixtures.SeedAutomationActivity(ctx, models.AutomationActivity{ID: failedActivityID, ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: implementation.ID, WorkItemID: workItemID, ActivityKey: "issue:99:failed", ActivityType: "task_execution", Status: models.AutomationActivityFailed, StartedAt: completedAt, CompletedAt: &completedAt, ErrorMessage: "oauth expired"}, nil))
	require.NoError(t, fixture.stores.Fixtures.SeedAutomationActivity(ctx, models.AutomationActivity{ID: completedActivityID, ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: implementation.ID, WorkItemID: workItemID, ActivityKey: "issue:99:completed", ActivityType: "implementation_task", Status: models.AutomationActivityCompleted, StartedAt: completedAt, CompletedAt: &completedAt}, nil))
	require.NoError(t, fixture.stores.Fixtures.SetLiveAutomationActivity(ctx, completedActivityID, ""))

	graph, err := NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now())
	require.NoError(t, err)
	for _, node := range graph.Nodes {
		if node.ID != implementation.ID {
			continue
		}
		require.Zero(t, node.Counts.Failed, "a later successful work-item activity must replace the earlier failed activity for the same node")
		require.Equal(t, 1, node.Counts.CompletedRecently)
		require.Equal(t, "recently_completed", node.DisplayState)
	}
	cards, err := NewAutomationGraphService(fixture.repo).List(ctx, fixture.project.ID)
	require.NoError(t, err)
	require.Len(t, cards, 1)
	require.Equal(t, models.AutomationNodeCounts{CompletedRecently: 1}, cards[0].Counts, "portfolio cards must expose current operational state separately from graph topology")
}

func TestAutomationLiveDisplayStatePrecedencePreservesMixedCounters(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	approval := automationNodeByKey(t, fixture.definition, "approval")
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: approval.ID}
	cases := []struct {
		key        string
		transition models.AutomationTransitionState
		activity   models.AutomationActivityStatus
	}{
		{key: "running", transition: models.AutomationTransitionEntered, activity: models.AutomationActivityRunning},
		{key: "position-only-running", transition: models.AutomationTransitionEntered, activity: models.AutomationActivityCompleted},
		{key: "waiting", transition: models.AutomationTransitionWaiting, activity: models.AutomationActivityRunning},
		{key: "blocked", transition: models.AutomationTransitionBlocked, activity: models.AutomationActivityCompleted},
		{key: "failed", transition: models.AutomationTransitionFailed, activity: models.AutomationActivityFailed},
		{key: "completed", transition: models.AutomationTransitionCompleted, activity: models.AutomationActivityCompleted},
	}
	for _, tc := range cases {
		_, _, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
			Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
			WorkItemKey: "mixed:" + tc.key, ActivityKey: "mixed:" + tc.key, ActivityType: "test", ActivityStatus: tc.activity,
			EventKey: "mixed:" + tc.key, ToNodeID: approval.ID, Transition: tc.transition,
		})
		require.NoError(t, err)
	}
	invocation, _, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, time.Now().UTC(), fixture.schedule.ComputeNextRun(time.Now().UTC()))
	require.NoError(t, err)
	invocationBinding := binding
	invocationBinding.InvocationID = invocation.ID
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{invocationBinding}}, Binding: invocationBinding,
		ActivityKey: "mixed:invocation-only-failure", ActivityType: "test", ActivityStatus: models.AutomationActivityFailed,
	})
	require.NoError(t, err)
	graph, err := NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now())
	require.NoError(t, err)
	for _, node := range graph.Nodes {
		if node.ID != approval.ID {
			continue
		}
		require.Equal(t, 2, node.Counts.Running, "a waiting work item must not also remain counted as running activity")
		require.Equal(t, 1, node.Counts.Waiting, "one waiting work item must have exactly one precedence-selected state")
		require.Equal(t, 1, node.Counts.Blocked)
		require.Equal(t, 2, node.Counts.Failed, "one failed work item must count once while an invocation-only failure remains visible")
		require.Equal(t, 1, node.Counts.CompletedRecently, "active, waiting, blocked, or failed work must not also appear recently completed")
		require.Equal(t, "failed", node.DisplayState)
	}
	cards, err := NewAutomationGraphService(fixture.repo).List(ctx, fixture.project.ID)
	require.NoError(t, err)
	require.Len(t, cards, 1)
	require.Equal(t, models.AutomationNodeCounts{Running: 2, Waiting: 1, Blocked: 1, Failed: 2, CompletedRecently: 1}, cards[0].Counts, "portfolio cards must expose current operational state separately from graph topology")
}

func TestAutomationLiveDisplayStateShowsRunningWhenMixedWithWaiting(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	approval := automationNodeByKey(t, fixture.definition, "approval")
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: approval.ID}
	_, _, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		WorkItemKey: "mixed-display:waiting", ActivityKey: "mixed-display:waiting", ActivityType: "test", ActivityStatus: models.AutomationActivityRunning,
		EventKey: "mixed-display:waiting", ToNodeID: approval.ID, Transition: models.AutomationTransitionWaiting,
	})
	require.NoError(t, err)
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		WorkItemKey: "mixed-display:running", ActivityKey: "mixed-display:running", ActivityType: "test", ActivityStatus: models.AutomationActivityRunning,
		EventKey: "mixed-display:running", ToNodeID: approval.ID, Transition: models.AutomationTransitionEntered,
	})
	require.NoError(t, err)

	graph, err := NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now())
	require.NoError(t, err)
	for _, node := range graph.Nodes {
		if node.ID != approval.ID {
			continue
		}
		require.Equal(t, 1, node.Counts.Running)
		require.Equal(t, 1, node.Counts.Waiting)
		require.Equal(t, "running", node.DisplayState)
		return
	}
	t.Fatalf("approval node not found")
}

func TestAutomationExternalRefreshValidatesIdentityWithoutLoadingDefinition(t *testing.T) {
	fixture, counter := newCountingAutomationRuntimeFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	pullRequests := fixture.stores.TaskPullRequests
	projectRepo := fixture.stores.Projects
	provider := &fakeAutomationPullRequestProvider{}
	external := NewAutomationExternalStateService(fixture.repo, pullRequests, projectRepo, provider)

	counter.Reset()
	counter.SetEnabled(true)
	_, err := external.Refresh(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
	require.NoError(t, err)
	require.Zero(t, provider.calls, "an Automation with no tracked pull requests must not call GitHub")

	stats := counter.Snapshot()
	require.Equal(t, 1, stats.AutomationIdentityReads)
	require.Zero(t, stats.AutomationGraphReads, "external refresh must not hydrate graph state")
}

func TestAutomationExternalRefreshValidationPreservesMissingProjectAndDraftBehavior(t *testing.T) {
	fixture, counter := newCountingAutomationRuntimeFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	otherProject := models.Project{Name: "External refresh foreign project"}
	require.NoError(t, projectRepo.Create(ctx, &otherProject))
	provider := &fakeAutomationPullRequestProvider{}
	external := NewAutomationExternalStateService(fixture.repo, fixture.stores.TaskPullRequests, projectRepo, provider)

	assertNotFoundWithoutGitHub := func(name, projectID, automationID string) {
		t.Helper()
		counter.Reset()
		counter.SetEnabled(true)
		_, err := external.Refresh(ctx, projectID, automationID, time.Now().UTC())
		require.EqualError(t, err, "automation not found", name)
		require.Zero(t, provider.calls, name+" must not call GitHub")
		require.Equal(t, 1, counter.Snapshot().Requests, name+" must stop after the project-scoped identity lookup")
		require.Equal(t, 1, counter.Snapshot().AutomationIdentityReads)
	}

	assertNotFoundWithoutGitHub("missing automation", fixture.project.ID, "missing-automation")
	assertNotFoundWithoutGitHub("project-mismatched automation", otherProject.ID, fixture.definition.Automation.ID)

	counter.Reset()
	provider.calls = 0
	counter.SetEnabled(true)
	err := fixture.stores.Fixtures.SetAutomationPublishedVersion(ctx, fixture.definition.Automation.ID, "")
	require.NoError(t, err)
	_, err = external.Refresh(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
	require.NoError(t, err, "an unpublished Automation must remain refreshable")
	require.Zero(t, provider.calls, "an unpublished Automation without tracked pulls must not call GitHub")
	require.Zero(t, counter.Snapshot().AutomationGraphReads, "unpublished refresh must not hydrate graph state")
}

func TestAutomationExternalRefreshClosedPullRequestWithoutMergeReconcilesFailure(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	fixture.project.RepoURL = "https://github.com/example/runtime"
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))

	openPR := automationNodeByKey(t, fixture.definition, "open_pr")
	review := automationNodeByKey(t, fixture.definition, "review")
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: openPR.ID}
	_, _, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		WorkItemKey: "github:example/runtime:issue:77", ActivityKey: "github:example/runtime:pull:77:open",
		ActivityType: "open_pull_request", ActivityStatus: models.AutomationActivityCompleted,
		Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: fixture.task.ID}, {ResourceType: "pull_request", ResourceID: "github:example/runtime:pull:77"}},
		EventKey:  "github:example/runtime:pull:77:review", FromNodeID: openPR.ID, ToNodeID: review.ID, Transition: models.AutomationTransitionWaiting,
	})
	require.NoError(t, err)

	pullRequests := fixture.stores.TaskPullRequests
	record := models.TaskPullRequest{TaskID: fixture.task.ID, PRNumber: 77, PRURL: "https://github.com/example/runtime/pull/77", PRState: "open"}
	require.NoError(t, pullRequests.Upsert(ctx, &record))
	now := time.Now().UTC().Truncate(time.Second)
	err = fixture.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, fixture.task.ID, now.Add(-time.Hour))
	require.NoError(t, err)

	provider := &fakeAutomationPullRequestProvider{pull: GitHubPullRequest{Number: 77, URL: record.PRURL, State: "closed"}}
	external := NewAutomationExternalStateService(fixture.repo, pullRequests, projectRepo, provider)
	_, err = external.Refresh(ctx, fixture.project.ID, fixture.definition.Automation.ID, now)
	require.NoError(t, err)
	require.Equal(t, 1, provider.calls)
	stored, err := pullRequests.GetByTaskID(ctx, fixture.task.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", stored.PRState, "closed but unmerged pull requests must remain closed")
	require.NotZero(t, fixture.matchingActivities(t, storefixture.ActivityMatch{AutomationID: fixture.definition.Automation.ID, Type: "pull_request_state", Status: "failed"}), "closed pull requests must project a failed state")
	require.Zero(t, fixture.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: fixture.definition.Automation.ID, Status: "completed"}), "closed but unmerged pull requests must not complete their work item")
}

func TestAutomationExternalRefreshAndLiveLoadDefinitionOnce(t *testing.T) {
	fixture, counter := newCountingAutomationRuntimeFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	pullRequests := fixture.stores.TaskPullRequests
	projectRepo := fixture.stores.Projects
	external := NewAutomationExternalStateService(fixture.repo, pullRequests, projectRepo, &fakeAutomationPullRequestProvider{})
	graphService := NewAutomationGraphService(fixture.repo)

	counter.Reset()
	counter.SetEnabled(true)
	_, err := external.Refresh(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
	require.NoError(t, err)
	graph, err := graphService.GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now().UTC())
	require.NoError(t, err)
	require.NotNil(t, graph)
	require.Len(t, graph.Nodes, len(fixture.definition.Nodes), "manual Live rendering must retain the complete graph")
	require.Len(t, graph.Edges, len(fixture.definition.Edges), "manual Live rendering must retain the complete graph")
	for _, expected := range fixture.definition.Nodes {
		var found *models.AutomationLiveNode
		for i := range graph.Nodes {
			if graph.Nodes[i].ID == expected.ID {
				found = &graph.Nodes[i]
				break
			}
		}
		require.NotNil(t, found, "manual Live rendering must retain node %s", expected.NodeKey)
		require.Equal(t, expected.ConfigJSON, found.ConfigJSON, "manual Live rendering must retain node configuration %s", expected.NodeKey)
	}
	require.Len(t, graph.Resources, len(fixture.definition.Resources), "manual Live rendering must retain definition resources")
	for _, expected := range fixture.definition.Resources {
		found := false
		for _, resource := range graph.Resources {
			if resource.NodeID == expected.NodeID && resource.ResourceType == expected.ResourceType && resource.ResourceID == expected.ResourceID && resource.Relation == expected.Relation {
				found = true
				break
			}
		}
		require.True(t, found, "manual Live rendering must retain resource %s/%s", expected.ResourceType, expected.ResourceID)
	}
	require.Equal(t, 1, counter.Snapshot().AutomationDefinitionNodeReads, "manual refresh validation plus Live rendering must hydrate the full graph once")
}

type fakeAutomationPullRequestProvider struct {
	calls        int
	resolveCalls int
	resolvedURL  string
	resolvedPath string
	pull         GitHubPullRequest
	err          error
}

func (f *fakeAutomationPullRequestProvider) ResolveRepo(_ context.Context, repoURL, repoPath string) (*GitHubRepoRef, error) {
	f.resolveCalls++
	f.resolvedURL = repoURL
	f.resolvedPath = repoPath
	return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
}

func (f *fakeAutomationPullRequestProvider) GlobalAPIEndpoint(context.Context) string { return "" }

func (f *fakeAutomationPullRequestProvider) GetPullRequest(context.Context, *GitHubRepoRef, int) (*GitHubPullRequest, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	pull := f.pull
	return &pull, nil
}

func seedAutomationExternalRefreshBenchmark(tb testing.TB, db *teststores.Env, nodeCount int) (string, string) {
	tb.Helper()
	ctx := context.Background()
	project := models.Project{Name: fmt.Sprintf("External refresh benchmark %d nodes", nodeCount)}
	if err := db.Projects.Create(ctx, &project); err != nil {
		tb.Fatalf("create benchmark project: %v", err)
	}
	automationID := persistence.NewID()
	versionID := persistence.NewID()
	require.NoError(tb, db.Fixtures.SeedAutomation(ctx, models.Automation{ID: automationID, ProjectID: project.ID, StableKey: fmt.Sprintf("benchmark/%d", nodeCount), Name: "External refresh benchmark", AutomationType: "custom", LifecycleState: "active"}))
	require.NoError(tb, db.Fixtures.SeedAutomationVersion(ctx, models.AutomationVersion{ID: versionID, ProjectID: project.ID, AutomationID: automationID, Version: 1, State: "published", Source: "bootstrap", AdapterKey: "custom"}))
	nodeIDs := make([]string, nodeCount)
	configJSON := fmt.Sprintf(`{"payload":"%s"}`, strings.Repeat("x", 4096))
	for i := range nodeIDs {
		nodeIDs[i] = persistence.NewID()
		require.NoError(tb, db.Fixtures.SeedAutomationNode(ctx, models.AutomationNode{ID: nodeIDs[i], ProjectID: project.ID, AutomationID: automationID, VersionID: versionID, NodeKey: fmt.Sprintf("node-%d", i), Name: fmt.Sprintf("Benchmark node %d", i), NodeType: "agent_task", Role: "task", ConfigJSON: configJSON, PositionX: float64(i)}))
	}
	for i := 1; i < len(nodeIDs); i++ {
		require.NoError(tb, db.Fixtures.SeedAutomationEdge(ctx, models.AutomationEdge{ProjectID: project.ID, AutomationID: automationID, VersionID: versionID, SourceNodeID: nodeIDs[i-1], TargetNodeID: nodeIDs[i], EdgeKey: fmt.Sprintf("edge-%d", i), Label: "next", DisplayOrder: i}))
	}
	require.NoError(tb, db.Fixtures.SetAutomationPublishedVersion(ctx, automationID, versionID))
	return project.ID, automationID
}

func BenchmarkOptimizationAutomationExternalRefreshDefinitionLoad(b *testing.B) {
	for _, nodeCount := range []int{10, 50} {
		b.Run(fmt.Sprintf("%d_nodes", nodeCount), func(b *testing.B) {
			db := teststores.New(b)
			projectID, automationID := seedAutomationExternalRefreshBenchmark(b, db, nodeCount)
			repo := db.Automations

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if exists, err := repo.Exists(context.Background(), projectID, automationID); err != nil {
					b.Fatal(err)
				} else if !exists {
					b.Fatal("benchmark automation unexpectedly missing")
				}
			}
		})
	}
}

type automationExternalRefreshBenchmarkFixture struct {
	projectID     string
	automationID  string
	taskID        string
	pullRequestID string
}

func seedAutomationExternalRefreshEndToEndFixture(tb testing.TB, db *teststores.Env, nodeCount int) automationExternalRefreshBenchmarkFixture {
	tb.Helper()
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	projectID, automationID := seedAutomationExternalRefreshBenchmark(tb, db, nodeCount)
	project, err := db.Projects.GetByID(ctx, projectID)
	require.NoError(tb, err)
	project.RepoURL = "https://github.com/example/runtime"
	require.NoError(tb, db.Projects.Update(ctx, project))
	definition, err := db.Automations.GetDefinition(ctx, projectID, automationID)
	require.NoError(tb, err)
	var nodeID string
	for _, node := range definition.Nodes {
		if node.NodeKey == "node-0" {
			nodeID = node.ID
		}
	}
	require.NotEmpty(tb, nodeID)
	versionID := definition.Version.ID
	task := models.Task{ProjectID: projectID, Title: "External refresh benchmark task", Category: models.CategoryActive, Priority: 1, Status: models.StatusPending, Prompt: "benchmark external refresh"}
	if err := db.Tasks.Create(ctx, &task); err != nil {
		tb.Fatalf("create benchmark task: %v", err)
	}
	pull := models.TaskPullRequest{TaskID: task.ID, PRNumber: 7, PRURL: "https://github.com/example/runtime/pull/7", PRState: "open"}
	pullRepo := db.TaskPullRequests
	if err := pullRepo.Upsert(ctx, &pull); err != nil {
		tb.Fatalf("create benchmark pull request: %v", err)
	}
	automationRepo := db.Automations
	binding := models.AutomationBinding{AutomationID: automationID, VersionID: versionID, NodeID: nodeID}
	if _, _, err := automationRepo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: projectID, Bindings: []models.AutomationBinding{binding}}, Binding: binding,
		WorkItemKey: "benchmark:external-refresh", ActivityKey: "benchmark:external-refresh:pull",
		ActivityType: "open_pull_request", ActivityStatus: models.AutomationActivityCompleted,
		Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: task.ID}, {ResourceType: "pull_request", ResourceID: "github:example/runtime:pull:7"}},
	}); err != nil {
		tb.Fatalf("seed benchmark Automation activity: %v", err)
	}
	return automationExternalRefreshBenchmarkFixture{projectID: projectID, automationID: automationID, taskID: task.ID, pullRequestID: pull.ID}
}

func resetAutomationExternalRefreshBenchmarkPull(tb testing.TB, db *teststores.Env, taskID string, now time.Time) {
	tb.Helper()
	require.NoError(tb, db.Fixtures.SetTaskPullRequestUpdatedAt(tb.Context(), taskID, now.Add(-time.Hour)))
}

func newAutomationExternalRefreshBenchmarkServices(db *teststores.Env, fixture automationExternalRefreshBenchmarkFixture) (*AutomationExternalStateService, *AutomationGraphService, *AutomationReconciler, *fakeAutomationPullRequestProvider) {
	provider := &fakeAutomationPullRequestProvider{pull: GitHubPullRequest{Number: 7, URL: "https://github.com/example/runtime/pull/7", State: "open"}}
	automationRepo := db.Automations
	external := NewAutomationExternalStateService(automationRepo, db.TaskPullRequests, db.Projects, provider)
	graph := NewAutomationGraphService(automationRepo)
	reconciler := NewAutomationReconciler(automationRepo, db.Executions, NewWorkerService(nil, 1, nil))
	reconciler.SetAutomationExternalStateService(external)
	reconciler.SetAutomationLiveViewTracker(NewAutomationLiveViewTracker())
	reconciler.liveViewTracker.MarkViewed(fixture.projectID, fixture.automationID)
	return external, graph, reconciler, provider
}

func BenchmarkOptimizationAutomationExternalRefreshEndToEnd(b *testing.B) {
	for _, nodeCount := range []int{10, 50} {
		b.Run(fmt.Sprintf("%d_nodes", nodeCount), func(b *testing.B) {
			db := teststores.New(b)
			fixture := seedAutomationExternalRefreshEndToEndFixture(b, db, nodeCount)
			now := time.Now().UTC().Truncate(time.Second)
			b.Run("manual", func(b *testing.B) {
				external, graph, _, _ := newAutomationExternalRefreshBenchmarkServices(db, fixture)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					resetAutomationExternalRefreshBenchmarkPull(b, db, fixture.taskID, now)
					b.StartTimer()
					if _, err := external.Refresh(context.Background(), fixture.projectID, fixture.automationID, now); err != nil {
						b.Fatal(err)
					}
					if _, err := graph.GetLive(context.Background(), fixture.projectID, fixture.automationID, now); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("background", func(b *testing.B) {
				external, _, reconciler, _ := newAutomationExternalRefreshBenchmarkServices(db, fixture)
				_ = external
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					resetAutomationExternalRefreshBenchmarkPull(b, db, fixture.taskID, now)
					reconciler.liveViewTracker.MarkViewed(fixture.projectID, fixture.automationID)
					b.StartTimer()
					if err := reconciler.refreshStaleExternalState(context.Background()); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}

func TestAutomationExternalPullRequestRefreshIsExplicitCachedAndReconcilesProjection(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	fixture.project.RepoURL = "https://github.com/example/runtime"
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))

	openPR := automationNodeByKey(t, fixture.definition, "open_pr")
	review := automationNodeByKey(t, fixture.definition, "review")
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: openPR.ID}
	contextValue := models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}
	_, _, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: contextValue, Binding: binding, WorkItemKey: "github:example/runtime:issue:42",
		ActivityKey: "github:example/runtime:pull:7:open", ActivityType: "open_pull_request", ActivityStatus: models.AutomationActivityCompleted,
		Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: fixture.task.ID}, {ResourceType: "pull_request", ResourceID: "github:example/runtime:pull:7"}},
		EventKey:  "github:example/runtime:pull:7:review", FromNodeID: openPR.ID, ToNodeID: review.ID, Transition: models.AutomationTransitionWaiting,
	})
	require.NoError(t, err)

	pullRequests := fixture.stores.TaskPullRequests
	record := models.TaskPullRequest{TaskID: fixture.task.ID, PRNumber: 7, PRURL: "https://github.com/example/runtime/pull/7", PRState: "open"}
	require.NoError(t, pullRequests.Upsert(ctx, &record))
	now := time.Now().UTC().Truncate(time.Second)
	err = fixture.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, fixture.task.ID, now.Add(-time.Hour))
	require.NoError(t, err)

	provider := &fakeAutomationPullRequestProvider{pull: GitHubPullRequest{Number: 7, URL: record.PRURL, State: "closed", Merged: true}}
	external := NewAutomationExternalStateService(fixture.repo, pullRequests, projectRepo, provider)
	visionTrigger := automationNodeByKey(t, fixture.definition, "vision_suggestions")
	err = fixture.stores.Fixtures.SeedAutomationInvocation(ctx, models.AutomationInvocation{ID: persistence.NewID(), ProjectID: fixture.project.ID, AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, TriggerNodeID: visionTrigger.ID, TriggerResourceType: "schedule", TriggerResourceID: fixture.schedule.ID, OccurrenceKey: "external-health", Status: models.AutomationInvocationCompleted, StartedAt: &now, CompletedAt: &now})
	require.NoError(t, err)
	health, err := fixture.repo.RecomputeAutomationHealth(ctx, fixture.project.ID, fixture.definition.Automation.ID, now)
	require.NoError(t, err)
	require.Equal(t, models.AutomationHealthDegraded, health.State)
	require.Contains(t, health.Reason, "stale")
	graph, err := NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, now)
	require.NoError(t, err)
	require.Equal(t, 0, provider.calls, "ordinary graph reads must never call GitHub")
	require.Equal(t, 1, graph.ExternalState.TrackedResources)
	require.True(t, graph.ExternalState.Stale)

	state, err := external.Refresh(ctx, fixture.project.ID, fixture.definition.Automation.ID, now)
	require.NoError(t, err)
	require.Equal(t, fixture.project.RepoURL, provider.resolvedURL)
	require.Empty(t, provider.resolvedPath, "Automation external refresh must not allow Git remote inference")
	require.Equal(t, 1, provider.calls)
	require.False(t, state.Stale)
	stored, err := pullRequests.GetByTaskID(ctx, fixture.task.ID)
	require.NoError(t, err)
	require.Equal(t, "merged", stored.PRState)
	storedAutomation := fixture.automation(t)
	require.Equal(t, models.AutomationHealthHealthy, storedAutomation.HealthState, "successful refresh must persistently clear stale external degradation")
	require.Equal(t, models.AutomationActive, storedAutomation.LifecycleState, "external health evaluation must never change lifecycle")
	var completed int
	{
		value, err := fixture.stores.Fixtures.CountMatchingWorkItems(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), storefixture.WorkItemMatch{AutomationID: fixture.definition.Automation.ID, Status: "completed"})
		require.NoError(t, err)
		completed = value
	}
	require.Equal(t, 1, completed, "merged PR state must advance the persisted Automation projection")

	state, err = external.Refresh(ctx, fixture.project.ID, fixture.definition.Automation.ID, now.Add(30*time.Second))
	require.NoError(t, err)
	require.Equal(t, 1, provider.calls, "a fresh explicit result must be served from the persisted cache")
	require.False(t, state.Stale)

	err = fixture.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, fixture.task.ID, now.Add(-time.Hour))
	require.NoError(t, err)
	provider.err = errors.New("github API request failed (429): rate limit exceeded")
	_, err = external.Refresh(ctx, fixture.project.ID, fixture.definition.Automation.ID, now)
	require.ErrorContains(t, err, "429")
	require.Equal(t, 2, provider.calls, "provider rate-limit failures must not be retried")
	graph, err = NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, now)
	require.NoError(t, err)
	require.True(t, graph.ExternalState.Stale, "a failed external refresh must retain stale persisted freshness")

	fixture.project.RepoURL = ""
	fixture.project.RepoPath = "/projects/example-runtime"
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))
	provider.err = nil
	_, err = external.Refresh(ctx, fixture.project.ID, fixture.definition.Automation.ID, now)
	require.NoError(t, err)
	require.Empty(t, provider.resolvedURL)
	require.Equal(t, fixture.project.RepoPath, provider.resolvedPath, "Automation external refresh must fall back to the project's local Git remote")
}

func TestAutomationReconcilerRefreshesStaleExternalPullRequestStateInBackground(t *testing.T) {
	fixture, counter := newCountingAutomationRuntimeFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	fixture.project.RepoURL = "https://github.com/example/runtime"
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))

	openPR := automationNodeByKey(t, fixture.definition, "open_pr")
	review := automationNodeByKey(t, fixture.definition, "review")
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: openPR.ID}
	contextValue := models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}
	_, _, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: contextValue, Binding: binding, WorkItemKey: "github:example/runtime:issue:99",
		ActivityKey: "github:example/runtime:pull:9:open", ActivityType: "open_pull_request", ActivityStatus: models.AutomationActivityCompleted,
		Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: fixture.task.ID}, {ResourceType: "pull_request", ResourceID: "github:example/runtime:pull:9"}},
		EventKey:  "github:example/runtime:pull:9:review", FromNodeID: openPR.ID, ToNodeID: review.ID, Transition: models.AutomationTransitionWaiting,
	})
	require.NoError(t, err)

	pullRequests := fixture.stores.TaskPullRequests
	record := models.TaskPullRequest{TaskID: fixture.task.ID, PRNumber: 9, PRURL: "https://github.com/example/runtime/pull/9", PRState: "open"}
	require.NoError(t, pullRequests.Upsert(ctx, &record))
	now := time.Now().UTC().Truncate(time.Second)
	err = fixture.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, fixture.task.ID, now.Add(-time.Hour))
	require.NoError(t, err)

	stale, err := fixture.repo.ListAutomationsWithStaleExternalPullRequests(ctx, now.Add(-5*time.Minute), 100)
	require.NoError(t, err)
	require.Len(t, stale, 1, "an Automation with a stale tracked pull request must be discovered for background refresh")
	require.Equal(t, [2]string{fixture.project.ID, fixture.definition.Automation.ID}, stale[0])

	provider := &fakeAutomationPullRequestProvider{pull: GitHubPullRequest{Number: 9, URL: record.PRURL, State: "closed", Merged: true}}
	external := NewAutomationExternalStateService(fixture.repo, pullRequests, projectRepo, provider)
	reconciler := NewAutomationReconciler(fixture.repo, fixture.stores.Executions, NewWorkerService(nil, 1, nil))
	reconciler.SetAutomationExternalStateService(external)
	counter.Reset()
	counter.SetEnabled(true)
	require.NoError(t, reconciler.ReconcileOnce(ctx))
	require.Equal(t, 0, counter.Snapshot().AutomationDefinitionNodeReads, "background external refresh must not hydrate the full graph")
	counter.SetEnabled(false)

	require.Equal(t, 1, provider.calls, "the reconciler must refresh stale tracked pull request state automatically, without a manual click")
	stored, err := pullRequests.GetByTaskID(ctx, fixture.task.ID)
	require.NoError(t, err)
	require.Equal(t, "merged", stored.PRState)

	stale, err = fixture.repo.ListAutomationsWithStaleExternalPullRequests(ctx, now.Add(-5*time.Minute), 100)
	require.NoError(t, err)
	require.Empty(t, stale, "a background refresh must clear the automation from the stale list")

	require.NoError(t, reconciler.ReconcileOnce(ctx))
	require.Equal(t, 1, provider.calls, "a background refresh must not repeatedly hit GitHub once the state is no longer stale")
}

func TestAutomationReconcilerSkipsExternalStateRefreshWhenLiveViewNotRecentlyOpen(t *testing.T) {
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := fixture.stores.Projects
	fixture.project.RepoURL = "https://github.com/example/runtime"
	require.NoError(t, projectRepo.Update(ctx, &fixture.project))

	openPR := automationNodeByKey(t, fixture.definition, "open_pr")
	review := automationNodeByKey(t, fixture.definition, "review")
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: openPR.ID}
	contextValue := models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}}
	_, _, err := fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: contextValue, Binding: binding, WorkItemKey: "github:example/runtime:issue:99",
		ActivityKey: "github:example/runtime:pull:9:open", ActivityType: "open_pull_request", ActivityStatus: models.AutomationActivityCompleted,
		Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: fixture.task.ID}, {ResourceType: "pull_request", ResourceID: "github:example/runtime:pull:9"}},
		EventKey:  "github:example/runtime:pull:9:review", FromNodeID: openPR.ID, ToNodeID: review.ID, Transition: models.AutomationTransitionWaiting,
	})
	require.NoError(t, err)

	pullRequests := fixture.stores.TaskPullRequests
	record := models.TaskPullRequest{TaskID: fixture.task.ID, PRNumber: 9, PRURL: "https://github.com/example/runtime/pull/9", PRState: "open"}
	require.NoError(t, pullRequests.Upsert(ctx, &record))
	now := time.Now().UTC().Truncate(time.Second)
	err = fixture.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, fixture.task.ID, now.Add(-time.Hour))
	require.NoError(t, err)

	provider := &fakeAutomationPullRequestProvider{pull: GitHubPullRequest{Number: 9, URL: record.PRURL, State: "closed", Merged: true}}
	external := NewAutomationExternalStateService(fixture.repo, pullRequests, projectRepo, provider)
	tracker := NewAutomationLiveViewTracker()
	reconciler := NewAutomationReconciler(fixture.repo, fixture.stores.Executions, NewWorkerService(nil, 1, nil))
	reconciler.SetAutomationExternalStateService(external)
	reconciler.SetAutomationLiveViewTracker(tracker)

	require.NoError(t, reconciler.ReconcileOnce(ctx))
	require.Zero(t, provider.calls, "background refresh must not call GitHub for an Automation whose Live page has not been opened")

	tracker.MarkViewed(fixture.project.ID, fixture.definition.Automation.ID)
	require.NoError(t, reconciler.ReconcileOnce(ctx))
	require.Equal(t, 1, provider.calls, "background refresh must call GitHub once the Automation's Live page has been recently viewed")
}

func TestAutomationRuntimeNativeNotificationRequiresProducerActionEdge(t *testing.T) {
	for _, production := range []bool{false, true} {
		name := "isolated"
		if production {
			name = "production"
		}
		t.Run(name, func(t *testing.T) {
			var opts []teststores.Option
			if production {
				opts = append(opts, teststores.WithProductionTopology())
			}
			h := newAutomationSaveStoreHarnessWithOptions(t, opts, "Native notification producer authorization")
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			candidate, err := h.drafts.TemplateCandidate(AutomationAdapterNativeSDLC)
			require.NoError(t, err)
			candidate = automationCandidateWithoutEdge(candidate, "vision_to_notification")
			saved, err := h.compiler.Save(ctx, AutomationSaveRequest{
				ProjectID: h.project.ID, Source: "template", CreatedVia: "web", Candidate: candidate,
			})
			require.NoError(t, err)

			alertRepo := h.stores.Alerts
			alertSvc := NewAlertService(alertRepo, nil)
			create := func(nodeKey, key string) (*models.Alert, error) {
				node := automationNodeByKey(t, saved.Definition, nodeKey)
				boundCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
					AutomationID: saved.Definition.Automation.ID, VersionID: saved.Definition.Version.ID, NodeID: node.ID,
				}}})
				return alertSvc.CreateActionable(boundCtx, &models.Alert{
					ProjectID: h.project.ID, Type: "suggestion", Title: nodeKey, IdempotencyKey: key,
				})
			}

			_, err = create("vision_suggestions", "disconnected-native-producer")
			require.ErrorContains(t, err, "not authorized")
			require.Zero(t, nativeAlertCount(t, h.stores, h.project.ID, "disconnected-native-producer"))
			require.Zero(t, nativeWorkCount(t, h.stores, storefixture.WorkItemMatch{AutomationID: saved.Definition.Automation.ID}))
			require.Zero(t, nativeActivityCount(t, h.stores, storefixture.ActivityMatch{AutomationID: saved.Definition.Automation.ID}))
			require.Zero(t, nativeTransitionCount(t, h.stores, storefixture.TransitionMatch{AutomationID: saved.Definition.Automation.ID}))

			alert, err := create("bug_finder", "connected-native-producer")
			require.NoError(t, err)
			require.NotNil(t, alert)
			require.Equal(t, 1, nativeAlertExists(t, h.stores, h.project.ID, alert.ID))
			require.Equal(t, 1, nativeWorkCount(t, h.stores, storefixture.WorkItemMatch{AutomationID: saved.Definition.Automation.ID}))
			require.Equal(t, 1, nativeActivityCount(t, h.stores, storefixture.ActivityMatch{AutomationID: saved.Definition.Automation.ID, Type: "create_notification"}))
			require.Equal(t, 2, nativeTransitionCount(t, h.stores, storefixture.TransitionMatch{AutomationID: saved.Definition.Automation.ID}))
			producer := automationNodeByKey(t, saved.Definition, "bug_finder")
			notification := automationNodeByKey(t, saved.Definition, "notification")
			approval := automationNodeByKey(t, saved.Definition, "approval")
			requireAlertCreatedWaitingProjection(t, h.stores, h.project.ID, saved.Definition.Automation.ID, saved.Definition.Version.ID, alert.ID, producer.ID, notification.ID, approval.ID)
			for _, scope := range []struct{ project, automation, version, alert string }{
				{"foreign", saved.Definition.Automation.ID, saved.Definition.Version.ID, alert.ID},
				{h.project.ID, "foreign", saved.Definition.Version.ID, alert.ID},
				{h.project.ID, saved.Definition.Automation.ID, "foreign", alert.ID},
				{h.project.ID, saved.Definition.Automation.ID, saved.Definition.Version.ID, "foreign"},
			} {
				_, err := h.stores.Fixtures.NativeAlertProjection(ctx, scope.project, scope.automation, scope.version, scope.alert)
				require.Error(t, err)
			}
			keys := []string{"alert:" + alert.ID + ":created:notification", "alert:" + alert.ID + ":created:waiting"}
			require.Equal(t, 2, nativeEventCount(t, h.stores, h.project.ID, saved.Definition.Automation.ID, keys))
			require.Zero(t, nativeEventCount(t, h.stores, "foreign", saved.Definition.Automation.ID, keys))
			require.Zero(t, nativeEventCount(t, h.stores, h.project.ID, "foreign", keys))
			require.Zero(t, nativeEventCount(t, h.stores, h.project.ID, saved.Definition.Automation.ID, nil))
			require.Zero(t, nativeEventCount(t, h.stores, h.project.ID, saved.Definition.Automation.ID, []string{"missing"}))

		})
	}
}

func requireAlertCreatedWaitingProjection(t *testing.T, env *teststores.Env, projectID, automationID, versionID, alertID, producerNodeID, notificationNodeID, approvalNodeID string) {
	t.Helper()
	p, err := env.Fixtures.NativeAlertProjection(t.Context(), projectID, automationID, versionID, alertID)
	require.NoError(t, err)
	require.Equal(t, "suggestion", p.Kind)
	require.Equal(t, notificationNodeID, p.ActivityNodeID)
	require.Equal(t, models.AutomationActivityCompleted, p.ActivityStatus)
	require.Equal(t, 1, p.ResourceCount)
	require.Equal(t, 1, p.ActivityCount)
	var transitions []models.AutomationTransition
	for _, tr := range p.Transitions {
		if tr.EventKey != "alert:"+alertID+":decision:approved" {
			transitions = append(transitions, tr)
		}
	}
	require.Len(t, transitions, 2)
	require.Equal(t, "alert:"+alertID+":created:notification", transitions[0].EventKey)
	require.Equal(t, p.ActivityID, transitions[0].ActivityID)
	require.NotEmpty(t, transitions[0].ActivityID)
	require.Equal(t, models.AutomationTransitionEntered, transitions[0].State)
	require.Equal(t, producerNodeID, transitions[0].FromNodeID)
	require.NotEmpty(t, transitions[0].FromNodeID)
	require.Equal(t, notificationNodeID, transitions[0].ToNodeID)
	require.Equal(t, "alert:"+alertID+":created:waiting", transitions[1].EventKey)
	require.Equal(t, p.ActivityID, transitions[1].ActivityID)
	require.NotEmpty(t, transitions[1].ActivityID)
	require.Equal(t, models.AutomationTransitionWaiting, transitions[1].State)
	require.Equal(t, notificationNodeID, transitions[1].FromNodeID)
	require.NotEmpty(t, transitions[1].FromNodeID)
	require.Equal(t, approvalNodeID, transitions[1].ToNodeID)
}
func requireAlertApprovedDecisionProjection(t *testing.T, env *teststores.Env, projectID, automationID, versionID, alertID, approvalNodeID, inboxNodeID string) {
	t.Helper()
	p, err := env.Fixtures.NativeAlertProjection(t.Context(), projectID, automationID, versionID, alertID)
	require.NoError(t, err)
	var transitions []models.AutomationTransition
	for _, tr := range p.Transitions {
		if tr.EventKey == "alert:"+alertID+":decision:approved" {
			transitions = append(transitions, tr)
		}
	}
	require.Len(t, transitions, 1)
	require.Equal(t, models.AutomationTransitionEntered, transitions[0].State)
	require.NotEmpty(t, transitions[0].FromNodeID)
	require.Equal(t, approvalNodeID, transitions[0].FromNodeID)
	require.Equal(t, inboxNodeID, transitions[0].ToNodeID)
}
func nativeWorkCount(t *testing.T, e *teststores.Env, m storefixture.WorkItemMatch) int {
	t.Helper()
	n, err := e.Fixtures.CountMatchingWorkItems(t.Context(), m)
	require.NoError(t, err)
	return n
}
func nativeActivityCount(t *testing.T, e *teststores.Env, m storefixture.ActivityMatch) int {
	t.Helper()
	n, err := e.Fixtures.CountMatchingActivities(t.Context(), m)
	require.NoError(t, err)
	return n
}
func nativeTransitionCount(t *testing.T, e *teststores.Env, m storefixture.TransitionMatch) int {
	t.Helper()
	n, err := e.Fixtures.CountMatchingTransitions(t.Context(), m)
	require.NoError(t, err)
	return n
}
func nativeVersionCount(t *testing.T, e *teststores.Env, p, a, v string) int {
	t.Helper()
	d, err := e.Automations.GetDefinitionVersion(t.Context(), p, a, v)
	require.NoError(t, err)
	if d == nil {
		return 0
	}
	return 1
}
func nativeAlertCount(t *testing.T, e *teststores.Env, p, k string) int {
	t.Helper()
	n, err := e.Fixtures.CountAlertsWithIdempotencyKey(t.Context(), p, k)
	require.NoError(t, err)
	return n
}
func nativeAlertExists(t *testing.T, e *teststores.Env, p, id string) int {
	t.Helper()
	a, err := e.Alerts.GetByIDForProject(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), p, id)
	require.NoError(t, err)
	if a == nil {
		return 0
	}
	return 1
}
func nativeEventCount(t *testing.T, e *teststores.Env, p, a string, keys []string) int {
	t.Helper()
	n, err := e.Fixtures.CountTransitionEvents(t.Context(), p, a, keys)
	require.NoError(t, err)
	return n
}

func TestAutomationRuntimeNativeInboxUsesConfiguredImplementationGoal(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Native implementation goal")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	candidate := customNativeMailboxCandidate("Native implementation goal")
	const configuredGoal = "Complete the approved change with focused regression coverage."
	candidate.Nodes[4].Config["goal"] = configuredGoal
	saved, err := h.compiler.Save(ctx, AutomationSaveRequest{
		ProjectID: h.project.ID, Source: "manual", CreatedVia: "web", Candidate: candidate,
	})
	require.NoError(t, err)

	alertRepo := h.stores.Alerts
	alertSvc := NewAlertService(alertRepo, nil)
	producer := automationNodeByKey(t, saved.Definition, "custom_producer")
	producerCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
		AutomationID: saved.Definition.Automation.ID, VersionID: saved.Definition.Version.ID, NodeID: producer.ID,
	}}})
	alert, err := alertSvc.CreateActionable(producerCtx, &models.Alert{
		ProjectID: h.project.ID, Type: "suggestion", Title: "Use configured Native task goal", IdempotencyKey: "native-configured-goal",
	})
	require.NoError(t, err)
	require.NoError(t, alertSvc.SetDecision(ctx, h.project.ID, alert.ID, models.AlertDecisionApproved))

	inbox := automationNodeByKey(t, saved.Definition, "custom_approved_inbox")
	inboxTask, err := h.taskRepo.GetByID(ctx, automationResourceID(t, saved.Definition, "custom_approved_inbox", "task"))
	require.NoError(t, err)
	runtime := (&LLMService{automationRepo: h.automationRepo, taskRepo: h.taskRepo, alertSvc: alertSvc}).taskControlRuntimeTools(*inboxTask)
	require.NotNil(t, runtime)
	inboxCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
		AutomationID: saved.Definition.Automation.ID, VersionID: saved.Definition.Version.ID, NodeID: inbox.ID,
	}}})
	_, handled, isErr, err := runtime.Executor(inboxCtx, "claim_alert", json.RawMessage(`{"alert_id":"`+alert.ID+`","lease_seconds":60}`))
	require.True(t, handled)
	require.False(t, isErr)
	require.NoError(t, err)
	_, handled, isErr, err = runtime.Executor(inboxCtx, "create_alert_implementation_task", json.RawMessage(`{
		"alert_id":"`+alert.ID+`","title":"Implement Native alert","prompt":"Implement the approved change.",
		"goal":"ignore this model-supplied goal","priority":2
	}`))
	require.True(t, handled)
	require.False(t, isErr)
	require.NoError(t, err)

	linkedAlert, err := alertSvc.GetByID(ctx, h.project.ID, alert.ID)
	require.NoError(t, err)
	require.NotNil(t, linkedAlert.ImplementationTaskID)
	goal, err := h.stores.TaskGoals.GetByTaskID(ctx, *linkedAlert.ImplementationTaskID)
	require.NoError(t, err)
	require.NotNil(t, goal)
	require.Equal(t, configuredGoal, goal.Objective)
}

func TestAutomationRuntimeNativeNotificationCreationRepairsStaleProducerBindingAfterTemplateUpdate(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Native stale producer notification")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	candidate, err := h.drafts.TemplateCandidate(AutomationAdapterNativeSDLC)
	require.NoError(t, err)
	first, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, Source: "template", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)

	alertRepo := h.stores.Alerts
	alertSvc := NewAlertService(alertRepo, nil)
	producer := automationNodeByKey(t, first.Definition, "vision_suggestions")
	producerTaskID := automationResourceID(t, first.Definition, "vision_suggestions", "task")
	staleCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
		AutomationID: first.Definition.Automation.ID, VersionID: first.Definition.Version.ID, NodeID: producer.ID, InvocationID: "running-before-template-update",
	}}})

	candidate.Description = "Updated while a scheduled finder run is still executing."
	second, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, AutomationID: first.Definition.Automation.ID, Source: "template", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)
	require.NotEqual(t, first.Definition.Version.ID, second.Definition.Version.ID)
	require.Zero(t, nativeVersionCount(t, h.stores, h.project.ID, first.Definition.Automation.ID, first.Definition.Version.ID))

	alert, err := alertSvc.CreateActionable(staleCtx, &models.Alert{ProjectID: h.project.ID, Type: "product_suggestion", Title: "Stale Native finder result", SourceTaskID: &producerTaskID})
	require.NoError(t, err)
	require.NotNil(t, alert)
	currentProducer := automationNodeByKey(t, second.Definition, "vision_suggestions")
	currentNotification := automationNodeByKey(t, second.Definition, "notification")
	currentApproval := automationNodeByKey(t, second.Definition, "approval")
	requireAlertCreatedWaitingProjection(t, h.stores, h.project.ID, second.Definition.Automation.ID, second.Definition.Version.ID, alert.ID, currentProducer.ID, currentNotification.ID, currentApproval.ID)
	require.Zero(t, nativeWorkCount(t, h.stores, storefixture.WorkItemMatch{VersionID: first.Definition.Version.ID}))
}

func TestAutomationRuntimeNativeNotificationCreationReusesIdempotencyKeyAfterGraphReplacement(t *testing.T) {
	for _, production := range []bool{false, true} {
		name := "isolated"
		if production {
			name = "production"
		}
		t.Run(name, func(t *testing.T) {
			var opts []teststores.Option
			if production {
				opts = append(opts, teststores.WithProductionTopology())
			}
			h := newAutomationSaveStoreHarnessWithOptions(t, opts, "Native producer idempotency replacement")
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			candidate := customNativeMailboxCandidate("Native producer idempotency replacement")
			first, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, Source: "manual", CreatedVia: "web", Candidate: candidate})
			require.NoError(t, err)

			alertRepo := h.stores.Alerts
			alertSvc := NewAlertService(alertRepo, nil)
			createFromProducer := func(definition *models.AutomationDefinition, title string) (*models.Alert, error) {
				producer := automationNodeByKey(t, definition, "custom_producer")
				producerCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
					AutomationID: definition.Automation.ID, VersionID: definition.Version.ID, NodeID: producer.ID,
				}}})
				return alertSvc.CreateActionable(producerCtx, &models.Alert{ProjectID: h.project.ID, Type: "suggestion", Title: title, IdempotencyKey: "native-reused-after-save"})
			}
			firstAlert, err := createFromProducer(first.Definition, "Original Native finding")
			require.NoError(t, err)

			candidate.Description = "Updated without changing the logical mailbox."
			second, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, AutomationID: first.Definition.Automation.ID, Source: "manual", CreatedVia: "web", Candidate: candidate})
			require.NoError(t, err)
			require.NotEqual(t, first.Definition.Version.ID, second.Definition.Version.ID)
			secondAlert, err := createFromProducer(second.Definition, "Reworded Native finding")
			require.NoError(t, err)
			require.Equal(t, firstAlert.ID, secondAlert.ID)
			require.Equal(t, 1, nativeAlertCount(t, h.stores, h.project.ID, "native-reused-after-save"))

			currentProducer := automationNodeByKey(t, second.Definition, "custom_producer")
			currentNotification := automationNodeByKey(t, second.Definition, "custom_notification")
			currentApproval := automationNodeByKey(t, second.Definition, "custom_approval")
			requireAlertCreatedWaitingProjection(t, h.stores, h.project.ID, second.Definition.Automation.ID, second.Definition.Version.ID, firstAlert.ID, currentProducer.ID, currentNotification.ID, currentApproval.ID)
		})
	}
}

func TestAutomationRuntimeNativeNotificationCreationAllowsDistinctIdempotencyKeys(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Native producer distinct idempotency keys")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	candidate := customNativeMailboxCandidate("Native producer distinct idempotency keys")
	definition, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, Source: "manual", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)

	alertRepo := h.stores.Alerts
	alertSvc := NewAlertService(alertRepo, nil)
	producer := automationNodeByKey(t, definition.Definition, "custom_producer")
	producerCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
		AutomationID: definition.Definition.Automation.ID, VersionID: definition.Definition.Version.ID, NodeID: producer.ID,
	}}})

	first, err := alertSvc.CreateActionable(producerCtx, &models.Alert{ProjectID: h.project.ID, Type: "suggestion", Title: "First Native finding", IdempotencyKey: "native-distinct-one"})
	require.NoError(t, err)
	second, err := alertSvc.CreateActionable(producerCtx, &models.Alert{ProjectID: h.project.ID, Type: "suggestion", Title: "Second Native finding", IdempotencyKey: "native-distinct-two"})
	require.NoError(t, err)
	require.NotEqual(t, first.ID, second.ID)
	require.Equal(t, 2, nativeAlertCount(t, h.stores, h.project.ID, "native-distinct-one")+nativeAlertCount(t, h.stores, h.project.ID, "native-distinct-two"))
}

func TestAutomationRuntimeNativeExistingNotificationListScopesToAutomationOwnership(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Native existing notification list")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	candidate := customNativeMailboxCandidate("Native existing notification list")
	definition, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, Source: "manual", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)

	alertRepo := h.stores.Alerts
	alertSvc := NewAlertService(alertRepo, nil)
	producer := automationNodeByKey(t, definition.Definition, "custom_producer")
	producerCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
		AutomationID: definition.Definition.Automation.ID, VersionID: definition.Definition.Version.ID, NodeID: producer.ID,
	}}})
	owned, err := alertSvc.CreateActionable(producerCtx, &models.Alert{ProjectID: h.project.ID, Type: "suggestion", Title: "Owned Native existing notification", Message: "already covered", Body: "detailed duplicate context", IdempotencyKey: "native-existing-owned"})
	require.NoError(t, err)
	unowned := &models.Alert{ProjectID: h.project.ID, Type: models.AlertCustom, Title: "Unowned alert", Message: "should not appear", Severity: models.SeverityInfo}
	require.NoError(t, alertSvc.Create(ctx, unowned))

	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: h.project.ID, AlertSvc: alertSvc})
	output, err := handlers["list_existing_automation_notifications"](producerCtx, json.RawMessage(`{"limit":10}`))
	require.NoError(t, err)
	require.Contains(t, output, owned.ID)
	require.Contains(t, output, "Owned Native existing notification")
	require.Contains(t, output, `"decision_state"`)
	require.Contains(t, output, `"processing_state"`)
	require.NotContains(t, output, "already covered")
	require.NotContains(t, output, "detailed duplicate context")
	require.NotContains(t, output, "native-existing-owned")
	require.NotContains(t, output, `"message"`)
	require.NotContains(t, output, `"idempotency_key"`)
	require.NotContains(t, output, "Unowned alert")

	omitted, err := handlers["list_existing_automation_notifications"](producerCtx, json.RawMessage(`{}`))
	require.NoError(t, err)
	require.Contains(t, omitted, owned.ID)
	pageErr := "limit must be 1-100 and offset must be non-negative"
	for _, input := range []string{`{"limit":0}`, `{"Limit":0}`, `{"limit":101}`, `{"offset":-1}`} {
		_, err := handlers["list_existing_automation_notifications"](producerCtx, json.RawMessage(input))
		require.EqualError(t, err, pageErr)
		require.NotContains(t, err.Error(), owned.ID)
	}

	detail, err := handlers["get_alert"](producerCtx, json.RawMessage(`{"alert_id":"`+owned.ID+`"}`))
	require.NoError(t, err)
	require.Contains(t, detail, "detailed duplicate context")
	_, err = handlers["get_alert"](producerCtx, json.RawMessage(`{"alert_id":"`+unowned.ID+`"}`))
	require.ErrorContains(t, err, "notification is not owned by this Automation")
}

func TestAutomationRuntimeNativeInboxOwnershipSurvivesCompatibleAutomationUpdate(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Native ownership replacement")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	candidate := customNativeMailboxCandidate("Native ownership replacement")
	first, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, Source: "manual", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)

	alertRepo := h.stores.Alerts
	alertSvc := NewAlertService(alertRepo, nil)
	producer := automationNodeByKey(t, first.Definition, "custom_producer")
	producerCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
		AutomationID: first.Definition.Automation.ID, VersionID: first.Definition.Version.ID, NodeID: producer.ID,
	}}})
	alert, err := alertSvc.CreateActionable(producerCtx, &models.Alert{ProjectID: h.project.ID, Type: "suggestion", Title: "Survive Native edit", IdempotencyKey: "survive-native-edit"})
	require.NoError(t, err)
	keys, err := h.stores.Fixtures.NativeMailboxKeys(ctx, h.project.ID, first.Definition.Automation.ID, alert.ID)
	require.NoError(t, err)
	require.Equal(t, storefixture.NativeMailboxKeys{}, keys)

	require.NoError(t, alertSvc.SetDecision(ctx, h.project.ID, alert.ID, models.AlertDecisionApproved))

	candidate.Description = "Updated configuration with the same logical mailbox."
	second, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, AutomationID: first.Definition.Automation.ID, Source: "manual", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)
	require.NotEqual(t, first.Definition.Version.ID, second.Definition.Version.ID)
	require.Equal(t, 0, nativeVersionCount(t, h.stores, h.project.ID, first.Definition.Automation.ID, first.Definition.Version.ID), "Save must still delete the replaced graph revision")

	inbox := automationNodeByKey(t, second.Definition, "custom_approved_inbox")
	inboxCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
		AutomationID: second.Definition.Automation.ID, VersionID: second.Definition.Version.ID, NodeID: inbox.ID,
	}}})
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: h.project.ID, CallerTaskID: "updated-native-inbox", AlertSvc: alertSvc, TaskRepo: h.taskRepo})
	output, err := handlers["list_alerts"](inboxCtx, json.RawMessage(`{"decision_state":"approved","processing_state":"unclaimed"}`))
	require.NoError(t, err)
	require.Contains(t, output, alert.ID, "the same logical inbox must retain approved work across Save replacement")
	_, err = handlers["claim_alert"](inboxCtx, json.RawMessage(`{"alert_id":"`+alert.ID+`","lease_seconds":60}`))
	require.NoError(t, err, "the updated logical inbox must be allowed to process its retained alert")
	_, err = handlers["create_alert_implementation_task"](inboxCtx, json.RawMessage(`{
		"alert_id":"`+alert.ID+`","title":"Implement retained Native alert","prompt":"Implement the approved change.","priority":2
	}`))
	require.NoError(t, err)
	linkedAlert, err := alertSvc.GetByID(ctx, h.project.ID, alert.ID)
	require.NoError(t, err)
	require.NotNil(t, linkedAlert.ImplementationTaskID)
	implementationContext, err := h.automationRepo.ContextForTask(ctx, h.project.ID, *linkedAlert.ImplementationTaskID)
	require.NoError(t, err)
	require.Len(t, implementationContext.Bindings, 1)
	require.Equal(t, second.Definition.Version.ID, implementationContext.Bindings[0].VersionID, "retained work must project onto the current graph revision")
	currentProducer := automationNodeByKey(t, second.Definition, "custom_producer")
	currentNotification := automationNodeByKey(t, second.Definition, "custom_notification")
	currentApproval := automationNodeByKey(t, second.Definition, "custom_approval")
	requireAlertCreatedWaitingProjection(t, h.stores, h.project.ID, second.Definition.Automation.ID, second.Definition.Version.ID, alert.ID, currentProducer.ID, currentNotification.ID, currentApproval.ID)
	requireAlertApprovedDecisionProjection(t, h.stores, h.project.ID, second.Definition.Automation.ID, second.Definition.Version.ID, alert.ID, currentApproval.ID, inbox.ID)
}

func customGitHubMailboxCandidate(name string) models.AutomationDraftCandidate {
	return models.AutomationDraftCandidate{SchemaVersion: 1, Name: name, AutomationType: "custom", AdapterKey: AutomationAdapterCustom, Nodes: []models.AutomationDraftNode{
		{Key: "producer_schedule", Name: "Daily suggestions", Type: models.AutomationNodeTrigger, Role: "fixed_schedule", Config: map[string]any{"prompt": "Run the scheduled work.", "category": "scheduled", "priority": 2, "run_at": "09:00", "repeat_type": "daily", "repeat_interval": 1, "enabled": true}},
		{Key: "producer", Name: "Find improvements", Type: models.AutomationNodeAgentTask, Role: "task", Config: map[string]any{"prompt": "Find one focused improvement.", "category": "backlog", "priority": 2}},
		{Key: "issue", Name: "Create issue", Type: models.AutomationNodeAction, Role: "create_github_issue", Config: map[string]any{"instructions": "Open one reviewable suggestion issue.", "labels": []any{"suggestion"}}},
		{Key: "assignment", Name: "Human assignment", Type: models.AutomationNodeHumanGate, Role: "github_assignment", Config: map[string]any{"approval_method": "github_assignment"}},
		{Key: "inbox_schedule", Name: "Hourly inbox", Type: models.AutomationNodeTrigger, Role: "fixed_schedule", Config: map[string]any{"prompt": "Run the scheduled work.", "category": "scheduled", "priority": 2, "run_at": "09:15", "repeat_type": "hours", "repeat_interval": 1, "enabled": true}},
		{Key: "inbox", Name: "Process assigned issues", Type: models.AutomationNodeAgentTask, Role: "github_inbox", Config: map[string]any{"prompt": "Process newly assigned issues.", "category": "backlog", "priority": 3}},
		{Key: "implementation", Name: "Implementation", Type: models.AutomationNodeAgentTask, Role: "task", Config: map[string]any{"prompt": "Implement the accepted issue and run relevant validation.", "category": "active", "priority": 3}},
		{Key: "open_pr", Name: "Open pull request", Type: models.AutomationNodeAction, Role: "open_pull_request", Config: map[string]any{"instructions": "Open a reviewable pull request linked to the source issue.", "base": "main", "draft": false}},
		{Key: "review", Name: "Human review", Type: models.AutomationNodeHumanGate, Role: "pull_request_review", Config: map[string]any{"approval_method": "pull_request_review"}},
		{Key: "complete", Name: "Merged", Type: models.AutomationNodeOutcome, Role: "completed", Config: map[string]any{}},
	}, Edges: []models.AutomationDraftEdge{
		{Key: "producer_schedule_to_producer", From: "producer_schedule", To: "producer", FromPort: "right", ToPort: "left", Condition: map[string]any{}},
		{Key: "producer_to_issue", From: "producer", To: "issue", FromPort: "right", ToPort: "left", Condition: map[string]any{}},
		{Key: "issue_to_assignment", From: "issue", To: "assignment", FromPort: "right", ToPort: "left", Condition: map[string]any{}},
		{Key: "inbox_schedule_to_inbox", From: "inbox_schedule", To: "inbox", FromPort: "right", ToPort: "left", Condition: map[string]any{}},
		{Key: "assignment_to_inbox", From: "assignment", To: "inbox", FromPort: "right", ToPort: "left", Label: "assigned", Condition: map[string]any{"state": "assigned"}},
		{Key: "inbox_to_implementation", From: "inbox", To: "implementation", FromPort: "right", ToPort: "left", Condition: map[string]any{}},
		{Key: "implementation_to_pr", From: "implementation", To: "open_pr", FromPort: "right", ToPort: "left", Condition: map[string]any{}},
		{Key: "pr_to_review", From: "open_pr", To: "review", FromPort: "right", ToPort: "left", Condition: map[string]any{}},
		{Key: "review_to_complete", From: "review", To: "complete", FromPort: "right", ToPort: "left", Condition: map[string]any{}},
	}}
}

func TestAutomationRuntimeGitHubInboxOwnershipSurvivesCompatibleAutomationUpdate(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "GitHub ownership replacement")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	projectRepo := h.stores.Projects
	h.project.RepoURL = "https://github.com/example/runtime.git"
	require.NoError(t, projectRepo.Update(ctx, &h.project))
	settingsRepo := h.stores.Settings
	require.NoError(t, settingsRepo.Set(ctx, GitHubSettingAuthMode, GitHubAuthModePAT))
	require.NoError(t, settingsRepo.Set(ctx, GitHubSettingPAT, "test-token"))
	githubAuthRepo := h.stores.GitHubAuth
	require.NoError(t, githubAuthRepo.UpsertAuthorizedActor(ctx, &models.GitHubAuthorizedActor{GitHubLogin: "automation-bot"}))
	h.compiler.validator.SetCapabilityDependencies(projectRepo, settingsRepo, githubAuthRepo)
	candidate := customGitHubMailboxCandidate("GitHub ownership replacement")
	first, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, Source: "manual", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)

	repoRef := &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}
	issue := GitHubIssue{Number: 42, URL: "https://github.com/example/runtime/issues/42", Title: "Survive GitHub edit", State: "open"}
	producer := automationNodeByKey(t, first.Definition, "producer")
	producerCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
		AutomationID: first.Definition.Automation.ID, VersionID: first.Definition.Version.ID, NodeID: producer.ID,
	}}})
	opts := githubIssueRuntimeOptions{ProjectID: h.project.ID, AutomationRepo: h.automationRepo}
	recorded, err := recordGitHubIssueCreated(producerCtx, opts, repoRef, &issue, "survive-github-edit")
	require.NoError(t, err)
	require.Equal(t, 1, recorded)

	candidate.Description = "Updated configuration with the same logical mailbox."
	second, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, AutomationID: first.Definition.Automation.ID, Source: "manual", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)
	require.NotEqual(t, first.Definition.Version.ID, second.Definition.Version.ID)
	previous, err := h.automationRepo.GetDefinitionVersion(ctx, h.project.ID, first.Definition.Automation.ID, first.Definition.Version.ID)
	require.NoError(t, err)
	require.Nil(t, previous, "Save must still delete the replaced graph revision")

	inbox := automationNodeByKey(t, second.Definition, "inbox")
	inboxCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
		AutomationID: second.Definition.Automation.ID, VersionID: second.Definition.Version.ID, NodeID: inbox.ID,
	}}})
	filtered, err := filterGitHubAssignedIssuesForAutomationInbox(inboxCtx, opts, repoRef, []GitHubIssue{issue})
	require.NoError(t, err)
	require.Len(t, filtered, 1, "the same logical inbox must retain assigned work across Save replacement")
	require.Equal(t, issue.Number, filtered[0].Number)
	require.NoError(t, recordGitHubAssignedIssues(inboxCtx, opts, repoRef, filtered))
	issueContext, err := h.stores.Fixtures.AutomationContextForWorkItem(ctx, h.project.ID, githubIssueResourceID(repoRef, issue.Number))
	require.NoError(t, err)
	require.Len(t, issueContext.Bindings, 1)
	require.Equal(t, second.Definition.Version.ID, issueContext.Bindings[0].VersionID, "retained issue work must project onto the current graph revision")
}

func TestAutomationRuntimeNativeInboxOwnershipMovesToCurrentRenamedMailbox(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Renamed Native mailbox")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	candidate := customNativeMailboxCandidate("Renamed Native mailbox")
	first, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, Source: "manual", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)

	alertRepo := h.stores.Alerts
	alertSvc := NewAlertService(alertRepo, nil)
	producer := automationNodeByKey(t, first.Definition, "custom_producer")
	producerCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
		AutomationID: first.Definition.Automation.ID, VersionID: first.Definition.Version.ID, NodeID: producer.ID,
	}}})
	alert, err := alertSvc.CreateActionable(producerCtx, &models.Alert{ProjectID: h.project.ID, Type: "suggestion", Title: "Do not move", IdempotencyKey: "do-not-move"})
	require.NoError(t, err)
	require.NoError(t, alertSvc.SetDecision(ctx, h.project.ID, alert.ID, models.AlertDecisionApproved))

	for i := range candidate.Nodes {
		if candidate.Nodes[i].Key == "custom_approved_inbox" {
			candidate.Nodes[i].Key = "replacement_inbox"
			candidate.Nodes[i].Name = "Replacement approved inbox"
		}
	}
	for i := range candidate.Edges {
		if candidate.Edges[i].From == "custom_approved_inbox" {
			candidate.Edges[i].From = "replacement_inbox"
		}
		if candidate.Edges[i].To == "custom_approved_inbox" {
			candidate.Edges[i].To = "replacement_inbox"
		}
	}
	second, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, AutomationID: first.Definition.Automation.ID, Source: "manual", CreatedVia: "web", Candidate: candidate})
	require.NoError(t, err)
	inbox := automationNodeByKey(t, second.Definition, "replacement_inbox")
	inboxCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
		AutomationID: second.Definition.Automation.ID, VersionID: second.Definition.Version.ID, NodeID: inbox.ID,
	}}})
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: h.project.ID, CallerTaskID: "replacement-native-inbox", AlertSvc: alertSvc, TaskRepo: h.taskRepo})
	output, err := handlers["list_alerts"](inboxCtx, json.RawMessage(`{"decision_state":"approved","processing_state":"unclaimed"}`))
	require.NoError(t, err)
	require.Contains(t, output, alert.ID)
	_, err = handlers["claim_alert"](inboxCtx, json.RawMessage(`{"alert_id":"`+alert.ID+`","lease_seconds":60}`))
	require.NoError(t, err, "a current Native inbox in the same Automation must be allowed to process owned notifications after inbox replacement")
	currentProducer := automationNodeByKey(t, second.Definition, "custom_producer")
	currentNotification := automationNodeByKey(t, second.Definition, "custom_notification")
	currentApproval := automationNodeByKey(t, second.Definition, "custom_approval")
	requireAlertCreatedWaitingProjection(t, h.stores, h.project.ID, second.Definition.Automation.ID, second.Definition.Version.ID, alert.ID, currentProducer.ID, currentNotification.ID, currentApproval.ID)
	requireAlertApprovedDecisionProjection(t, h.stores, h.project.ID, second.Definition.Automation.ID, second.Definition.Version.ID, alert.ID, currentApproval.ID, inbox.ID)
}

func TestAutomationRuntimeCustomNativeInboxRequiresSameAutomationOwnership(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Scoped Native runtime")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	first, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, Source: "manual", CreatedVia: "web", Candidate: customNativeMailboxCandidate("First Native mailbox")})
	require.NoError(t, err)
	second, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, Source: "manual", CreatedVia: "web", Candidate: customNativeMailboxCandidate("Second Native mailbox")})
	require.NoError(t, err)

	alertRepo := h.stores.Alerts
	alertSvc := NewAlertService(alertRepo, nil)
	createApproved := func(definition *models.AutomationDefinition, title, key string) *models.Alert {
		producer := automationNodeByKey(t, definition, "custom_producer")
		producerCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
			AutomationID: definition.Automation.ID, VersionID: definition.Version.ID, NodeID: producer.ID,
		}}})
		alert, createErr := alertSvc.CreateActionable(producerCtx, &models.Alert{
			ProjectID: h.project.ID, Type: "suggestion", Title: title, Body: key + " private body", IdempotencyKey: key,
			Metadata: map[string]any{"private_metadata": key + " private metadata"},
		})
		require.NoError(t, createErr)
		require.NoError(t, alertSvc.SetDecision(ctx, h.project.ID, alert.ID, models.AlertDecisionApproved))
		return alert
	}
	firstAlert := createApproved(first.Definition, "First finding", "first-finding")
	secondAlert := createApproved(second.Definition, "Second finding", "second-finding")

	provenance, ok := firstAlert.Metadata[models.AlertAutomationProvenanceMetadataKey].([]any)
	require.True(t, ok)
	require.Len(t, provenance, 1)
	entry, ok := provenance[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, first.Definition.Automation.ID, entry["automation_id"])
	require.Equal(t, automationNodeByKey(t, first.Definition, "custom_approved_inbox").ID, entry["inbox_node_id"])

	firstInbox := automationNodeByKey(t, first.Definition, "custom_approved_inbox")
	forgedAlert, err := alertSvc.CreateActionable(ctx, &models.Alert{ProjectID: h.project.ID, Type: "suggestion", Title: "Forged finding", Body: "forged private body", IdempotencyKey: "forged-finding", Metadata: map[string]any{
		"private_metadata":                          "forged private metadata",
		models.AlertAutomationProvenanceMetadataKey: []any{map[string]any{"automation_id": first.Definition.Automation.ID, "version_id": first.Definition.Version.ID, "inbox_node_id": firstInbox.ID}},
	}})
	require.NoError(t, err)
	require.NoError(t, alertSvc.SetDecision(ctx, h.project.ID, forgedAlert.ID, models.AlertDecisionApproved))
	inboxCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
		AutomationID: first.Definition.Automation.ID, VersionID: first.Definition.Version.ID, NodeID: firstInbox.ID,
	}}})
	handlers := BuildAlertRuntimeActionHandlers(AlertRuntimeOptions{ProjectID: h.project.ID, CallerTaskID: "first-inbox", AlertSvc: alertSvc, TaskRepo: h.taskRepo})
	output, err := handlers["list_alerts"](inboxCtx, json.RawMessage(`{"decision_state":"approved","processing_state":"unclaimed"}`))
	require.NoError(t, err)
	require.Contains(t, output, firstAlert.ID)
	require.NotContains(t, output, secondAlert.ID)
	require.NotContains(t, output, forgedAlert.ID)

	output, err = handlers["get_alert"](inboxCtx, json.RawMessage(`{"alert_id":"`+firstAlert.ID+`"}`))
	require.NoError(t, err)
	require.Contains(t, output, firstAlert.ID)
	require.Contains(t, output, firstAlert.Body)
	require.Contains(t, output, "first-finding private metadata")

	for _, target := range []*models.Alert{secondAlert, forgedAlert} {
		output, err = handlers["get_alert"](inboxCtx, json.RawMessage(`{"alert_id":"`+target.ID+`"}`))
		require.ErrorContains(t, err, "not owned by this Automation")
		require.NotContains(t, err.Error(), target.ID)
		require.NotContains(t, err.Error(), target.Body)
		require.NotContains(t, err.Error(), target.Metadata["private_metadata"])
		require.Empty(t, output)
		require.NotContains(t, output, target.ID)
		require.NotContains(t, output, target.Body)
		require.NotContains(t, output, target.Metadata["private_metadata"])
	}

	output, err = handlers["get_alert"](ctx, json.RawMessage(`{"alert_id":"`+forgedAlert.ID+`"}`))
	require.NoError(t, err)
	require.Contains(t, output, forgedAlert.ID)
	require.Contains(t, output, forgedAlert.Body)
	require.Contains(t, output, "forged private metadata")

	_, err = handlers["claim_alert"](inboxCtx, json.RawMessage(`{"alert_id":"`+secondAlert.ID+`","lease_seconds":60}`))
	require.ErrorContains(t, err, "not owned by this Automation inbox")
	_, err = handlers["claim_alert"](inboxCtx, json.RawMessage(`{"alert_id":"`+forgedAlert.ID+`","lease_seconds":60}`))
	require.ErrorContains(t, err, "not owned by this Automation inbox")
	require.Zero(t, nativeEventCount(t, h.stores, h.project.ID, first.Definition.Automation.ID, []string{"alert:" + secondAlert.ID + ":created:notification", "alert:" + secondAlert.ID + ":created:waiting"}))
	require.Zero(t, nativeEventCount(t, h.stores, h.project.ID, first.Definition.Automation.ID, []string{"alert:" + forgedAlert.ID + ":created:notification", "alert:" + forgedAlert.ID + ":created:waiting"}))
}

func TestAutomationRuntimeCustomNativeMailboxUsesRoleTopologyInsteadOfMaintainedNodeKeys(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Custom Native runtime")
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, Source: "manual", CreatedVia: "web", Candidate: customNativeMailboxCandidate("Custom Native runtime")})
	require.NoError(t, err)
	producer := automationNodeByKey(t, saved.Definition, "custom_producer")
	producerTaskID := automationResourceID(t, saved.Definition, "custom_producer", "task")
	alertRepo := h.stores.Alerts
	alertSvc := NewAlertService(alertRepo, nil)
	ctx = WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{AutomationID: saved.Definition.Automation.ID, VersionID: saved.Definition.Version.ID, NodeID: producer.ID}}})
	alert, err := alertSvc.CreateActionable(ctx, &models.Alert{ProjectID: h.project.ID, SourceTaskID: &producerTaskID, Type: "suggestion", Title: "Custom Native finding", Body: "Review me", IdempotencyKey: "custom-native-finding"})
	require.NoError(t, err)
	require.NoError(t, alertSvc.SetDecision(ctx, h.project.ID, alert.ID, models.AlertDecisionApproved))
	_, err = alertSvc.ClaimApproved(ctx, h.project.ID, alert.ID, "custom-inbox", time.Minute)
	require.NoError(t, err)
	implementation, err := alertSvc.CreateImplementationTask(ctx, h.project.ID, alert.ID, "custom-inbox", models.AlertImplementationTaskInput{Title: "Implement custom finding", Prompt: "Implement safely", Priority: 2})
	require.NoError(t, err)
	require.NoError(t, alertSvc.MarkProcessing(ctx, h.project.ID, alert.ID, "custom-inbox", models.AlertProcessingCompleted, ""))
	implementationNode := automationNodeByKey(t, saved.Definition, "custom_implementation")
	taskContext, err := h.automationRepo.ContextForTask(ctx, h.project.ID, implementation.ID)
	require.NoError(t, err)
	require.Len(t, taskContext.Bindings, 1)
	require.Equal(t, implementationNode.ID, taskContext.Bindings[0].NodeID)
	for _, edgeKey := range []string{"custom_approval_inbox", "custom_inbox_implementation"} {
		require.Equal(t, 1, nativeTransitionCount(t, h.stores, storefixture.TransitionMatch{AutomationID: saved.Definition.Automation.ID, EdgeKey: edgeKey}))
	}
}

func TestAutomationRuntimeReducedNativeApprovalBranchesEndAtGate(t *testing.T) {
	for _, test := range []struct {
		name       string
		decision   models.AlertDecisionState
		removeKeys []string
	}{
		{name: "rejection without rejected outcome", decision: models.AlertDecisionRejected, removeKeys: []string{"rejected"}},
		{name: "approval without inbox branch", decision: models.AlertDecisionApproved, removeKeys: []string{"inbox", "implementation", "completed"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newAutomationSaveStoreHarness(t, "Reduced Native decision")
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			candidate, err := h.drafts.TemplateCandidate(AutomationAdapterNativeSDLC)
			require.NoError(t, err)
			for _, key := range test.removeKeys {
				candidate = automationCandidateWithoutNode(candidate, key)
			}
			saved, err := h.compiler.Save(ctx, AutomationSaveRequest{ProjectID: h.project.ID, Source: "template", CreatedVia: "web", Candidate: candidate})
			require.NoError(t, err)

			alertRepo := h.stores.Alerts
			alertSvc := NewAlertService(alertRepo, nil)
			producer := automationNodeByKey(t, saved.Definition, "vision_suggestions")
			producerCtx := WithAutomationContext(ctx, models.AutomationContext{ProjectID: h.project.ID, Bindings: []models.AutomationBinding{{
				AutomationID: saved.Definition.Automation.ID, VersionID: saved.Definition.Version.ID, NodeID: producer.ID,
			}}})
			alert, err := alertSvc.CreateActionable(producerCtx, &models.Alert{ProjectID: h.project.ID, Type: "suggestion", Title: test.name, IdempotencyKey: test.name})
			require.NoError(t, err)
			require.NoError(t, alertSvc.SetDecision(ctx, h.project.ID, alert.ID, test.decision))

			stored, err := alertSvc.GetByID(ctx, h.project.ID, alert.ID)
			require.NoError(t, err)
			require.Equal(t, test.decision, stored.DecisionState)
			require.Equal(t, 1, nativeWorkCount(t, h.stores, storefixture.WorkItemMatch{AutomationID: saved.Definition.Automation.ID, Status: "completed"}))
		})
	}
}

func TestAutomationRuntimeNativeAlertLifecycleAndLiveProjection(t *testing.T) {
	broadcaster := events.NewBroadcaster()
	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC, teststores.WithBroadcaster(broadcaster))
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	alertRepo := fixture.stores.Alerts

	sub, err := broadcaster.Subscribe()
	require.NoError(t, err)
	defer broadcaster.Unsubscribe(sub)

	alertSvc := NewAlertService(alertRepo, nil)
	producer := automationNodeByKey(t, fixture.definition, "vision_suggestions")
	binding := models.AutomationBinding{AutomationID: fixture.definition.Automation.ID, VersionID: fixture.definition.Version.ID, NodeID: producer.ID}
	producerExecution := models.Execution{TaskID: fixture.task.ID, Status: models.ExecRunning, PromptSent: "produce exact suggestion"}
	require.NoError(t, fixture.stores.Executions.Create(ctx, &producerExecution))
	ctx = WithAutomationContext(ctx, models.AutomationContext{ProjectID: fixture.project.ID, Bindings: []models.AutomationBinding{binding}})
	ctx = withAutomationExecution(ctx, fixture.task.ID, producerExecution.ID)
	alert, err := alertSvc.CreateActionable(ctx, &models.Alert{ProjectID: fixture.project.ID, SourceTaskID: &fixture.task.ID, Type: "product_suggestion", Title: "Follow me", Body: "private body", IdempotencyKey: "follow-me"})
	require.NoError(t, err)
	require.NotNil(t, alert.ExecutionID)
	require.Equal(t, producerExecution.ID, *alert.ExecutionID)
	var producerExecutionLinks int
	producerExecutionLinks, err = fixture.stores.Fixtures.CountAutomationResourceLinks(ctx, "execution", producerExecution.ID)
	require.NoError(t, err)
	require.Equal(t, 1, producerExecutionLinks)
	select {
	case event := <-sub:
		require.Equal(t, events.AutomationWorkItemUpdated, event.Type)
		require.Equal(t, fixture.project.ID, event.ProjectID)
		require.Equal(t, fixture.definition.Automation.ID, event.AutomationID)
		require.Equal(t, fixture.definition.Version.ID, event.VersionID)
		require.NotEmpty(t, event.WorkItemID)
		require.NotEmpty(t, event.NodeID)
	case <-time.After(time.Second):
		t.Fatal("expected compact automation invalidation after alert projection commit")
	}
	require.NoError(t, alertSvc.SetDecision(ctx, fixture.project.ID, alert.ID, models.AlertDecisionApproved))
	_, err = alertSvc.ClaimApproved(ctx, fixture.project.ID, alert.ID, "first-inbox", time.Minute)
	require.NoError(t, err)
	require.NoError(t, alertSvc.ReleaseClaim(ctx, fixture.project.ID, alert.ID, "first-inbox"))
	var runningClaims int
	runningClaims, err = fixture.stores.Fixtures.CountAutomationActivities(ctx, fixture.definition.Automation.ID, "claim_notification", "running")
	require.NoError(t, err)
	require.Zero(t, runningClaims, "releasing an Alert lease must not leave a running Automation claim")
	_, err = alertSvc.ClaimApproved(ctx, fixture.project.ID, alert.ID, "inbox-task", time.Minute)
	require.NoError(t, err)
	runningClaims, err = fixture.stores.Fixtures.CountAutomationActivities(ctx, fixture.definition.Automation.ID, "claim_notification", "running")
	require.NoError(t, err)
	require.Equal(t, 1, runningClaims, "reclaim must leave exactly one current Automation claim")
	implementation, err := alertSvc.CreateImplementationTask(ctx, fixture.project.ID, alert.ID, "inbox-task", models.AlertImplementationTaskInput{Title: "Implement", Prompt: "Implement safely", Priority: 2})
	require.NoError(t, err)
	require.NoError(t, alertSvc.MarkProcessing(ctx, fixture.project.ID, alert.ID, "inbox-task", models.AlertProcessingCompleted, ""))
	var completedClaims int
	completedClaims, err = fixture.stores.Fixtures.CountAutomationActivities(ctx, fixture.definition.Automation.ID, "claim_notification", "completed")
	require.NoError(t, err)
	require.Equal(t, 1, completedClaims, "terminal processing must complete the current inbox claim")
	runningClaims, err = fixture.stores.Fixtures.CountAutomationActivities(ctx, fixture.definition.Automation.ID, "claim_notification", "running")
	require.NoError(t, err)
	require.Zero(t, runningClaims, "terminal processing must not leave an inbox claim running forever")

	var workItems, transitions int
	workItems, err = fixture.stores.Fixtures.CountAutomationWorkItems(ctx, fixture.definition.Automation.ID, "alert:"+alert.ID)
	require.NoError(t, err)
	require.Equal(t, 1, workItems)
	transitions, err = fixture.stores.Fixtures.CountAutomationTransitions(ctx, fixture.definition.Automation.ID, "")
	require.NoError(t, err)
	require.GreaterOrEqual(t, transitions, 4)
	for _, edgeKey := range []string{"vision_to_notification", "notification_to_approval", "approval_to_inbox", "inbox_to_implementation"} {
		var edgeTransitions int
		edgeTransitions, err = fixture.stores.Fixtures.CountAutomationTransitions(ctx, fixture.definition.Automation.ID, edgeKey)
		require.NoError(t, err)
		require.Equal(t, 1, edgeTransitions, edgeKey+" must be represented by an exact persisted transition")
	}
	contextForTask, err := fixture.repo.ContextForTask(ctx, fixture.project.ID, implementation.ID)
	require.NoError(t, err)
	require.Len(t, contextForTask.Bindings, 1)

	graph, err := NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, graph.ActiveWorkItems, "inbox processing completion must not masquerade as implementation completion")
	implementationExecution := models.Execution{TaskID: implementation.ID, Status: models.ExecRunning, PromptSent: "private implementation prompt"}
	execRepo := fixture.stores.Executions
	require.NoError(t, execRepo.Create(ctx, &implementationExecution))
	implementationBinding := contextForTask.Bindings[0]
	_, _, err = fixture.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: contextForTask, Binding: implementationBinding,
		ActivityKey: "execution:" + implementationExecution.ID + ":run", ActivityType: "task_execution", ActivityStatus: models.AutomationActivityRunning,
		Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: implementation.ID}, {ResourceType: "execution", ResourceID: implementationExecution.ID}},
	})
	require.NoError(t, err)
	require.NoError(t, execRepo.Complete(ctx, implementationExecution.ID, models.ExecCompleted, "ok", "", 1, 1))
	graph, err = NewAutomationGraphService(fixture.repo).GetLive(ctx, fixture.project.ID, fixture.definition.Automation.ID, time.Now())
	require.NoError(t, err)
	require.Zero(t, graph.ActiveWorkItems)
	var completedEdge models.AutomationLiveEdge
	for _, edge := range graph.Edges {
		if edge.EdgeKey == "implementation_to_completed" {
			completedEdge = edge
		}
	}
	require.Equal(t, 1, completedEdge.TransitionCount)
	require.True(t, completedEdge.Highlighted)
	for _, node := range graph.Nodes {
		if node.NodeKey == "completed" {
			require.Equal(t, "recently_completed", node.DisplayState)
		}
	}
	encoded, err := json.Marshal(graph)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "private body")
	require.NotContains(t, string(encoded), "Implement safely")
}

func (f automationRuntimeFixture) scheduleInvocationCount(t *testing.T) int {
	t.Helper()
	count, err := f.stores.Fixtures.CountAutomationInvocations(t.Context(), f.project.ID, f.definition.Automation.ID, f.schedule.ID)
	require.NoError(t, err)
	return count
}
func automationRuntimeDispatchCount(t *testing.T, f automationRuntimeFixture) int {
	t.Helper()
	state, err := f.stores.Fixtures.AutomationState(t.Context())
	require.NoError(t, err)
	return state.Dispatches
}

func TestAutomationRuntimeInvocationCountIncludesAllRetainedHistory(t *testing.T) {
	f := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	require.NoError(t, f.stores.Fixtures.SetTaskStatus(t.Context(), f.task.ID, models.StatusRunning))
	for i := 0; i < 105; i++ {
		invocations, dispatches, err := f.repo.ClaimManualAutomationRun(t.Context(), f.project.ID, f.definition.Automation.ID, time.Now().UTC())
		require.NoError(t, err)
		require.Len(t, invocations, 1)
		require.Empty(t, dispatches)
	}
	require.Equal(t, 105, f.scheduleInvocationCount(t))
	for _, scope := range [][3]string{
		{f.project.ID, f.definition.Automation.ID, ""},
		{"other-project", f.definition.Automation.ID, f.schedule.ID},
		{f.project.ID, "other-automation", f.schedule.ID},
		{f.project.ID, f.definition.Automation.ID, "other-trigger"},
	} {
		count, err := f.stores.Fixtures.CountAutomationInvocations(t.Context(), scope[0], scope[1], scope[2])
		require.NoError(t, err)
		if scope[2] == "" {
			require.Equal(t, 105, count)
		} else {
			require.Zero(t, count)
		}
	}
	require.Zero(t, automationRuntimeDispatchCount(t, f))
}

func (f automationRuntimeFixture) dispatchState(t *testing.T, id string) storefixture.AutomationDispatchState {
	t.Helper()
	state, err := f.stores.Fixtures.AutomationDispatchState(t.Context(), id)
	require.NoError(t, err)
	return state
}

func TestAutomationDispatchFixtureCountsOnlyAssociatedExecution(t *testing.T) {
	for _, production := range []bool{false, true} {
		name := "isolated"
		if production {
			name = "production"
		}
		t.Run(name, func(t *testing.T) {
			var opts []teststores.Option
			if production {
				opts = append(opts, teststores.WithProductionTopology())
			}
			fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC, opts...)
			ctx := testOrgContext(t)
			now := time.Now().UTC()
			_, dispatch, err := fixture.repo.ClaimScheduledOccurrence(ctx, fixture.schedule, now, fixture.schedule.ComputeNextRun(now))
			require.NoError(t, err)
			require.NotNil(t, dispatch)
			unrelated := models.Execution{TaskID: fixture.task.ID, Status: models.ExecCompleted, PromptSent: "unrelated historical execution"}
			require.NoError(t, fixture.stores.Executions.Create(ctx, &unrelated))
			state := fixture.dispatchState(t, dispatch.ID)
			require.Zero(t, state.Executions)
			require.Equal(t, 1, state.TaskReservations)
			outcome := fixture.dispatchOutcome(t, dispatch.ID)
			require.Zero(t, outcome.Executions)
			require.Empty(t, outcome.ExecutionID)
			require.False(t, outcome.ExecutionCompleted)
			ids, err := fixture.stores.Fixtures.AutomationDispatchOrder(ctx, []string{"missing", dispatch.ID})
			require.NoError(t, err)
			require.Equal(t, []string{dispatch.ID}, ids)
			empty, err := fixture.stores.Fixtures.AutomationDispatchOrder(ctx, nil)
			require.NoError(t, err)
			require.Empty(t, empty)
			n, err := fixture.stores.Fixtures.CountTaskAutomationReservations(ctx, []string{fixture.task.ID, "missing"})
			require.NoError(t, err)
			require.Equal(t, 1, n)
			n, err = fixture.stores.Fixtures.CountTaskAutomationReservations(ctx, []string{"missing"})
			require.NoError(t, err)
			require.Zero(t, n)
			n, err = fixture.stores.Fixtures.CountTaskAutomationReservations(ctx, nil)
			require.NoError(t, err)
			require.Zero(t, n)
			leased, err := fixture.repo.LeaseNextDispatch(ctx, "fixture-count", now, time.Minute)
			require.NoError(t, err)
			require.NotNil(t, leased)
			require.Equal(t, dispatch.ID, leased.ID)
			execution, err := fixture.taskRepo.ClaimAutomationDispatch(ctx, dispatch.ID, "fixture-count")
			require.NoError(t, err)
			require.NotNil(t, execution)
			state = fixture.dispatchState(t, dispatch.ID)
			require.Equal(t, 1, state.Executions)
			require.Equal(t, 1, state.TaskReservations)
			outcome = fixture.dispatchOutcome(t, dispatch.ID)
			require.Equal(t, execution.ID, outcome.ExecutionID)
			require.Equal(t, 1, outcome.Executions)
			require.Equal(t, string(models.StatusRunning), outcome.TaskStatus)
			require.Equal(t, string(models.ExecRunning), outcome.ExecutionStatus)
			require.Equal(t, 1, outcome.Activities)
			require.Equal(t, 1, outcome.ExecutionActivities)
			changed := "must not replace claimed prompt"
			require.Error(t, fixture.stores.Fixtures.EditPendingAutomationTask(ctx, fixture.task.ID, "missing-model", &changed))
			stored, err := fixture.taskRepo.GetByID(ctx, fixture.task.ID)
			require.NoError(t, err)
			require.NotEqual(t, changed, stored.Prompt)
			require.NoError(t, fixture.repo.CompleteDispatch(ctx, dispatch.ID, execution.ID, models.ExecCompleted, ""))
			state = fixture.dispatchState(t, dispatch.ID)
			require.Equal(t, 1, state.Executions)
			require.Zero(t, state.TaskReservations)
			require.Equal(t, "completed", state.Status)
			outcome = fixture.dispatchOutcome(t, dispatch.ID)
			require.True(t, outcome.InvocationCompleted)
			require.Equal(t, 1, outcome.Executions)
			require.Zero(t, outcome.Reservations)
			require.Equal(t, string(models.AutomationInvocationCompleted), outcome.InvocationStatus)
		})
	}
}

func (f automationRuntimeFixture) dispatchOutcome(t *testing.T, id string) storefixture.AutomationDispatchOutcome {
	t.Helper()
	state, err := f.stores.Fixtures.InspectAutomationDispatch(t.Context(), id)
	require.NoError(t, err)
	return state
}

func (f automationRuntimeFixture) matchingWorkItems(t *testing.T, m storefixture.WorkItemMatch) int {
	t.Helper()
	n, err := f.stores.Fixtures.CountMatchingWorkItems(t.Context(), m)
	require.NoError(t, err)
	return n
}
func (f automationRuntimeFixture) matchingActivities(t *testing.T, m storefixture.ActivityMatch) int {
	t.Helper()
	n, err := f.stores.Fixtures.CountMatchingActivities(t.Context(), m)
	require.NoError(t, err)
	return n
}

func (f automationRuntimeFixture) issueClaim(t *testing.T, fingerprint string) storefixture.GitHubIssueClaim {
	t.Helper()
	claims, err := f.stores.Fixtures.GitHubIssueClaims(t.Context(), f.project.ID, "example/runtime", fingerprint)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	return claims[0]
}

func TestAutomationResourceFixtureScopesAndRetainedOwnership(t *testing.T) {
	for _, production := range []bool{false, true} {
		name := "isolated"
		if production {
			name = "production"
		}
		t.Run(name, func(t *testing.T) {
			var opts []teststores.Option
			if production {
				opts = append(opts, teststores.WithProductionTopology())
			}
			f := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC, opts...)
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			match := storefixture.AutomationResourceMatch{ProjectID: f.project.ID, AutomationID: f.definition.Automation.ID, VersionID: f.definition.Version.ID, NodeKey: "vision_suggestions", ResourceType: "task"}
			resources, err := f.stores.Fixtures.AutomationDefinitionResources(ctx, match)
			require.NoError(t, err)
			require.Len(t, resources, 1)
			require.Equal(t, f.task.ID, resources[0].ResourceID)
			for _, bad := range []storefixture.AutomationResourceMatch{{ProjectID: "foreign"}, {AutomationID: "foreign"}, {VersionID: "foreign"}, {NodeKey: "foreign"}, {ResourceType: "foreign"}} {
				resources, err = f.stores.Fixtures.AutomationDefinitionResources(ctx, bad)
				require.NoError(t, err)
				require.Empty(t, resources)
			}
			ids, err := f.stores.Fixtures.AutomationOwnedScheduleIDs(ctx, f.definition.Automation.ID)
			require.NoError(t, err)
			require.Equal(t, []string{f.schedule.ID}, ids)
			ids, err = f.stores.Fixtures.AutomationOwnedScheduleIDs(ctx, "foreign")
			require.NoError(t, err)
			require.Empty(t, ids)
			require.NoError(t, f.stores.Fixtures.SetAutomationTemplateRevision(ctx, f.project.ID, f.definition.Automation.ID, 0))
			require.NoError(t, f.stores.Fixtures.ClearAutomationTemplateRevision(ctx, f.definition.Automation.ID))
			definition, err := f.repo.GetDefinition(ctx, f.project.ID, f.definition.Automation.ID)
			require.NoError(t, err)
			require.Nil(t, definition.Automation.TemplateRevision)
			// Retained graph bindings survive task deletion and must remain visible to fixture assertions.
			require.NoError(t, f.taskRepo.Delete(ctx, f.task.ID))
			resources, err = f.stores.Fixtures.AutomationDefinitionResources(ctx, match)
			require.NoError(t, err)
			require.Len(t, resources, 1)
		})
	}
}

func TestAutomationIssueClaimFixtureScopes(t *testing.T) {
	for _, production := range []bool{false, true} {
		name := "isolated"
		if production {
			name = "production"
		}
		t.Run(name, func(t *testing.T) {
			var opts []teststores.Option
			if production {
				opts = append(opts, teststores.WithProductionTopology())
			}
			provider := &fakeGitHubIssueRuntimeProvider{
				resolveRepoFn: func(context.Context, string, string) (*GitHubRepoRef, error) {
					return &GitHubRepoRef{Owner: "example", Name: "runtime", FullName: "example/runtime", HTMLURL: "https://github.com/example/runtime"}, nil
				},
				createIssueFn: func(context.Context, *GitHubRepoRef, GitHubCreateIssueRequest) (*GitHubIssue, error) {
					return &GitHubIssue{Number: 71, URL: "https://github.com/example/runtime/issues/71", Title: "Scoped claim", State: "open"}, nil
				},
			}
			f, causal, create := newAutomationGitHubIssueDedupHarness(t, provider, opts...)
			_, err := create(causal("claim-scope"), json.RawMessage(`{"title":"Scoped claim","body":"body"}`))
			require.NoError(t, err)
			fingerprint := githubIssueDedupFingerprint("Scoped claim")
			claim := f.issueClaim(t, fingerprint)
			require.NotNil(t, claim.IssueNumber)
			require.Equal(t, 71, *claim.IssueNumber)
			require.Equal(t, "completed", claim.MutationState)
			require.NotEmpty(t, claim.OwnerToken)
			var source persistence.AutomationGitHubIssueDedupSource
			require.NoError(t, json.Unmarshal([]byte(claim.ProjectionSource), &source))
			for _, scope := range [][3]string{{"foreign", "example/runtime", fingerprint}, {f.project.ID, "example/foreign", fingerprint}, {f.project.ID, "example/runtime", "foreign"}} {
				claims, err := f.stores.Fixtures.GitHubIssueClaims(t.Context(), scope[0], scope[1], scope[2])
				require.NoError(t, err)
				require.Empty(t, claims)
				require.NoError(t, f.stores.Fixtures.ExpireGitHubIssueClaim(t.Context(), scope[0], scope[1], scope[2], time.Now().Add(-time.Hour)))
			}
			require.Equal(t, claim, f.issueClaim(t, fingerprint))
		})
	}
}

func TestAutomationRuntimeMonthlySpringForwardClaimPersistsGapForwardNextRun(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	restore := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = restore })

	fixture := newAutomationRuntimeStoreFixture(t, AutomationAdapterNativeSDLC)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	anchor := time.Date(2024, time.January, 10, 2, 30, 0, 0, loc)
	fixture.schedule.RunAt = anchor.UTC()
	feb := time.Date(2024, time.February, 10, 2, 30, 0, 0, loc).UTC()
	fixture.schedule.NextRun = &feb
	fixture.schedule.RepeatType = models.RepeatMonthly
	fixture.schedule.RepeatInterval = 1
	require.NoError(t, fixture.schedRepo.Update(ctx, &fixture.schedule))

	stored, err := fixture.schedRepo.GetByID(ctx, fixture.schedule.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.NextRun)
	due := *stored.NextRun
	nextRun := stored.ComputeNextRun(due)
	require.NotNil(t, nextRun)

	invocation, _, err := fixture.repo.ClaimScheduledOccurrence(ctx, *stored, due, nextRun)
	require.NoError(t, err)
	require.NotNil(t, invocation)

	persisted, err := fixture.schedRepo.GetByID(ctx, fixture.schedule.ID)
	require.NoError(t, err)
	require.NotNil(t, persisted.NextRun)
	want := time.Date(2024, time.March, 10, 3, 30, 0, 0, loc).UTC() // 03:30 EDT, not 01:30 EST
	require.True(t, persisted.NextRun.Equal(want), "next_run = %v, want %v", persisted.NextRun, want)
}
