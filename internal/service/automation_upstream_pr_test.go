package service

import (
	"context"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/storefixture"
	"github.com/stretchr/testify/require"
)

type upstreamTrackingProvider struct {
	fakeAutomationPullRequestProvider
	requestedRepo string
}

func (p *upstreamTrackingProvider) GetPullRequest(ctx context.Context, repo *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
	p.requestedRepo = repo.FullName
	return p.fakeAutomationPullRequestProvider.GetPullRequest(ctx, repo, number)
}

func newUpstreamReviewTask(t *testing.T, ctx context.Context) (automationRuntimeFixture, *models.Task) {
	t.Helper()
	f := newAutomationRuntimeStoreFixture(t, AutomationAdapterGitHubSDLC)
	f.project.RepoURL = "https://github.com/example/runtime"
	require.NoError(t, f.stores.Projects.Update(ctx, &f.project))
	task := &models.Task{ProjectID: f.project.ID, Title: "Existing upstream PR", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	require.NoError(t, f.taskRepo.Create(ctx, task))
	implementation := automationNodeByKey(t, f.definition, "implementation")
	binding := models.AutomationBinding{AutomationID: f.definition.Automation.ID, VersionID: f.definition.Version.ID, NodeID: implementation.ID}
	automationContext := models.AutomationContext{ProjectID: f.project.ID, Bindings: []models.AutomationBinding{binding}}
	_, _, err := f.repo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: automationContext, Binding: binding, WorkItemKey: "github:example/runtime:issue:42", WorkItemKind: "github_issue", WorkItemTitle: "Issue 42", WorkItemStatus: models.AutomationWorkItemActive,
		ActivityKey: "implementation:" + task.ID, ActivityType: "implementation_task", ActivityStatus: models.AutomationActivityCompleted,
		Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: task.ID}},
		EventKey:  "implementation:" + task.ID, ToNodeID: implementation.ID, Transition: models.AutomationTransitionEntered,
	})
	require.NoError(t, err)
	return f, task
}

func TestAutomationReusedUpstreamPRTracksActualRepository(t *testing.T) {
	for _, useSavedURL := range []bool{false, true} {
		name := "returned URL"
		if useSavedURL {
			name = "saved URL fallback"
		}
		t.Run(name, func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			f, task := newUpstreamReviewTask(t, ctx)
			record := &models.TaskPullRequest{TaskID: task.ID, PRNumber: 7, PRURL: "https://github.com/upstream/original/pull/7", PRState: "open", HeadRepoURL: f.project.RepoURL, BaseBranch: "main"}
			require.NoError(t, f.stores.TaskPullRequests.Upsert(ctx, record))
			fork, err := ParseGitHubRepoURL(f.project.RepoURL)
			require.NoError(t, err)
			pr := &GitHubPullRequest{Number: 7, URL: record.PRURL, State: "open"}
			if useSavedURL {
				pr.URL = ""
			}
			opts := githubIssueRuntimeOptions{ProjectID: f.project.ID, AutomationRepo: f.repo}
			result := &OpenTaskPullRequestResult{PullRequest: pr, Record: record, ReusedExistingRecord: true}
			require.NoError(t, recordGitHubPullRequestOpened(ctx, opts, &fork, task, GitHubIssueActionRequest{IssueNumber: 42}, result))
			count := func(kind, id string) int {
				t.Helper()
				n, err := f.stores.Fixtures.CountAutomationResourceLinks(ctx, kind, id)
				require.NoError(t, err)
				return n
			}
			before := count("pull_request", "github:upstream/original:pull:7")
			require.Positive(t, before)
			require.Zero(t, count("pull_request", "github:example/runtime:pull:7"))
			require.Positive(t, count("github_issue", "github:example/runtime:issue:42"), "source issue must remain in the fork")
			require.Zero(t, count("github_issue", "github:upstream/original:issue:42"))
			require.NoError(t, recordGitHubPullRequestOpened(ctx, opts, &fork, task, GitHubIssueActionRequest{IssueNumber: 42}, result))
			require.Equal(t, before, count("pull_request", "github:upstream/original:pull:7"), "repeat publication should reuse tracking")
			waiting, err := f.stores.Fixtures.CountMatchingWorkItems(ctx, storefixture.WorkItemMatch{AutomationID: f.definition.Automation.ID, Status: "waiting"})
			require.NoError(t, err)
			require.Equal(t, 1, waiting, "workflow must wait for the upstream PR before refresh")
			now := time.Now().UTC().Truncate(time.Second)
			require.NoError(t, f.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, task.ID, now.Add(-time.Hour)))
			provider := &upstreamTrackingProvider{fakeAutomationPullRequestProvider: fakeAutomationPullRequestProvider{pull: GitHubPullRequest{Number: 7, URL: record.PRURL, State: "closed", Merged: true}}}
			_, err = NewAutomationExternalStateService(f.repo, f.stores.TaskPullRequests, f.stores.Projects, provider).Refresh(ctx, f.project.ID, f.definition.Automation.ID, now)
			require.NoError(t, err)
			require.Equal(t, "upstream/original", provider.requestedRepo)
			completed, err := f.stores.Fixtures.CountMatchingWorkItems(ctx, storefixture.WorkItemMatch{AutomationID: f.definition.Automation.ID, Status: "completed"})
			require.NoError(t, err)
			require.Equal(t, 1, completed, "upstream merge must advance the waiting workflow")
		})
	}
}

func publishReviewPR(t *testing.T, ctx context.Context, f automationRuntimeFixture, task *models.Task, number int, url string) {
	t.Helper()
	fork, err := ParseGitHubRepoURL(f.project.RepoURL)
	require.NoError(t, err)
	opts := githubIssueRuntimeOptions{ProjectID: f.project.ID, AutomationRepo: f.repo}
	record := &models.TaskPullRequest{TaskID: task.ID, PRNumber: number, PRURL: url, PRState: "open", HeadRepoURL: f.project.RepoURL, BaseBranch: "main"}
	require.NoError(t, f.stores.TaskPullRequests.Upsert(ctx, record))
	result := &OpenTaskPullRequestResult{Created: true, Record: record, PullRequest: &GitHubPullRequest{Number: number, URL: url, State: "open"}}
	require.NoError(t, recordGitHubPullRequestOpened(ctx, opts, &fork, task, GitHubIssueActionRequest{IssueNumber: 42}, result))
}

func TestAutomationReplacementPRTakesOverReview(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	f, task := newUpstreamReviewTask(t, ctx)
	publishReviewPR(t, ctx, f, task, 77, "https://github.com/upstream/original/pull/77")
	provider := &upstreamTrackingProvider{}
	external := NewAutomationExternalStateService(f.repo, f.stores.TaskPullRequests, f.stores.Projects, provider)
	original, err := f.repo.ListAutomationPullRequests(ctx, f.project.ID, f.definition.Automation.ID, 1)
	require.NoError(t, err)
	require.Len(t, original, 1)
	require.NoError(t, external.reconcilePullRequestState(ctx, f.project.ID, f.definition.Automation.ID, &original[0], original[0].ResourceID, "closed"))

	// Replacing the closed PR puts the same work item back into review.
	const replacement = "https://github.com/upstream/original/pull/87"
	publishReviewPR(t, ctx, f, task, 87, replacement)
	waiting, err := f.stores.Fixtures.CountMatchingWorkItems(ctx, storefixture.WorkItemMatch{AutomationID: f.definition.Automation.ID, Status: "waiting"})
	require.NoError(t, err)
	require.Equal(t, 1, waiting)
	tracked, err := f.repo.ListAutomationPullRequests(ctx, f.project.ID, f.definition.Automation.ID, 20)
	require.NoError(t, err)
	require.Len(t, tracked, 1)
	require.Equal(t, "github:upstream/original:pull:87", tracked[0].ResourceID)

	// The composer can change View PR without taking over workflow review.
	manual := &models.TaskPullRequest{TaskID: task.ID, PRNumber: 99, PRURL: f.project.RepoURL + "/pull/99", PRState: "open", HeadRepoURL: f.project.RepoURL, BaseBranch: "main"}
	require.NoError(t, f.stores.TaskPullRequests.Upsert(ctx, manual))
	now := time.Now().UTC()
	require.NoError(t, f.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, task.ID, now.Add(-time.Hour)))
	provider.pull = GitHubPullRequest{Number: 87, URL: replacement, State: "closed", Merged: true}
	_, err = external.Refresh(ctx, f.project.ID, f.definition.Automation.ID, now)
	require.NoError(t, err)
	require.Equal(t, "upstream/original", provider.requestedRepo)
	completed, err := f.stores.Fixtures.CountMatchingWorkItems(ctx, storefixture.WorkItemMatch{AutomationID: f.definition.Automation.ID, Status: "completed"})
	require.NoError(t, err)
	require.Equal(t, 1, completed)
	latest, err := f.stores.TaskPullRequests.GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, manual.PRURL, latest.PRURL)
	require.Equal(t, "open", latest.PRState)
}

func TestAutomationRetryPreservesReusedManualReview(t *testing.T) {
	for state, status := range map[string]string{"open": "waiting", "closed": "failed", "merged": "completed"} {
		t.Run(state, func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			f, task := newUpstreamReviewTask(t, ctx)
			automationID := f.definition.Automation.ID
			fork, err := ParseGitHubRepoURL(f.project.RepoURL)
			require.NoError(t, err)
			const upstream = "https://github.com/upstream/original"
			record := &models.TaskPullRequest{TaskID: task.ID, PRNumber: 77, PRURL: upstream + "/pull/77", PRState: "open", PublishedHeadSHA: "first-commit"}
			require.NoError(t, f.stores.TaskPullRequests.Upsert(ctx, record))
			opts := githubIssueRuntimeOptions{ProjectID: f.project.ID, AutomationRepo: f.repo, ExecutionID: "first"}
			req := GitHubIssueActionRequest{IssueNumber: 42}
			if state != "open" {
				// In the open case the automatic publication never reached review.
				require.NoError(t, recordGitHubPullRequestReview(ctx, opts, &fork, task, req, "github:upstream/original:pull:77", record.PublishedHeadSHA, ""))
			}

			// Choosing an existing fork PR leaves View PR on the newer upstream PR.
			const manual = "github:example/runtime:pull:87"
			require.NoError(t, recordGitHubPullRequestReview(ctx, opts, &fork, task, req, manual, record.PublishedHeadSHA, automationID))
			tracked := func() models.AutomationPullRequest {
				t.Helper()
				prs, err := f.repo.ListAutomationPullRequests(ctx, f.project.ID, automationID, 1)
				require.NoError(t, err)
				require.Len(t, prs, 1)
				return prs[0]
			}
			before := tracked()
			require.Equal(t, manual, before.ResourceID)
			external := NewAutomationExternalStateService(f.repo, f.stores.TaskPullRequests, f.stores.Projects, opts.GitHub)
			require.NoError(t, external.reconcilePullRequestState(ctx, f.project.ID, automationID, &before, manual, state))
			opts.ExecutionID = "no-changes"
			require.NoError(t, resumeGitHubPullRequestReview(ctx, opts, &f.project, task, automationID, req, upstream, record))
			require.Equal(t, before.ReviewKey, tracked().ReviewKey)
			require.Equal(t, 1, f.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: automationID, Status: status}))

			// A newer automatic push that stopped before registration still needs recovery.
			record.PublishedHeadSHA = "next-commit"
			require.NoError(t, f.stores.TaskPullRequests.Upsert(ctx, record))
			opts.ExecutionID = "recover-next"
			require.NoError(t, resumeGitHubPullRequestReview(ctx, opts, &f.project, task, automationID, req, upstream, record))
			require.Equal(t, "github:upstream/original:pull:77", tracked().ResourceID)
			require.Equal(t, 1, f.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: automationID, Status: "waiting"}))
		})
	}
}

func TestAutomationRetryRestoresReviewForReopenedPR(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	f, task := newUpstreamReviewTask(t, ctx)
	const upstream = "https://github.com/upstream/original"
	const url = upstream + "/pull/77"
	publishReviewPR(t, ctx, f, task, 77, url)
	automationID := f.definition.Automation.ID
	provider := &upstreamTrackingProvider{}
	provider.pull = GitHubPullRequest{Number: 77, URL: url, State: "closed"}
	external := NewAutomationExternalStateService(f.repo, f.stores.TaskPullRequests, f.stores.Projects, provider)
	now := time.Now().UTC()
	require.NoError(t, f.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, task.ID, now.Add(-time.Hour)))
	_, err := external.Refresh(ctx, f.project.ID, automationID, now)
	require.NoError(t, err)
	record, err := f.stores.TaskPullRequests.GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", record.PRState)
	opts := githubIssueRuntimeOptions{ProjectID: f.project.ID, AutomationRepo: f.repo}
	req := GitHubIssueActionRequest{IssueNumber: 42}
	retry := func(run string) {
		t.Helper()
		opts.ExecutionID = run
		require.NoError(t, resumeGitHubPullRequestReview(ctx, opts, &f.project, task, automationID, req, upstream, record))
	}
	retry("still-closed")
	require.Equal(t, 1, f.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: automationID, Status: "failed"}))

	// The push to the reopened PR was saved, but registration stopped before review.
	record.PRState, record.PublishedHeadSHA = "open", "new-commit"
	require.NoError(t, f.stores.TaskPullRequests.Upsert(ctx, record))
	fork, err := ParseGitHubRepoURL(f.project.RepoURL)
	require.NoError(t, err)
	opts.AutomationRepo = failingPRRegistrationStore{f.repo, models.AutomationTransitionWaiting}
	result := &OpenTaskPullRequestResult{Record: record, PullRequest: &GitHubPullRequest{Number: 77, URL: url, State: "open"}}
	require.ErrorContains(t, recordGitHubPullRequestOpened(ctx, opts, &fork, task, req, result), "temporary registration failure")
	opts.AutomationRepo = f.repo
	retry("recovered")
	retry("unchanged")
	require.Equal(t, 1, f.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: automationID, Status: "waiting"}))
	tracked, err := f.repo.ListAutomationPullRequests(ctx, f.project.ID, automationID, 1)
	require.NoError(t, err)
	require.Len(t, tracked, 1)
	require.Equal(t, "github:upstream/original:pull:77:review:recovered", tracked[0].ReviewKey)
}

func TestAutomationExternalRefreshCountsEachClosureAfterRepublication(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	f, task := newUpstreamReviewTask(t, ctx)
	fork, err := ParseGitHubRepoURL(f.project.RepoURL)
	require.NoError(t, err)
	const url = "https://github.com/upstream/original/pull/77"
	provider := &upstreamTrackingProvider{}
	provider.pull = GitHubPullRequest{Number: 77, URL: url, State: "closed"}
	external := NewAutomationExternalStateService(f.repo, f.stores.TaskPullRequests, f.stores.Projects, provider)
	automationID := f.definition.Automation.ID
	for i, run := range []string{"first", "after-reopen"} {
		record := &models.TaskPullRequest{TaskID: task.ID, PRNumber: 77, PRURL: url, PRState: "open"}
		require.NoError(t, f.stores.TaskPullRequests.Upsert(ctx, record))
		opts := githubIssueRuntimeOptions{ProjectID: f.project.ID, AutomationRepo: f.repo, ExecutionID: run}
		result := &OpenTaskPullRequestResult{Created: i == 0, ReusedExistingRecord: i != 0, Record: record,
			PullRequest: &GitHubPullRequest{Number: 77, URL: url, State: "open"}}
		require.NoError(t, recordGitHubPullRequestOpened(ctx, opts, &fork, task, GitHubIssueActionRequest{IssueNumber: 42}, result))
		require.Equal(t, 1, f.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: automationID, Status: "waiting"}))

		// Repeated checks of the same closure should record exactly one failure.
		for range 2 {
			now := time.Now().UTC()
			require.NoError(t, f.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, task.ID, now.Add(-time.Hour)))
			_, err := external.Refresh(ctx, f.project.ID, automationID, now)
			require.NoError(t, err)
			require.Equal(t, 1, f.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: automationID, Status: "failed"}), run)
			count, err := f.stores.Fixtures.CountMatchingTransitions(ctx, storefixture.TransitionMatch{AutomationID: automationID, State: "failed"})
			require.NoError(t, err)
			require.Equal(t, i+1, count, run)
		}
	}
}

func TestAutomationExternalRefreshIgnoresClosureBeforeRepublication(t *testing.T) {
	for _, manual := range []bool{false, true} {
		name := "workflow PR in View PR"
		if manual {
			name = "manual PR in View PR"
		}
		t.Run(name, func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			f, task := newUpstreamReviewTask(t, ctx)
			fork, err := ParseGitHubRepoURL(f.project.RepoURL)
			require.NoError(t, err)
			const url = "https://github.com/upstream/original/pull/77"
			automationID := f.definition.Automation.ID
			pulls := f.stores.TaskPullRequests
			publish := func(run string) {
				t.Helper()
				record := &models.TaskPullRequest{TaskID: task.ID, PRNumber: 77, PRURL: url, PRState: "open", PublishedHeadSHA: run}
				if manual && run == "reopened" {
					record.PRNumber, record.PRURL = 99, f.project.RepoURL+"/pull/99"
				}
				require.NoError(t, pulls.Upsert(ctx, record))
				opts := githubIssueRuntimeOptions{ProjectID: f.project.ID, AutomationRepo: f.repo, ExecutionID: run}
				result := &OpenTaskPullRequestResult{PullRequest: &GitHubPullRequest{Number: 77, URL: url, State: "open", HeadSHA: run}}
				require.NoError(t, recordGitHubPullRequestOpened(ctx, opts, &fork, task, GitHubIssueActionRequest{IssueNumber: 42}, result))
			}
			publish("first")
			provider := &fakeGitHubIssueRuntimeProvider{}
			external := NewAutomationExternalStateService(f.repo, pulls, f.stores.Projects, provider)
			closePR := func(duringRequest func()) {
				t.Helper()
				provider.getPullRequestFn = func(_ context.Context, repo *GitHubRepoRef, n int) (*GitHubPullRequest, error) {
					require.Equal(t, 77, n)
					if duringRequest != nil {
						duringRequest()
					}
					return &GitHubPullRequest{Number: n, URL: url, State: "closed"}, nil
				}
				now := time.Now().UTC()
				require.NoError(t, f.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, task.ID, now.Add(-time.Hour)))
				_, err := external.Refresh(ctx, f.project.ID, automationID, now)
				require.NoError(t, err)
			}
			closePR(nil)
			require.Equal(t, 1, f.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: automationID, Status: "failed"}))
			if manual {
				require.NoError(t, pulls.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 99, PRURL: f.project.RepoURL + "/pull/99", PRState: "open"}))
			}
			closePR(func() { publish("reopened") })
			latest, err := pulls.GetByTaskID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, "open", latest.PRState)
			require.Equal(t, "reopened", latest.PublishedHeadSHA)
			require.Equal(t, 1, f.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: automationID, Status: "waiting"}))
			closePR(nil)
			require.Equal(t, 1, f.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: automationID, Status: "failed"}))
		})
	}
}

func TestAutomationReviewReturnsToReusedPullRequest(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	f, task := newUpstreamReviewTask(t, ctx)
	fork, err := ParseGitHubRepoURL(f.project.RepoURL)
	require.NoError(t, err)
	upstream := &models.TaskPullRequest{TaskID: task.ID, PRNumber: 77, PRURL: "https://github.com/upstream/original/pull/77", PRState: "open"}
	local := &models.TaskPullRequest{TaskID: task.ID, PRNumber: 87, PRURL: f.project.RepoURL + "/pull/87", PRState: "open"}
	publish := func(run string, record *models.TaskPullRequest, created bool) {
		t.Helper()
		if created {
			require.NoError(t, f.stores.TaskPullRequests.Upsert(ctx, record))
		}
		opts := githubIssueRuntimeOptions{ProjectID: f.project.ID, AutomationRepo: f.repo, ExecutionID: run}
		result := &OpenTaskPullRequestResult{Created: created, ReusedRemote: !created, Record: record,
			PullRequest: &GitHubPullRequest{Number: record.PRNumber, URL: record.PRURL, State: "open"}}
		require.NoError(t, recordGitHubPullRequestOpened(ctx, opts, &fork, task, GitHubIssueActionRequest{IssueNumber: 42}, result))
	}
	publish("first", upstream, true)
	publish("second", local, true)
	publish("third", upstream, false)
	publish("second", local, false) // A delayed retry of the earlier run must not move review back to the fork.

	tracked, err := f.repo.ListAutomationPullRequests(ctx, f.project.ID, f.definition.Automation.ID, 20)
	require.NoError(t, err)
	require.Len(t, tracked, 1)
	require.Equal(t, "github:upstream/original:pull:77", tracked[0].ResourceID)
	require.Equal(t, local.PRURL, tracked[0].PRURL)
	count, err := f.stores.Fixtures.CountAutomationResourceLinks(ctx, "pull_request", tracked[0].ResourceID)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	now := time.Now().UTC()
	require.NoError(t, f.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, task.ID, now.Add(-time.Hour)))
	provider := &upstreamTrackingProvider{}
	provider.pull = GitHubPullRequest{Number: 77, URL: upstream.PRURL, State: "closed", Merged: true}
	_, err = NewAutomationExternalStateService(f.repo, f.stores.TaskPullRequests, f.stores.Projects, provider).Refresh(ctx, f.project.ID, f.definition.Automation.ID, now)
	require.NoError(t, err)
	require.Equal(t, "upstream/original", provider.requestedRepo)
	require.Equal(t, 1, f.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: f.definition.Automation.ID, Status: "completed"}))
	latest, err := f.stores.TaskPullRequests.GetByTaskID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, local.PRURL, latest.PRURL)
	require.Equal(t, "open", latest.PRState)
}

func TestAutomationExternalRefreshIgnoresSupersededPullRequest(t *testing.T) {
	for _, tc := range []struct {
		name            string
		merged          bool
		number          int
		url, resourceID string
	}{
		{"closed", false, 87, "https://github.com/upstream/original/pull/87", "github:upstream/original:pull:87"},
		{"merged", true, 87, "https://github.com/upstream/original/pull/87", "github:upstream/original:pull:87"},
		{"same number in fork", false, 77, "https://github.com/example/runtime/pull/77", "github:example/runtime:pull:77"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			f, task := newUpstreamReviewTask(t, ctx)
			pulls := f.stores.TaskPullRequests
			const original = "https://github.com/upstream/original/pull/77"
			publishReviewPR(t, ctx, f, task, 77, original)
			// View PR already points at a manual PR, so its link cannot identify the workflow's current PR.
			require.NoError(t, pulls.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 99, PRURL: f.project.RepoURL + "/pull/99", PRState: "open"}))
			now := time.Now().UTC()
			require.NoError(t, f.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, task.ID, now.Add(-time.Hour)))
			provider := &fakeGitHubIssueRuntimeProvider{getPullRequestFn: func(_ context.Context, repo *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
				require.Equal(t, "upstream/original", repo.FullName)
				require.Equal(t, 77, number)
				publishReviewPR(t, ctx, f, task, tc.number, tc.url)
				return &GitHubPullRequest{Number: 77, URL: original, State: "closed", Merged: tc.merged}, nil
			}}
			_, err := NewAutomationExternalStateService(f.repo, pulls, f.stores.Projects, provider).Refresh(ctx, f.project.ID, f.definition.Automation.ID, now)
			require.NoError(t, err)
			require.Equal(t, 1, f.matchingWorkItems(t, storefixture.WorkItemMatch{AutomationID: f.definition.Automation.ID, Status: "waiting"}))
			require.Zero(t, f.matchingActivities(t, storefixture.ActivityMatch{AutomationID: f.definition.Automation.ID, Type: "pull_request_state"}))
			tracked, err := f.repo.ListAutomationPullRequests(ctx, f.project.ID, f.definition.Automation.ID, 20)
			require.NoError(t, err)
			require.Len(t, tracked, 1)
			require.Equal(t, tc.resourceID, tracked[0].ResourceID)
		})
	}
}

func TestAutomationExternalRefreshPreservesConcurrentPublication(t *testing.T) {
	const original = "https://github.com/upstream/original/pull/77"
	for _, tc := range []struct {
		name           string
		number         int
		url, wantState string
	}{
		{"manual PR", 87, "https://github.com/example/runtime/pull/87", "open"},
		{"same number in fork", 77, "https://github.com/example/runtime/pull/77", "open"},
		{"new push to same PR", 77, original, "merged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			f, task := newUpstreamReviewTask(t, ctx)
			fork, err := ParseGitHubRepoURL(f.project.RepoURL)
			require.NoError(t, err)
			pulls := f.stores.TaskPullRequests
			record := &models.TaskPullRequest{TaskID: task.ID, PRNumber: 77, PRURL: original, PRState: "open", PublishedHeadSHA: "old"}
			require.NoError(t, pulls.Upsert(ctx, record))
			opts := githubIssueRuntimeOptions{ProjectID: f.project.ID, AutomationRepo: f.repo}
			result := &OpenTaskPullRequestResult{Created: true, Record: record, PullRequest: &GitHubPullRequest{Number: 77, URL: original, State: "open"}}
			require.NoError(t, recordGitHubPullRequestOpened(ctx, opts, &fork, task, GitHubIssueActionRequest{IssueNumber: 42}, result))
			now := time.Now().UTC()
			require.NoError(t, f.stores.Fixtures.SetTaskPullRequestUpdatedAt(ctx, task.ID, now.Add(-time.Hour)))
			provider := &fakeGitHubIssueRuntimeProvider{getPullRequestFn: func(ctx context.Context, repo *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
				require.Equal(t, "upstream/original", repo.FullName)
				require.Equal(t, 77, number)
				// Publish while the status request is in flight, before GitHub responds.
				require.NoError(t, pulls.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: tc.number, PRURL: tc.url, PRState: "open", PublishedHeadSHA: "new"}))
				return &GitHubPullRequest{Number: 77, URL: original, State: "closed", Merged: true}, nil
			}}
			_, err = NewAutomationExternalStateService(f.repo, pulls, f.stores.Projects, provider).Refresh(ctx, f.project.ID, f.definition.Automation.ID, now)
			require.NoError(t, err)
			latest, err := pulls.GetByTaskID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, tc.url, latest.PRURL)
			require.Equal(t, tc.number, latest.PRNumber)
			require.Equal(t, tc.wantState, latest.PRState)
			require.Equal(t, "new", latest.PublishedHeadSHA)
		})
	}
}
