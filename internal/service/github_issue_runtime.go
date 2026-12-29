package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/chatcontrol"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
)

type GitHubIssueRuntimeProvider interface {
	ResolveRepo(ctx context.Context, repoURL, repoPath string) (*GitHubRepoRef, error)
	DefaultBranch(ctx context.Context, repo *GitHubRepoRef) (string, error)
	PublishBranch(ctx context.Context, repo *GitHubRepoRef, publishReq GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error)
	GetPullRequest(ctx context.Context, repo *GitHubRepoRef, number int) (*GitHubPullRequest, error)
	FindPullRequestByBranch(ctx context.Context, repo *GitHubRepoRef, branch string) (*GitHubPullRequest, error)
	CreatePullRequest(ctx context.Context, repo *GitHubRepoRef, createReq GitHubCreatePullRequestRequest) (*GitHubPullRequest, error)
	EnsureIssueLabels(ctx context.Context, repo *GitHubRepoRef, labels []string) error
	CreateIssue(ctx context.Context, repo *GitHubRepoRef, createReq GitHubCreateIssueRequest) (*GitHubIssue, error)
	GetIssue(ctx context.Context, repo *GitHubRepoRef, issueNumber int) (*GitHubIssue, error)
	GetAuthenticatedUser(ctx context.Context) (*GitHubAuthenticatedUser, error)
	GetAuthenticatedUserForRepo(ctx context.Context, repo *GitHubRepoRef) (*GitHubAuthenticatedUser, error)
	ListAuthenticatedAssignedIssues(ctx context.Context, repo *GitHubRepoRef) (*GitHubAuthenticatedUser, []GitHubIssue, error)
	ListAuthenticatedCreatedIssues(ctx context.Context, repo *GitHubRepoRef) (*GitHubAuthenticatedUser, []GitHubIssue, error)
	ListAssignedIssues(ctx context.Context, repo *GitHubRepoRef, assignee string) ([]GitHubIssue, error)
	ListAssignedIssuesWithPullRequests(ctx context.Context, repo *GitHubRepoRef, assignee string) ([]GitHubIssueWithPullRequest, error)
	FindPullRequestForIssue(ctx context.Context, repo *GitHubRepoRef, issueNumber int) (*GitHubPullRequest, error)
	ListPullRequestFeedback(ctx context.Context, repo *GitHubRepoRef, prNumber int) ([]GitHubPullRequestFeedback, error)
	CommentOnIssue(ctx context.Context, repo *GitHubRepoRef, issueNumber int, bodyText string) error
	AddLabelsToIssue(ctx context.Context, repo *GitHubRepoRef, issueNumber int, labels []string) error
	CloseIssue(ctx context.Context, repo *GitHubRepoRef, issueNumber int) error
	GlobalAPIEndpoint(ctx context.Context) string
}

const (
	automationGitHubIssueDedupLeaseDuration      = 2 * time.Minute
	automationGitHubIssueDedupPersistenceTimeout = 5 * time.Second
)

type githubIssueRuntimeOptions struct {
	TaskID                   string
	ExecutionID              string
	WorkerSvc                *WorkerService
	ProjectID                string
	ProjectRepo              persistence.ProjectStore
	TaskRepo                 persistence.TaskStore
	TaskPullRequestRepo      persistence.TaskPullRequestStore
	TaskCommitStatRepo       persistence.TaskCommitStatStore
	GitHubPRFeedbackRepo     persistence.GitHubPRFeedbackStore
	GitHubAuthRepo           persistence.GitHubAuthStore
	AutomationRepo           persistence.AutomationStore
	GitHub                   GitHubIssueRuntimeProvider
	AfterPRFeedbackForwarded func(taskID string)
	AfterPullRequestOpened   func(taskID string, result *OpenTaskPullRequestResult)
	TaskCreatedVia           string
	SuppressIssueComments    bool
}

type githubCreateIssueRuntimeInput struct {
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	Labels    []string `json:"labels"`
	Assignees []string `json:"assignees"`
	RepoURL   string   `json:"repo_url"`
}

func buildGitHubIssueRuntimeTools(opts githubIssueRuntimeOptions) *llmcontracts.RuntimeTools {
	if opts.GitHub == nil || opts.ProjectRepo == nil || strings.TrimSpace(opts.ProjectID) == "" {
		return nil
	}
	defs := gitHubIssueRuntimeToolDefs(opts.SuppressIssueComments)
	if len(defs) == 0 {
		return nil
	}
	handlers := buildGitHubIssueRuntimeHandlers(opts)
	return &llmcontracts.RuntimeTools{
		Definitions: defs,
		Executor:    chatcontrol.BuildRuntimeToolExecutorForActions(models.ChatModeOrchestrate, chatcontrol.SurfaceWeb, handlers, runtimeToolDefinitionSet(defs)),
	}
}

func gitHubIssueRuntimeToolDefs(suppressIssueComments bool) []llmcontracts.RuntimeToolDefinition {
	defs := chatcontrol.ToolDefsForContext(models.ChatModeOrchestrate, chatcontrol.SurfaceWeb, false)
	filtered := make([]llmcontracts.RuntimeToolDefinition, 0, 6)
	for _, def := range defs {
		if strings.HasPrefix(strings.ToLower(def.Name), "github_") && (!suppressIssueComments || def.Name != "github_comment_on_issue") {
			filtered = append(filtered, def)
		}
	}
	return filtered
}

func runtimeToolDefinitionSet(defs []llmcontracts.RuntimeToolDefinition) map[string]bool {
	out := make(map[string]bool, len(defs))
	for _, def := range defs {
		name := strings.ToLower(strings.TrimSpace(def.Name))
		if name != "" {
			out[name] = true
		}
	}
	return out
}

func buildGitHubIssueRuntimeHandlers(opts githubIssueRuntimeOptions) map[string]chatcontrol.RuntimeActionHandler {
	// The native service can defer dispatch past channel review and rate limits.
	nativeService, native := opts.GitHub.(*GitHubService)
	if opts.GitHub != nil && opts.WorkerSvc != nil && opts.WorkerSvc.runOrganizations != nil {
		opts.GitHub = guardGitHubRuntimeProvider(opts)
	}
	core := NewGitHubIssueActionCore(opts.GitHub, opts.GitHubAuthRepo, opts.ProjectID, chatcontrol.DecodeRuntimeToolInput,
		func(ctx context.Context, repoURL string) (*GitHubRepoRef, error) {
			return resolveGitHubRepoForRuntimeToolURL(ctx, opts, repoURL)
		})
	filterAndRecordAssigned := func(ctx context.Context, repo *GitHubRepoRef, issues []GitHubIssue) ([]GitHubIssue, error) {
		filtered, err := filterGitHubAssignedIssuesForAutomationInbox(ctx, opts, repo, issues)
		if err != nil {
			return nil, err
		}
		if err := recordGitHubAssignedIssues(ctx, opts, repo, filtered); err != nil {
			return nil, err
		}
		return filtered, nil
	}
	handlers := map[string]chatcontrol.RuntimeActionHandler{
		"github_create_issue": func(ctx context.Context, input json.RawMessage) (string, error) {
			var req githubCreateIssueRuntimeInput
			if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
				return "", err
			}
			automationBound, err := applyAutomationGitHubIssueConfiguration(ctx, opts, &req)
			if err != nil {
				return "", err
			}
			repo, err := resolveGitHubRepoForRuntimeToolURL(ctx, opts, req.RepoURL)
			if err != nil {
				return "", err
			}
			requiredLabels := []string(nil)
			if automationBound && len(req.Labels) > 0 {
				requiredLabels = append(requiredLabels, req.Labels...)
			}
			activityKey := githubIssueCreationActivityKey(ctx, repo, req)
			automationContext, hasAutomationContext := AutomationContextFromContext(ctx)
			var reservedBindings []models.AutomationBinding
			var reconciliationBindings []models.AutomationBinding
			var dedupSourceBindings []models.AutomationBinding
			reservationNeedsReconciliation := false
			if opts.AutomationRepo != nil && hasAutomationContext {
				for _, binding := range automationContext.Bindings {
					if binding.InvocationID == "" {
						continue
					}
					effectiveBinding, bindingErr := effectiveAutomationGitHubIssueBinding(ctx, opts, binding)
					if bindingErr != nil {
						return "", bindingErr
					}
					if effectiveBinding.InvocationID == "" {
						continue
					}
					issueNode, nodeErr := opts.AutomationRepo.GetConnectedNodeByRole(ctx, opts.ProjectID, effectiveBinding.AutomationID, effectiveBinding.VersionID, effectiveBinding.NodeID, "create_github_issue", true)
					if nodeErr != nil {
						return "", nodeErr
					}
					if issueNode == nil {
						continue
					}
					dedupSourceBindings = append(dedupSourceBindings, effectiveBinding)
					effectiveBinding.NodeID = issueNode.ID
					resourceID, reserveErr := opts.AutomationRepo.ReserveExternalActivity(ctx, opts.ProjectID, effectiveBinding,
						activityKey, "create_github_issue", "github_issue")
					if errors.Is(reserveErr, persistence.ErrAutomationExternalReconciliation) {
						reservationNeedsReconciliation = true
						reconciliationBindings = append(reconciliationBindings, effectiveBinding)
						continue
					}
					if reserveErr != nil {
						return "", reserveErr
					}
					if resourceID != "" {
						reservationNeedsReconciliation = true
						reconciliationBindings = append(reconciliationBindings, effectiveBinding)
						continue
					}
					reservedBindings = append(reservedBindings, effectiveBinding)
				}
			}
			var dedupFingerprint, dedupOwner string
			var dedupClaim persistence.AutomationGitHubIssueDedupClaim
			if automationBound {
				if opts.AutomationRepo == nil {
					return "", errors.New("automation repository unavailable for GitHub issue duplicate protection")
				}
				taskID, executionID, hasExecution := AutomationExecutionFromContext(ctx)
				if !hasAutomationContext || !hasExecution {
					return "", errors.New("complete Automation source is required for GitHub issue creation")
				}
				dedupSourceContext := automationContext
				if len(dedupSourceBindings) > 0 {
					dedupSourceContext = models.AutomationContext{ProjectID: automationContext.ProjectID, Bindings: dedupSourceBindings}
				}
				dedupFingerprint = githubIssueDedupFingerprint(req.Title)
				dedupOwner = activityKey
				dedupClaim, err = opts.AutomationRepo.AcquireGitHubIssueDedupLease(ctx, opts.ProjectID, repo.FullName, dedupFingerprint,
					dedupOwner, persistence.AutomationGitHubIssueDedupSource{Context: dedupSourceContext, TaskID: taskID, ExecutionID: executionID},
					time.Now().UTC(), automationGitHubIssueDedupLeaseDuration)
				if err != nil {
					if releaseErr := releaseGitHubIssueActivityReservationsDetached(ctx, opts, reservedBindings, activityKey); releaseErr != nil {
						return "", releaseErr
					}
					return "", err
				}
				// Managed creation provisions labels in the same reviewed action.
				// Reuse reads the issue first and repairs only missing labels.
				if len(requiredLabels) > 0 && (!native || (dedupClaim.IssueNumber > 0 && nativeService.channelRouter.LegacyAllowed(ctx, repo.ProjectID, "github"))) {
					if err := opts.GitHub.EnsureIssueLabels(ctx, repo, requiredLabels); err != nil {
						releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), automationGitHubIssueDedupPersistenceTimeout)
						if dedupClaim.IssueNumber == 0 {
							_ = opts.AutomationRepo.ReleaseGitHubIssueDedupLease(releaseCtx, opts.ProjectID, repo.FullName, dedupFingerprint, dedupOwner)
						}
						_ = releaseGitHubIssueActivityReservations(releaseCtx, opts, reservedBindings, activityKey)
						cancel()
						return "", fmt.Errorf("ensuring GitHub issue labels: %w", err)
					}
				}
				if dedupClaim.IssueNumber > 0 {
					issue := githubIssueFromCanonicalResource(githubIssueResourceID(repo, dedupClaim.IssueNumber))
					if len(requiredLabels) > 0 {
						issue, err = ensureReusedGitHubIssueLabels(ctx, opts.GitHub, repo, dedupClaim.IssueNumber, requiredLabels, func(ctx context.Context) error {
							_, err := opts.AutomationRepo.AcquireGitHubIssueDedupLease(ctx, opts.ProjectID, repo.FullName, dedupFingerprint, dedupOwner, dedupClaim.Source, time.Now().UTC(), automationGitHubIssueDedupLeaseDuration)
							return err
						})
						if err != nil {
							_ = releaseGitHubIssueActivityReservationsDetached(ctx, opts, reservedBindings, activityKey)
							return "", fmt.Errorf("%w: verifying reused GitHub issue #%d labels: %v",
								persistence.ErrAutomationExternalReconciliation, dedupClaim.IssueNumber, err)
						}
					}
					_, projectionErr := repairAutomationGitHubIssueProjection(opts, repo, req.Title, dedupClaim)
					if projectionErr != nil {
						_ = releaseGitHubIssueActivityReservationsDetached(ctx, opts, reservedBindings, activityKey)
						return "", fmt.Errorf("%w: repairing created GitHub issue #%d projection: %v", persistence.ErrAutomationExternalReconciliation, dedupClaim.IssueNumber, projectionErr)
					}
					cleanupBindings := append(reservedBindings, reconciliationBindings...)
					if releaseErr := releaseGitHubIssueActivityReservationsDetached(ctx, opts, cleanupBindings, activityKey); releaseErr != nil {
						return "", releaseErr
					}
					return githubIssueJSON(map[string]any{"ok": true, "issue": issue, "reused": true})
				}
				if reservationNeedsReconciliation {
					releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), automationGitHubIssueDedupPersistenceTimeout)
					_ = opts.AutomationRepo.ReleaseGitHubIssueDedupLease(releaseCtx, opts.ProjectID, repo.FullName, dedupFingerprint, dedupOwner)
					cancel()
					if releaseErr := releaseGitHubIssueActivityReservationsDetached(ctx, opts, reservedBindings, activityKey); releaseErr != nil {
						return "", releaseErr
					}
					return "", persistence.ErrAutomationExternalReconciliation
				}
			}
			var dispatch *persistence.GitHubIssueDispatch
			if dedupFingerprint != "" {
				dispatch = &persistence.GitHubIssueDispatch{Store: opts.AutomationRepo, Project: opts.ProjectID, Repository: repo.FullName, Fingerprint: dedupFingerprint,
					ReviewedIssue: persistence.ReviewedIssue{Claim: dedupClaim, TaskCreatedVia: opts.TaskCreatedVia},
				}
				ctx = persistence.WithIssueDispatch(ctx, dispatch)
				if !native {
					err = markIssueDispatch(ctx)
				}
			}
			var issue *GitHubIssue
			if err == nil {
				issue, err = opts.GitHub.CreateIssue(ctx, repo, GitHubCreateIssueRequest{
					Title: req.Title, Body: req.Body, Labels: req.Labels, Assignees: req.Assignees,
					EnsureLabels: native && len(requiredLabels) > 0,
				})
			}
			if dispatch != nil && (!dispatch.Dispatched || dispatch.ConfirmedUnsent) {
				// Pending reviews carry the source needed to claim the issue again on approval.
				return "", errors.Join(err, releaseIssueDispatch(ctx, dispatch), releaseGitHubIssueActivityReservationsDetached(ctx, opts, reservedBindings, activityKey))
			}
			if err != nil {
				if dedupFingerprint != "" {
					return "", fmt.Errorf("%w: GitHub issue creation outcome is uncertain: %v", persistence.ErrAutomationExternalReconciliation, err)
				}
				return "", err
			}
			if issue == nil {
				if dedupFingerprint != "" {
					return "", fmt.Errorf("%w: GitHub issue creation returned no issue", persistence.ErrAutomationExternalReconciliation)
				}
				return "", errors.New("GitHub issue creation returned no issue")
			}
			if dispatch != nil {
				if err := completeIssueDispatch(ctx, dispatch, issue, req.Title, requiredLabels); err != nil {
					return "", err
				}
			} else if _, err := recordGitHubIssueCreated(ctx, opts, repo, issue, activityKey); err != nil {
				return "", err
			}
			return githubIssueJSON(map[string]any{"ok": true, "issue": issue})
		},
		"github_get_issue":           core.ExecuteGetIssue,
		"github_get_project_inbox":   core.ExecuteGetProjectInbox,
		"github_is_actor_authorized": core.ExecuteIsActorAuthorized,
		"github_list_my_assigned_issues": func(ctx context.Context, input json.RawMessage) (string, error) {
			req, err := core.request(input)
			if err != nil {
				return "", err
			}
			limit, offset, err := assignedIssueListPageForInput(input, req)
			if err != nil {
				return "", err
			}
			repo, err := resolveGitHubRepoForRuntimeToolURL(ctx, opts, req.RepoURL)
			if err != nil {
				return "", err
			}
			user, issues, err := opts.GitHub.ListAuthenticatedAssignedIssues(ctx, repo)
			if err != nil {
				return "", err
			}
			issues, err = filterAndRecordAssigned(ctx, repo, issues)
			if err != nil {
				return "", err
			}
			summaries, nextOffset := compactAssignedGitHubIssues(issues, limit, offset)
			return githubIssueJSON(map[string]any{"ok": true, "account": user, "issues": summaries, "returned": len(summaries), "total": len(issues), "offset": offset, "next_offset": nextOffset, "truncated": nextOffset > 0})
		},
		"github_list_existing_automation_issues": core.ExecuteListExistingAutomationIssues,
		"github_list_assigned_issues": func(ctx context.Context, input json.RawMessage) (string, error) {
			req, err := core.request(input)
			if err != nil {
				return "", err
			}
			limit, offset, err := assignedIssueListPageForInput(input, req)
			if err != nil {
				return "", err
			}
			assignee := strings.TrimSpace(req.Assignee)
			if assignee == "" {
				return "", fmt.Errorf("assignee is required")
			}
			if err := core.requireAuthorizedAssignee(ctx, assignee); err != nil {
				return "", err
			}
			repo, err := resolveGitHubRepoForRuntimeToolURL(ctx, opts, req.RepoURL)
			if err != nil {
				return "", err
			}
			issues, err := opts.GitHub.ListAssignedIssues(ctx, repo, assignee)
			if err != nil {
				return "", err
			}
			issues, err = filterAndRecordAssigned(ctx, repo, issues)
			if err != nil {
				return "", err
			}
			summaries, nextOffset := compactAssignedGitHubIssues(issues, limit, offset)
			return githubIssueJSON(map[string]any{"ok": true, "assignee": persistence.NormalizeGitHubLogin(assignee), "issues": summaries, "returned": len(summaries), "total": len(issues), "offset": offset, "next_offset": nextOffset, "truncated": nextOffset > 0})
		},
		"github_list_assigned_issues_with_prs": func(ctx context.Context, input json.RawMessage) (string, error) {
			req, err := core.request(input)
			if err != nil {
				return "", err
			}
			limit, offset, err := assignedIssueListPageForInput(input, req)
			if err != nil {
				return "", err
			}
			assignee := strings.TrimSpace(req.Assignee)
			if assignee == "" {
				return "", fmt.Errorf("assignee is required")
			}
			if err := core.requireAuthorizedAssignee(ctx, assignee); err != nil {
				return "", err
			}
			repo, err := resolveGitHubRepoForRuntimeToolURL(ctx, opts, req.RepoURL)
			if err != nil {
				return "", err
			}
			items, err := opts.GitHub.ListAssignedIssuesWithPullRequests(ctx, repo, assignee)
			if err != nil {
				return "", err
			}
			issues := make([]GitHubIssue, 0, len(items))
			for _, item := range items {
				issues = append(issues, item.Issue)
			}
			issues, err = filterAndRecordAssigned(ctx, repo, issues)
			if err != nil {
				return "", err
			}
			allowed := make(map[int]GitHubIssue, len(issues))
			for _, issue := range issues {
				allowed[issue.Number] = issue
			}
			filtered := make([]GitHubIssueWithPullRequest, 0, len(items))
			for _, item := range items {
				issue, ok := allowed[item.Issue.Number]
				if !ok {
					continue
				}
				item.Issue = issue
				filtered = append(filtered, item)
			}
			page, nextOffset := pageAssignedGitHubIssuesWithPRs(filtered, limit, offset)
			return githubIssueJSON(map[string]any{
				"ok": true, "items": page, "returned": len(page), "total": len(filtered), "offset": offset,
				"next_offset": nextOffset, "truncated": nextOffset > 0,
				"skipped_without_pr": "Assigned issues without an associated pull request are skipped.",
			})
		},
		"github_comment_on_issue": core.ExecuteCommentOnIssue,
		"github_add_issue_labels": core.ExecuteAddIssueLabels,
		"github_close_issue":      core.ExecuteCloseIssue,
		"github_open_pull_request": func(ctx context.Context, input json.RawMessage) (string, error) {
			if opts.TaskPullRequestRepo == nil {
				return "", fmt.Errorf("task pull request repository unavailable")
			}
			if opts.TaskRepo == nil {
				return "", fmt.Errorf("task repository unavailable")
			}
			var req GitHubIssueActionRequest
			if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
				return "", err
			}
			project, err := resolveGitHubRuntimeProject(ctx, opts)
			if err != nil {
				return "", err
			}
			task, err := resolveGitHubRuntimeTask(ctx, opts.TaskRepo, opts.ProjectID, req.TaskID, req.Title)
			if err != nil {
				return "", err
			}
			automationBound, err := applyAutomationPullRequestConfiguration(ctx, opts, task, &req, true)
			if err != nil {
				return "", err
			}
			if automationBound {
				requiresStructuredBody, err := automationPullRequestRequiresStructuredBody(ctx, opts)
				if err != nil {
					return "", err
				}
				if requiresStructuredBody {
					trustedIssue, err := automationGitHubSDLCSourceIssue(ctx, opts, project, task)
					if err != nil {
						return "", err
					}
					if req.IssueNumber != trustedIssue.Number {
						return "", fmt.Errorf("GitHub SDLC pull request issue_number must match the task's source issue #%d", trustedIssue.Number)
					}
					if suppliedIssueURL := strings.TrimSpace(req.IssueURL); suppliedIssueURL != "" && suppliedIssueURL != trustedIssue.URL {
						return "", fmt.Errorf("GitHub SDLC pull request issue_url must match the task's source issue %s", trustedIssue.URL)
					}
					req.IssueURL = trustedIssue.URL
					if err := validateGitHubSDLCReviewPRBody(req.PRBody, trustedIssue.Number); err != nil {
						return "", err
					}
				}
			}
			var issueNumber *int
			if req.IssueNumber > 0 {
				issueNumber = &req.IssueNumber
			}
			pullRequestService := NewTaskPullRequestService(opts.GitHub, opts.TaskPullRequestRepo).SetTaskRepo(opts.TaskRepo).SetTaskCommitStatRepo(opts.TaskCommitStatRepo)
			var result *OpenTaskPullRequestResult
			if automationBound {
				result, err = pullRequestService.OpenForAutomationTask(ctx, project, task, OpenTaskPullRequestOptions{
					Title: req.PRTitle, Body: req.PRBody, Base: req.Base, Draft: req.Draft, IssueNumber: issueNumber, IssueURL: req.IssueURL,
				})
			} else {
				result, err = pullRequestService.OpenForTask(ctx, project, task, OpenTaskPullRequestOptions{
					Title: req.PRTitle, Body: req.PRBody, Base: req.Base, Draft: req.Draft, IssueNumber: issueNumber, IssueURL: req.IssueURL,
				})
			}
			if err != nil {
				return "", err
			}
			var repoRef *GitHubRepoRef
			if automationBound {
				repoRef, err = resolveAutomationProjectGitHubRepository(ctx, opts.GitHub, project)
			} else {
				repoRef, err = opts.GitHub.ResolveRepo(ctx, project.RepoURL, project.RepoPath)
			}
			if err != nil {
				return "", err
			}
			repoRef.ProjectID = project.ID
			if err := ConfigureProjectGitHub(ctx, opts.GitHub, repoRef); err != nil {
				return "", err
			}
			if err := recordGitHubPullRequestOpened(ctx, opts, repoRef, task, req, result); err != nil {
				return "", err
			}
			if opts.AfterPullRequestOpened != nil {
				opts.AfterPullRequestOpened(task.ID, result)
			}
			return githubIssueJSON(map[string]any{"ok": true, "task_id": task.ID, "pull_request": result.PullRequest, "reused_existing_record": result.ReusedExistingRecord, "reused_remote": result.ReusedRemote, "created": result.Created})
		},
		"github_replace_pull_request_branch": func(ctx context.Context, input json.RawMessage) (string, error) {
			if opts.TaskPullRequestRepo == nil {
				return "", fmt.Errorf("task pull request repository unavailable")
			}
			if opts.TaskRepo == nil {
				return "", fmt.Errorf("task repository unavailable")
			}
			var req GitHubIssueActionRequest
			if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
				return "", err
			}
			if !req.ConfirmHistoryRewrite {
				return "", fmt.Errorf("confirm_history_rewrite must be true to replace pull request branch history")
			}
			project, err := resolveGitHubRuntimeProject(ctx, opts)
			if err != nil {
				return "", err
			}
			task, err := resolveGitHubRuntimeTask(ctx, opts.TaskRepo, opts.ProjectID, req.TaskID, req.Title)
			if err != nil {
				return "", err
			}
			automationBound, err := applyAutomationPullRequestConfiguration(ctx, opts, task, &req, false)
			if err != nil {
				return "", err
			}
			pullRequestService := NewTaskPullRequestService(opts.GitHub, opts.TaskPullRequestRepo).SetTaskCommitStatRepo(opts.TaskCommitStatRepo)
			var record *models.TaskPullRequest
			if automationBound {
				record, err = pullRequestService.ReplaceBranchHeadForAutomationTask(ctx, project, task, req.ExpectedHeadSHA)
			} else {
				record, err = pullRequestService.ReplaceBranchHeadForTask(ctx, project, task, req.ExpectedHeadSHA)
			}
			if err != nil {
				return "", err
			}
			return githubIssueJSON(map[string]any{
				"ok":                true,
				"task_id":           task.ID,
				"pull_request":      record,
				"replaced_branch":   task.WorktreeBranch,
				"expected_head_sha": strings.ToLower(strings.TrimSpace(req.ExpectedHeadSHA)),
			})
		},
		"github_forward_pr_feedback_to_tasks": func(ctx context.Context, input json.RawMessage) (string, error) {
			if opts.TaskPullRequestRepo == nil || opts.GitHubPRFeedbackRepo == nil || opts.GitHubAuthRepo == nil {
				return "", fmt.Errorf("github pr feedback forwarding dependencies unavailable")
			}
			var req GitHubIssueActionRequest
			if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
				return "", err
			}
			repo, err := resolveGitHubRepoForRuntimeToolURL(ctx, opts, req.RepoURL)
			if err != nil {
				return "", err
			}
			forwarder := NewGitHubPRFeedbackForwarder(opts.GitHub, opts.TaskPullRequestRepo, opts.GitHubPRFeedbackRepo, opts.GitHubAuthRepo)
			forwarder.authorize = func(ctx context.Context) error {
				_, err := authorizeGitHubRuntime(ctx, opts, authz.Manage)
				return err
			}
			feedbackTask, feedbackExecution := opts.TaskID, opts.ExecutionID
			if feedbackTask == "" && feedbackExecution == "" {
				feedbackTask, feedbackExecution, _ = AutomationExecutionFromContext(ctx)
			}
			if feedbackTask != "" || feedbackExecution != "" {
				ctx = models.WithGitHubFeedbackExecution(ctx, models.GitHubFeedbackExecution{
					TaskID: feedbackTask, ExecutionID: feedbackExecution,
					RequireIdentity: opts.WorkerSvc != nil && opts.WorkerSvc.runOrganizations != nil && !opts.WorkerSvc.runAuthOff,
				})
			}
			result, err := forwarder.ForwardAuthorizedFeedback(ctx, opts.ProjectID, repo)
			if err != nil {
				return "", err
			}
			if opts.AfterPRFeedbackForwarded != nil {
				seen := map[string]bool{}
				for _, forwarded := range result.Forwarded {
					if strings.TrimSpace(forwarded.TaskID) == "" || seen[forwarded.TaskID] {
						continue
					}
					seen[forwarded.TaskID] = true
					opts.AfterPRFeedbackForwarded(forwarded.TaskID)
				}
			}
			return githubIssueJSON(map[string]any{"ok": true, "result": result})
		},
	}
	guardGitHubRuntimeActions(handlers, opts)
	return handlers
}

func missingGitHubIssueLabels(required, actual []string) []string {
	present := make(map[string]bool, len(actual))
	for _, label := range actual {
		label = strings.ToLower(strings.TrimSpace(label))
		if label != "" {
			present[label] = true
		}
	}
	missing := make([]string, 0)
	for _, label := range required {
		label = strings.TrimSpace(label)
		if label != "" && !present[strings.ToLower(label)] {
			missing = append(missing, label)
		}
	}
	return missing
}

func ensureReusedGitHubIssueLabels(ctx context.Context, provider GitHubIssueRuntimeProvider, repo *GitHubRepoRef, issueNumber int, requiredLabels []string, authorize func(context.Context) error) (*GitHubIssue, error) {
	issue, err := provider.GetIssue(ctx, repo, issueNumber)
	if err != nil {
		return nil, fmt.Errorf("reading reused GitHub issue: %w", err)
	}
	if issue == nil || issue.Number != issueNumber {
		return nil, errors.New("reused GitHub issue could not be confirmed")
	}
	missing := missingGitHubIssueLabels(requiredLabels, issue.Labels)
	if len(missing) == 0 {
		return issue, nil
	}
	if err := authorize(ctx); err != nil {
		return nil, err
	}
	if err := provider.AddLabelsToIssue(ctx, repo, issueNumber, missing); err != nil {
		return nil, fmt.Errorf("restoring required category labels: %w", err)
	}
	issue, err = provider.GetIssue(ctx, repo, issueNumber)
	if err != nil {
		return nil, fmt.Errorf("confirming reused GitHub issue labels: %w", err)
	}
	if issue == nil || issue.Number != issueNumber {
		return nil, errors.New("reused GitHub issue could not be confirmed after label repair")
	}
	if missing = missingGitHubIssueLabels(requiredLabels, issue.Labels); len(missing) > 0 {
		return nil, fmt.Errorf("reused GitHub issue is missing required category labels after repair: %s", strings.Join(missing, ", "))
	}
	return issue, nil
}

func effectiveAutomationGitHubIssueBinding(ctx context.Context, opts githubIssueRuntimeOptions, binding models.AutomationBinding) (models.AutomationBinding, error) {
	current, err := opts.AutomationRepo.IsCurrentActiveBinding(ctx, opts.ProjectID, binding)
	if err != nil {
		return models.AutomationBinding{}, err
	}
	if current {
		return binding, nil
	}
	if strings.TrimSpace(binding.InvocationID) != "" {
		launchedBinding, ok, err := opts.AutomationRepo.CurrentActiveBindingForLaunchNode(ctx, opts.ProjectID, binding, "create_github_issue")
		if err != nil {
			return models.AutomationBinding{}, err
		}
		if ok {
			return launchedBinding, nil
		}
	}
	if automationID, nodeKey, createdViaOK := automationCreatedViaNode(opts.TaskCreatedVia); createdViaOK && automationID == binding.AutomationID {
		createdViaBinding, createdViaOK, createdViaErr := opts.AutomationRepo.CurrentActiveBindingForNodeKey(ctx, opts.ProjectID, automationID, nodeKey, "create_github_issue")
		if createdViaErr != nil {
			return models.AutomationBinding{}, createdViaErr
		}
		if createdViaOK {
			return createdViaBinding, nil
		}
	}
	return models.AutomationBinding{}, errors.New("github_create_issue is not authorized by the caller's current active Automation graph")
}

func automationCreatedViaNode(createdVia string) (string, string, bool) {
	parts := strings.Split(strings.TrimSpace(createdVia), ":")
	if len(parts) < 3 || parts[0] != "automation" || strings.TrimSpace(parts[1]) == "" || strings.TrimSpace(parts[2]) == "" {
		return "", "", false
	}
	return strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2]), true
}

func applyAutomationGitHubIssueConfiguration(ctx context.Context, opts githubIssueRuntimeOptions, req *githubCreateIssueRuntimeInput) (bool, error) {
	automationContext, automationBound := AutomationContextFromContext(ctx)
	if !automationBound || automationContext.ProjectID != opts.ProjectID {
		return false, nil
	}
	if opts.AutomationRepo == nil || req == nil {
		return false, errors.New("Automation GitHub issue authorization is unavailable")
	}
	var configuredLabels []string
	configured := false
	var maintainedLabels []string
	maintainedConfigured := false
	actionAuthorized := false
	for _, binding := range automationContext.Bindings {
		effectiveBinding, err := effectiveAutomationGitHubIssueBinding(ctx, opts, binding)
		if err != nil {
			return false, err
		}
		issueNode, err := opts.AutomationRepo.GetConnectedNodeByRole(ctx, opts.ProjectID, effectiveBinding.AutomationID, effectiveBinding.VersionID, effectiveBinding.NodeID, "create_github_issue", true)
		if err != nil {
			return false, err
		}
		if issueNode == nil {
			return false, errors.New("github_create_issue is not authorized by the caller's Automation graph: every causal binding must authorize the action")
		}
		actionAuthorized = true
		finderLabels, err := maintainedGitHubSDLCFinderLabels(ctx, opts, effectiveBinding)
		if err != nil {
			return false, err
		}
		if len(finderLabels) > 0 {
			if maintainedConfigured && strings.Join(maintainedLabels, "\x00") != strings.Join(finderLabels, "\x00") {
				return false, errors.New("Automation bindings have conflicting GitHub finder categories")
			}
			maintainedLabels = finderLabels
			maintainedConfigured = true
		}
		assignmentNode, err := opts.AutomationRepo.GetConnectedNodeByRole(ctx, opts.ProjectID, effectiveBinding.AutomationID, effectiveBinding.VersionID, issueNode.ID, "github_assignment", true)
		if err != nil {
			return false, err
		}
		if assignmentNode != nil && len(req.Assignees) > 0 {
			return false, errors.New("this Automation requires human GitHub assignment; github_create_issue cannot assign the issue")
		}
		var config map[string]any
		if err := json.Unmarshal([]byte(issueNode.ConfigJSON), &config); err != nil {
			return false, fmt.Errorf("decoding GitHub issue node configuration: %w", err)
		}
		labels, exists := config["labels"]
		if !exists {
			continue
		}
		parsed, valid := draftStringSlice(labels)
		if !valid {
			return false, errors.New("published GitHub issue labels are invalid")
		}
		parsed = normalizeDraftReferences(parsed)
		if configured && strings.Join(configuredLabels, "\x00") != strings.Join(parsed, "\x00") {
			return false, errors.New("Automation bindings have conflicting GitHub issue label configuration")
		}
		configuredLabels = parsed
		configured = true
	}
	if !actionAuthorized {
		return false, errors.New("github_create_issue is not authorized by the caller's Automation graph")
	}
	req.RepoURL = ""
	if configured {
		req.Labels = configuredLabels
		req.Assignees = nil
	}
	if maintainedConfigured {
		req.Labels = normalizeDraftReferences(append(append([]string{}, maintainedLabels...), req.Labels...))
	}
	return true, nil
}

func maintainedGitHubSDLCFinderLabels(ctx context.Context, opts githubIssueRuntimeOptions, binding models.AutomationBinding) ([]string, error) {
	definition, err := opts.AutomationRepo.GetDefinition(ctx, opts.ProjectID, binding.AutomationID)
	if err != nil {
		return nil, err
	}
	if definition == nil || definition.Version.ID != binding.VersionID || definition.Version.AdapterKey != AutomationAdapterGitHubSDLC {
		return nil, nil
	}
	for _, node := range definition.Nodes {
		if node.ID != binding.NodeID {
			continue
		}
		switch node.Role {
		case "offering_manager":
			return []string{"suggestion", "feature"}, nil
		case "bug_finder":
			return []string{"bug"}, nil
		case "optimization_finder":
			return []string{"performance"}, nil
		case "redundancy_finder":
			return []string{"duplication"}, nil
		default:
			return nil, nil
		}
	}
	return nil, errors.New("Automation GitHub finder binding node was not found")
}

func automationPullRequestRequiresStructuredBody(ctx context.Context, opts githubIssueRuntimeOptions) (bool, error) {
	automationContext, automationBound := AutomationContextFromContext(ctx)
	if !automationBound || automationContext.ProjectID != opts.ProjectID {
		return false, nil
	}
	if opts.AutomationRepo == nil {
		return false, errors.New("Automation repository unavailable for pull request body validation")
	}
	if automationContext.OriginTask {
		taskID, _, hasExecution := AutomationExecutionFromContext(ctx)
		if !hasExecution {
			return false, errors.New("Automation pull request action requires exact causal task provenance")
		}
		provenance, err := opts.AutomationRepo.GitHubIssueTaskProvenance(ctx, opts.ProjectID, taskID)
		if err != nil {
			return false, err
		}
		if provenance == nil {
			return false, errors.New("Automation GitHub implementation task has no trusted source issue")
		}
		definition, err := opts.AutomationRepo.GetDefinition(ctx, opts.ProjectID, provenance.AutomationID)
		if err != nil {
			return false, err
		}
		if definition == nil || definition.Automation.LifecycleState != models.AutomationActive || definition.Automation.PublishedVersionID == nil {
			return false, errors.New("current Automation definition is unavailable for pull request body validation")
		}
		return definition.Version.AdapterKey == AutomationAdapterGitHubSDLC, nil
	}
	for _, binding := range automationContext.Bindings {
		definition, err := opts.AutomationRepo.GetDefinition(ctx, opts.ProjectID, binding.AutomationID)
		if err != nil {
			return false, err
		}
		if definition == nil || definition.Version.ID != binding.VersionID {
			return false, errors.New("current Automation definition is unavailable for pull request body validation")
		}
		if definition.Version.AdapterKey == AutomationAdapterGitHubSDLC {
			return true, nil
		}
	}
	return false, nil
}

func automationGitHubSDLCSourceIssue(ctx context.Context, opts githubIssueRuntimeOptions, project *models.Project, task *models.Task) (*GitHubIssue, error) {
	if opts.AutomationRepo == nil || task == nil {
		return nil, errors.New("Automation GitHub source issue provenance is unavailable")
	}
	resourceID, err := opts.AutomationRepo.GitHubIssueResourceForTask(ctx, opts.ProjectID, task.ID)
	if err != nil {
		return nil, fmt.Errorf("loading Automation GitHub source issue provenance: %w", err)
	}
	parts := strings.Split(resourceID, ":")
	issue := githubIssueFromCanonicalResource(resourceID)
	if len(parts) != 4 || strings.TrimSpace(parts[1]) == "" || issue.Number <= 0 {
		return nil, errors.New("Automation GitHub implementation task has no trusted source issue")
	}
	repo, err := resolveAutomationProjectGitHubRepository(ctx, opts.GitHub, project)
	if err != nil {
		return nil, fmt.Errorf("resolving Automation GitHub source issue repository: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(parts[1]), strings.TrimSpace(repo.FullName)) {
		return nil, errors.New("Automation GitHub source issue repository does not match the selected project repository")
	}
	repoURL, err := url.Parse(repo.HTMLURL)
	if err != nil || repoURL.Scheme != "https" || repoURL.Host == "" {
		return nil, errors.New("Automation GitHub source issue repository has no valid web URL")
	}
	issue.URL = fmt.Sprintf("https://%s/%s/issues/%d", repoURL.Host, parts[1], issue.Number)
	return issue, nil
}

func validateGitHubSDLCReviewPRBody(body string, issueNumber int) error {
	body = strings.TrimSpace(body)
	if body == "" {
		return errors.New("GitHub SDLC pull requests require pr_body with a factual summary and validation")
	}
	lowerBody := strings.ToLower(body)
	if !strings.Contains(lowerBody, "## summary") || !strings.Contains(lowerBody, "## validation") {
		return errors.New("GitHub SDLC pr_body must include ## Summary and ## Validation sections")
	}
	if issueNumber <= 0 {
		return errors.New("GitHub SDLC pull requests require the source issue number")
	}
	if !strings.Contains(lowerBody, fmt.Sprintf("closes #%d", issueNumber)) {
		return fmt.Errorf("GitHub SDLC pr_body must include Closes #%d", issueNumber)
	}
	return nil
}

type automationPullRequestConfig struct {
	base  string
	draft bool
}

func applyAutomationPullRequestConfiguration(ctx context.Context, opts githubIssueRuntimeOptions, task *models.Task, req *GitHubIssueActionRequest, allowDurableProvenance bool) (bool, error) {
	automationContext, automationBound := AutomationContextFromContext(ctx)
	if !automationBound || automationContext.ProjectID != opts.ProjectID {
		return false, nil
	}
	if opts.AutomationRepo == nil || task == nil || req == nil {
		return false, errors.New("Automation pull request authorization is unavailable")
	}
	callerTaskID, _, hasExecution := AutomationExecutionFromContext(ctx)
	if !hasExecution || strings.TrimSpace(callerTaskID) == "" {
		return false, errors.New("Automation pull request action requires exact causal task provenance")
	}
	if callerTaskID != task.ID {
		return false, errors.New("Automation pull request action cannot mutate a different task")
	}
	if automationContext.OriginTask && allowDurableProvenance {
		provenance, err := opts.AutomationRepo.GitHubIssueTaskProvenance(ctx, opts.ProjectID, task.ID)
		if err != nil {
			return false, err
		}
		if provenance == nil {
			return false, errors.New("github pull request action is not authorized by trusted Automation task provenance")
		}
		configured, err := currentPullRequestConfigForProvenance(ctx, opts, provenance, req)
		if err != nil {
			return false, err
		}
		req.Base = configured.base
		req.Draft = configured.draft
		return true, nil
	}
	var configured *automationPullRequestConfig
	for _, binding := range automationContext.Bindings {
		currentBinding, currentErr := opts.AutomationRepo.IsCurrentActiveBinding(ctx, opts.ProjectID, binding)
		if currentErr != nil {
			return false, currentErr
		}
		if !currentBinding {
			return false, errors.New("github pull request action is not authorized by the caller's current active Automation graph")
		}
		node, nodeErr := opts.AutomationRepo.GetConnectedNodeByRole(ctx, opts.ProjectID, binding.AutomationID, binding.VersionID, binding.NodeID, "open_pull_request", true)
		if nodeErr != nil {
			return false, nodeErr
		}
		if node == nil {
			return false, errors.New("github pull request action is not authorized by the caller's Automation graph: every causal binding must authorize the action")
		}
		current, err := pullRequestConfigFromNode(node, req)
		if err != nil {
			return false, err
		}
		if configured != nil && *configured != current {
			return false, errors.New("Automation bindings have conflicting pull request configuration")
		}
		configured = &current
	}
	if configured == nil {
		return false, errors.New("github pull request action is not authorized by the caller's Automation graph")
	}
	req.Base = configured.base
	req.Draft = configured.draft
	return true, nil
}

func currentPullRequestConfigForProvenance(ctx context.Context, opts githubIssueRuntimeOptions, provenance *persistence.AutomationGitHubIssueTaskProvenance, req *GitHubIssueActionRequest) (automationPullRequestConfig, error) {
	if provenance == nil || strings.TrimSpace(provenance.AutomationID) == "" || strings.TrimSpace(provenance.ImplementationNodeKey) == "" {
		return automationPullRequestConfig{}, errors.New("complete Automation GitHub issue task provenance is required")
	}
	definition, err := opts.AutomationRepo.GetDefinition(ctx, opts.ProjectID, provenance.AutomationID)
	if err != nil {
		return automationPullRequestConfig{}, err
	}
	if definition == nil || definition.Automation.LifecycleState != models.AutomationActive || definition.Automation.PublishedVersionID == nil {
		return automationPullRequestConfig{}, errors.New("github pull request action is not authorized by the current active Automation graph")
	}
	var implementationNode *models.AutomationNode
	for i := range definition.Nodes {
		node := &definition.Nodes[i]
		if node.NodeKey == provenance.ImplementationNodeKey && node.NodeType == models.AutomationNodeAgentTask && (node.Role == "task" || node.Role == "implementation") {
			implementationNode = node
			break
		}
	}
	if implementationNode == nil {
		return automationPullRequestConfig{}, errors.New("github pull request action is not authorized by the current Automation implementation node")
	}
	var prNode *models.AutomationNode
	for _, edge := range definition.Edges {
		if edge.SourceNodeID != implementationNode.ID {
			continue
		}
		for i := range definition.Nodes {
			node := &definition.Nodes[i]
			if node.ID == edge.TargetNodeID && node.Role == "open_pull_request" {
				if prNode != nil {
					return automationPullRequestConfig{}, errors.New("Automation implementation has ambiguous pull request targets")
				}
				prNode = node
			}
		}
	}
	if prNode == nil {
		return automationPullRequestConfig{}, errors.New("github pull request action is not authorized by the current Automation graph")
	}
	return pullRequestConfigFromNode(prNode, req)
}

func pullRequestConfigFromNode(node *models.AutomationNode, req *GitHubIssueActionRequest) (automationPullRequestConfig, error) {
	if node == nil || req == nil {
		return automationPullRequestConfig{}, errors.New("pull request node configuration is unavailable")
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(node.ConfigJSON), &config); err != nil {
		return automationPullRequestConfig{}, fmt.Errorf("decoding pull request node configuration: %w", err)
	}
	base := strings.TrimSpace(req.Base)
	if rawBase, exists := config["base"]; exists {
		parsedBase, valid := rawBase.(string)
		if !valid {
			return automationPullRequestConfig{}, errors.New("published pull request base configuration is invalid")
		}
		base = strings.TrimSpace(parsedBase)
	}
	draft := req.Draft
	if rawDraft, exists := config["draft"]; exists {
		parsedDraft, valid := rawDraft.(bool)
		if !valid {
			return automationPullRequestConfig{}, errors.New("published pull request draft configuration is invalid")
		}
		draft = parsedDraft
	}
	return automationPullRequestConfig{base: base, draft: draft}, nil
}

func resolveGitHubRuntimeProject(ctx context.Context, opts githubIssueRuntimeOptions) (*models.Project, error) {
	project, err := opts.ProjectRepo.GetByID(ctx, opts.ProjectID)
	if err != nil {
		return nil, err
	}
	if project == nil {
		return nil, persistence.ErrProjectDenied
	}
	return project, nil
}

func resolveGitHubRepoForRuntimeToolURL(ctx context.Context, opts githubIssueRuntimeOptions, repoURL string) (*GitHubRepoRef, error) {
	project, err := resolveGitHubRuntimeProject(ctx, opts)
	if err != nil {
		return nil, err
	}
	return ResolveGitHubToolRepository(ctx, opts.GitHub, opts.ProjectID, repoURL, project)
}

func resolveGitHubRuntimeTask(ctx context.Context, taskRepo persistence.TaskStore, projectID, taskID, title string) (*models.Task, error) {
	if taskRepo == nil {
		return nil, fmt.Errorf("task repository unavailable")
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "current" {
		callerTaskID, _, hasExecution := AutomationExecutionFromContext(ctx)
		if !hasExecution || strings.TrimSpace(callerTaskID) == "" {
			return nil, fmt.Errorf("task_id current requires Automation task execution context")
		}
		taskID = callerTaskID
	}
	if taskID != "" {
		task, err := taskRepo.GetByID(ctx, taskID)
		if err != nil {
			return nil, err
		}
		if task == nil || task.ProjectID != projectID {
			return nil, fmt.Errorf("task not found in current project")
		}
		return task, nil
	}
	if strings.TrimSpace(title) != "" {
		task, err := taskRepo.GetByProjectAndTitle(ctx, projectID, strings.TrimSpace(title))
		if err != nil {
			return nil, err
		}
		if task == nil {
			return nil, fmt.Errorf("task not found in current project")
		}
		return task, nil
	}
	return nil, fmt.Errorf("task_id or title is required")
}

func releaseGitHubIssueActivityReservations(ctx context.Context, opts githubIssueRuntimeOptions, bindings []models.AutomationBinding, activityKey string) error {
	if opts.AutomationRepo == nil {
		return nil
	}
	for _, binding := range bindings {
		if err := opts.AutomationRepo.ReleaseExternalActivityReservation(ctx, opts.ProjectID, binding, activityKey); err != nil {
			return err
		}
	}
	return nil
}

func releaseGitHubIssueActivityReservationsDetached(parent context.Context, opts githubIssueRuntimeOptions, bindings []models.AutomationBinding, activityKey string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), automationGitHubIssueDedupPersistenceTimeout)
	defer cancel()
	return releaseGitHubIssueActivityReservations(ctx, opts, bindings, activityKey)
}

func currentGitHubIssueProjectionSource(ctx context.Context, opts githubIssueRuntimeOptions, source persistence.AutomationGitHubIssueDedupSource) (persistence.AutomationGitHubIssueDedupSource, error) {
	current := source
	current.Context.Bindings = nil
	seen := map[string]bool{}
	for _, stable := range source.StableBindings {
		automationID := strings.TrimSpace(stable.AutomationID)
		nodeKey := strings.TrimSpace(stable.NodeKey)
		if automationID == "" || nodeKey == "" {
			continue
		}
		binding, ok, err := opts.AutomationRepo.CurrentActiveBindingForNodeKey(ctx, opts.ProjectID, automationID, nodeKey, "create_github_issue")
		if err != nil {
			return current, err
		}
		if !ok {
			continue
		}
		key := binding.AutomationID + "\x00" + binding.VersionID + "\x00" + binding.NodeID
		if seen[key] {
			continue
		}
		seen[key] = true
		current.Context.Bindings = append(current.Context.Bindings, binding)
	}
	if len(current.Context.Bindings) > 0 {
		return current, nil
	}
	for _, binding := range source.Context.Bindings {
		effective, err := effectiveAutomationGitHubIssueBinding(ctx, opts, binding)
		if err != nil {
			return current, err
		}
		key := effective.AutomationID + "\x00" + effective.VersionID + "\x00" + effective.NodeID
		if seen[key] {
			continue
		}
		seen[key] = true
		current.Context.Bindings = append(current.Context.Bindings, effective)
	}
	if len(current.Context.Bindings) == 0 {
		return current, errors.New("trusted local GitHub issue projection source no longer maps to the current Automation graph")
	}
	return current, nil
}

func repairAutomationGitHubIssueProjection(opts githubIssueRuntimeOptions, repo *GitHubRepoRef, title string, claim persistence.AutomationGitHubIssueDedupClaim) (*GitHubIssue, error) {
	if claim.IssueNumber <= 0 || strings.TrimSpace(claim.OwnerToken) == "" || claim.Source.Context.ProjectID != opts.ProjectID ||
		len(claim.Source.Context.Bindings) == 0 || strings.TrimSpace(claim.Source.TaskID) == "" || strings.TrimSpace(claim.Source.ExecutionID) == "" {
		return nil, errors.New("trusted local GitHub issue projection source is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), automationGitHubIssueDedupPersistenceTimeout)
	defer cancel()
	projectionSource, err := currentGitHubIssueProjectionSource(ctx, opts, claim.Source)
	if err != nil {
		return nil, err
	}
	ctx = WithAutomationContext(ctx, projectionSource.Context)
	ctx = withAutomationExecution(ctx, projectionSource.TaskID, projectionSource.ExecutionID)
	projectionIssue := githubIssueFromCanonicalResource(githubIssueResourceID(repo, claim.IssueNumber))
	projectionIssue.Title = strings.TrimSpace(title)
	recordedBindings, err := recordGitHubIssueCreated(ctx, opts, repo, projectionIssue, claim.OwnerToken)
	if err != nil {
		return nil, err
	}
	if recordedBindings != len(projectionSource.Context.Bindings) {
		return nil, fmt.Errorf("expected GitHub issue projection for %d source binding(s), recorded %d", len(projectionSource.Context.Bindings), recordedBindings)
	}
	return githubIssueFromCanonicalResource(githubIssueResourceID(repo, claim.IssueNumber)), nil
}

func githubIssueDedupFingerprint(title string) string {
	return githubIssueTitleFingerprint(title)
}

func githubIssueTitleFingerprint(title string) string {
	normalized := strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(title))), " ")
	hash := sha256.Sum256([]byte(normalized))
	return fmt.Sprintf("%x", hash[:])
}

func githubIssueCreationActivityKey(ctx context.Context, repo *GitHubRepoRef, req githubCreateIssueRuntimeInput) string {
	_, executionID, _ := AutomationExecutionFromContext(ctx)
	payload, _ := json.Marshal(req)
	hash := sha256.Sum256(append([]byte(strings.ToLower(repo.FullName)+"\n"), payload...))
	return fmt.Sprintf("execution:%s:github-create-issue:%x", executionID, hash[:12])
}

func githubIssueResourceID(repo *GitHubRepoRef, number int) string {
	return fmt.Sprintf("github:%s:issue:%d", strings.ToLower(strings.TrimSpace(repo.FullName)), number)
}

func githubPullRequestResourceID(repo *GitHubRepoRef, number int) string {
	return fmt.Sprintf("github:%s:pull:%d", strings.ToLower(strings.TrimSpace(repo.FullName)), number)
}

func githubIssueFromCanonicalResource(resourceID string) *GitHubIssue {
	parts := strings.Split(resourceID, ":")
	if len(parts) != 4 || parts[0] != "github" || parts[2] != "issue" {
		return &GitHubIssue{}
	}
	var number int
	_, _ = fmt.Sscanf(parts[3], "%d", &number)
	return &GitHubIssue{Number: number, URL: fmt.Sprintf("https://github.com/%s/issues/%d", parts[1], number)}
}

func recordGitHubIssueCreated(ctx context.Context, opts githubIssueRuntimeOptions, repo *GitHubRepoRef, issue *GitHubIssue, activityKey string) (int, error) {
	if opts.AutomationRepo == nil || issue == nil {
		return 0, nil
	}
	automationContext, ok := AutomationContextFromContext(ctx)
	if !ok || automationContext.ProjectID != opts.ProjectID {
		return 0, nil
	}
	taskID, executionID, _ := AutomationExecutionFromContext(ctx)
	resourceID := githubIssueResourceID(repo, issue.Number)
	recordedBindings := 0
	for _, sourceBinding := range automationContext.Bindings {
		effectiveBinding, err := effectiveAutomationGitHubIssueBinding(ctx, opts, sourceBinding)
		if err != nil {
			return recordedBindings, err
		}
		sourceNodeID := effectiveBinding.NodeID
		issueNode, err := opts.AutomationRepo.GetConnectedNodeByRole(ctx, opts.ProjectID, effectiveBinding.AutomationID, effectiveBinding.VersionID, effectiveBinding.NodeID, "create_github_issue", true)
		if err != nil {
			return recordedBindings, err
		}
		if issueNode == nil {
			continue
		}
		assignmentNode, err := opts.AutomationRepo.GetConnectedNodeByRole(ctx, opts.ProjectID, effectiveBinding.AutomationID, effectiveBinding.VersionID, issueNode.ID, "github_assignment", true)
		if err != nil {
			return recordedBindings, err
		}
		if assignmentNode == nil {
			return recordedBindings, errors.New("expected GitHub issue assignment projection node is unavailable")
		}
		binding := effectiveBinding
		if binding.VersionID != sourceBinding.VersionID {
			binding.InvocationID = ""
		}
		binding.NodeID = issueNode.ID
		resources := []models.AutomationActivityResource{{ResourceType: "github_issue", ResourceID: resourceID}}
		if taskID != "" {
			resources = append(resources, models.AutomationActivityResource{ResourceType: "task", ResourceID: taskID})
		}
		if executionID != "" {
			resources = append(resources, models.AutomationActivityResource{ResourceType: "execution", ResourceID: executionID})
		}
		item, _, err := opts.AutomationRepo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
			Context: automationContext, Binding: binding, WorkItemKey: resourceID, WorkItemKind: "github_issue",
			WorkItemTitle: issue.Title, WorkItemStatus: models.AutomationWorkItemWaiting,
			ActivityKey: activityKey, ActivityType: "create_github_issue", ActivityStatus: models.AutomationActivityCompleted,
			Resources: resources, EventKey: resourceID + ":created:issue", FromNodeID: sourceNodeID,
			ToNodeID: issueNode.ID, Transition: models.AutomationTransitionEntered,
		})
		if err != nil {
			return recordedBindings, err
		}
		binding.WorkItemID = item.ID
		if _, _, err := opts.AutomationRepo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
			Context: automationContext, Binding: binding,
			ActivityKey: activityKey, ActivityType: "create_github_issue", ActivityStatus: models.AutomationActivityCompleted,
			Resources: resources, EventKey: resourceID + ":created:assignment", FromNodeID: issueNode.ID,
			ToNodeID: assignmentNode.ID, Transition: models.AutomationTransitionWaiting,
		}); err != nil {
			return recordedBindings, err
		}
		recordedBindings++
	}
	return recordedBindings, nil
}

func filterGitHubAssignedIssuesForAutomationInbox(_ context.Context, _ githubIssueRuntimeOptions, _ *GitHubRepoRef, issues []GitHubIssue) ([]GitHubIssue, error) {
	return issues, nil
}

func recordGitHubAssignedIssues(ctx context.Context, opts githubIssueRuntimeOptions, repo *GitHubRepoRef, issues []GitHubIssue) error {
	var err error
	ctx, err = authorizeGitHubRuntime(ctx, opts, authz.Manage)
	if err != nil {
		return err
	}
	if opts.AutomationRepo == nil || len(issues) == 0 {
		return nil
	}
	automationContext, ok := AutomationContextFromContext(ctx)
	if !ok || automationContext.ProjectID != opts.ProjectID {
		return nil
	}
	taskID, executionID, _ := AutomationExecutionFromContext(ctx)
	for _, sourceBinding := range automationContext.Bindings {
		assignmentNode, err := opts.AutomationRepo.GetConnectedNodeByRole(ctx, opts.ProjectID, sourceBinding.AutomationID, sourceBinding.VersionID, sourceBinding.NodeID, "github_assignment", false)
		if err != nil {
			return err
		}
		if assignmentNode == nil {
			continue
		}
		devInboxNode, err := opts.AutomationRepo.GetConnectedNodeByRole(ctx, opts.ProjectID, sourceBinding.AutomationID, sourceBinding.VersionID, assignmentNode.ID, "github_inbox", true)
		if err != nil {
			return err
		}
		if devInboxNode == nil || devInboxNode.ID != sourceBinding.NodeID {
			continue
		}
		for _, issue := range issues {
			resourceID := githubIssueResourceID(repo, issue.Number)
			binding := sourceBinding
			binding.NodeID = devInboxNode.ID
			resources := []models.AutomationActivityResource{{ResourceType: "github_issue", ResourceID: resourceID}}
			if taskID != "" {
				resources = append(resources, models.AutomationActivityResource{ResourceType: "task", ResourceID: taskID})
			}
			if executionID != "" {
				resources = append(resources, models.AutomationActivityResource{ResourceType: "execution", ResourceID: executionID})
			}
			if _, _, err := opts.AutomationRepo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
				Context: automationContext, Binding: binding, WorkItemKey: resourceID, WorkItemKind: "github_issue",
				WorkItemTitle: issue.Title, WorkItemStatus: models.AutomationWorkItemWaiting,
				ActivityKey:  "invocation:" + sourceBinding.InvocationID + ":discover:" + resourceID,
				ActivityType: "discover_assigned_issue", ActivityStatus: models.AutomationActivityCompleted,
				Resources: resources, EventKey: resourceID + ":assigned", FromNodeID: assignmentNode.ID,
				ToNodeID: devInboxNode.ID, Transition: models.AutomationTransitionWaiting,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func recordGitHubPullRequestOpened(ctx context.Context, opts githubIssueRuntimeOptions, repo *GitHubRepoRef, task *models.Task, req GitHubIssueActionRequest, result *OpenTaskPullRequestResult) error {
	if opts.AutomationRepo == nil || task == nil || result == nil || result.PullRequest == nil {
		return nil
	}
	// A reused PR can belong to upstream even though the project and source
	// issue belong to the fork. Match status reconciliation's repository identity
	// without changing the source issue's repository below.
	prURL := result.PullRequest.URL
	if strings.TrimSpace(prURL) == "" && result.Record != nil {
		prURL = result.Record.PRURL
	}
	prRepo, err := TaskPullRequestTarget(prURL, result.PullRequest.Number, repo)
	if err != nil {
		return fmt.Errorf("resolving automation pull request repository: %w", err)
	}
	return recordGitHubPullRequestReview(ctx, opts, repo, task, req, githubPullRequestResourceID(prRepo, result.PullRequest.Number), result.PullRequest.HeadSHA, "")
}

func resumeGitHubPullRequestReview(ctx context.Context, opts githubIssueRuntimeOptions, project *models.Project, task *models.Task, automationID string, req GitHubIssueActionRequest, targetURL string, record *models.TaskPullRequest) error {
	resourceID := record.ReusedReviewID
	if resourceID == "" && !IsOpenPullRequestState(record.PRState) {
		return nil
	}
	repo, err := resolveAutomationProjectGitHubRepository(ctx, opts.GitHub, project)
	if err != nil {
		return errors.New("Could not verify the workflow repository.")
	}
	if resourceID == "" {
		target, err := TaskPullRequestTarget(record.PRURL, record.PRNumber, repo)
		if err != nil {
			return errors.New("Could not verify the linked PR repository.")
		}
		expected := repo
		if targetURL != "" {
			expected, err = SameHostGitHubRepo(targetURL, repo)
			if err != nil {
				return errors.New("Could not verify the Auto-PR repository.")
			}
		}
		if !strings.EqualFold(target.FullName, expected.FullName) {
			return nil
		}
		resourceID = githubPullRequestResourceID(target, record.PRNumber)
	}
	tracked, err := opts.AutomationRepo.HasPullRequestReview(ctx, project.ID, automationID, task.ID, resourceID)
	if err != nil {
		return errors.New("Could not check workflow PR tracking.")
	}
	if tracked {
		return nil
	}
	if err := recordGitHubPullRequestReview(ctx, opts, repo, task, req, resourceID, record.PublishedHeadSHA, ""); err != nil {
		return errors.New("Could not record the PR for human review.")
	}
	// A graph edit can remove the binding before the review is recorded.
	tracked, err = opts.AutomationRepo.HasPullRequestReview(ctx, project.ID, automationID, task.ID, resourceID)
	if err != nil || !tracked {
		return errors.New("Could not verify workflow PR tracking.")
	}
	return nil
}

// Manual publication moves the current issue's review without changing the
// task's automatic destination or adding a closing reference to the manual PR.
func (s *AutomationGraphService) recordManualPullRequestReview(ctx context.Context, task *models.Task, source, target *GitHubRepoRef, pr *GitHubPullRequest) error {
	issue, err := s.GitHubIssueTaskProvenance(ctx, task.ProjectID, task.ID)
	if err != nil || issue == nil {
		return err
	}
	n := githubIssueFromCanonicalResource(issue.IssueResourceID).Number
	if n <= 0 || !strings.EqualFold(issue.IssueResourceID, githubIssueResourceID(source, n)) {
		return errors.New("the workflow issue does not belong to the project repository")
	}
	opts := githubIssueRuntimeOptions{ProjectID: task.ProjectID, AutomationRepo: s.repo}
	return recordGitHubPullRequestReview(ctx, opts, source, task, GitHubIssueActionRequest{IssueNumber: n}, githubPullRequestResourceID(target, pr.Number), pr.HeadSHA, issue.AutomationID)
}

func recordGitHubPullRequestReview(ctx context.Context, opts githubIssueRuntimeOptions, repo *GitHubRepoRef, task *models.Task, req GitHubIssueActionRequest, prResourceID, headSHA, manualAutomationID string) error {
	automationContext, err := opts.AutomationRepo.ContextForTask(ctx, opts.ProjectID, task.ID)
	if err != nil || len(automationContext.Bindings) == 0 {
		return err
	}
	// A manual choice can move review without changing View PR. Record the
	// shared branch commit so a retry can recognize an already reviewed push.
	metadata, err := json.Marshal(struct {
		PublishedHeadSHA string `json:"published_head_sha,omitempty"`
	}{PublishedHeadSHA: headSHA})
	if err != nil {
		return err
	}
	// An explicit user action has no execution ID. Give it a distinct review
	// so a pending status check for an earlier publication cannot override it.
	reviewKey := prResourceID + ":review"
	if manualAutomationID != "" {
		reviewKey += ":manual:" + persistence.NewID()
	} else if opts.ExecutionID != "" {
		reviewKey += ":" + opts.ExecutionID
	}
	for _, sourceBinding := range automationContext.Bindings {
		if manualAutomationID != "" && sourceBinding.AutomationID != manualAutomationID {
			continue
		}
		openPRNode, err := opts.AutomationRepo.GetConnectedNodeByRole(ctx, opts.ProjectID, sourceBinding.AutomationID, sourceBinding.VersionID, sourceBinding.NodeID, "open_pull_request", true)
		if err != nil {
			return err
		}
		// ContextForTask follows the work item's current position. During review,
		// the Open PR step is the predecessor, including when a closed PR is replaced.
		fromImplementation := openPRNode != nil
		if !fromImplementation {
			openPRNode, err = opts.AutomationRepo.GetConnectedNodeByRole(ctx, opts.ProjectID, sourceBinding.AutomationID, sourceBinding.VersionID, sourceBinding.NodeID, "open_pull_request", false)
			if err != nil {
				return err
			}
		}
		// Registration can stop after entering Open PR but before entering review.
		// In that case resume from the current node instead of replaying Open PR.
		openPRNodeID := sourceBinding.NodeID
		if openPRNode != nil {
			openPRNodeID = openPRNode.ID
		}
		reviewNode, err := opts.AutomationRepo.GetConnectedNodeByRole(ctx, opts.ProjectID, sourceBinding.AutomationID, sourceBinding.VersionID, openPRNodeID, "pull_request_review", true)
		if err != nil {
			return err
		}
		if reviewNode == nil || (!fromImplementation && openPRNode != nil && reviewNode.ID != sourceBinding.NodeID) {
			continue
		}
		if openPRNode == nil {
			// Only resume a partially recorded Open PR step, never an unrelated predecessor.
			predecessor, err := opts.AutomationRepo.GetConnectedNodeByRole(ctx, opts.ProjectID, sourceBinding.AutomationID, sourceBinding.VersionID, reviewNode.ID, "open_pull_request", false)
			if err != nil {
				return err
			}
			if predecessor == nil || predecessor.ID != sourceBinding.NodeID {
				continue
			}
		}
		prBinding := sourceBinding
		prBinding.NodeID = openPRNodeID
		resources := []models.AutomationActivityResource{{ResourceType: "task", ResourceID: task.ID}, {ResourceType: "pull_request", ResourceID: prResourceID}}
		if req.IssueNumber > 0 {
			resources = append(resources, models.AutomationActivityResource{ResourceType: "github_issue", ResourceID: githubIssueResourceID(repo, req.IssueNumber)})
		}
		if fromImplementation {
			if _, _, err := opts.AutomationRepo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
				Context: automationContext, Binding: sourceBinding,
				ActivityKey:  "work-item:" + sourceBinding.WorkItemID + ":implementation-task:" + task.ID,
				ActivityType: "implementation_task", ActivityStatus: models.AutomationActivityCompleted,
				Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: task.ID}},
				EventKey:  "work-item:" + sourceBinding.WorkItemID + ":implementation-completed:" + task.ID,
				ToNodeID:  sourceBinding.NodeID, Transition: models.AutomationTransitionCompleted,
			}); err != nil {
				return err
			}
			if _, _, err := opts.AutomationRepo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
				Context: automationContext, Binding: prBinding,
				ActivityKey: prResourceID + ":open", ActivityType: "open_pull_request", ActivityStatus: models.AutomationActivityCompleted,
				Resources: resources, EventKey: prResourceID + ":opened", FromNodeID: sourceBinding.NodeID,
				ToNodeID: openPRNodeID, Transition: models.AutomationTransitionEntered,
			}); err != nil {
				return err
			}
		}
		if _, _, err := opts.AutomationRepo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
			Context: automationContext, Binding: prBinding,
			ActivityKey: prResourceID + ":open", ActivityType: "open_pull_request", ActivityStatus: models.AutomationActivityCompleted,
			Resources: resources, EventKey: reviewKey, FromNodeID: openPRNodeID, MetadataJSON: string(metadata),
			ToNodeID: reviewNode.ID, Transition: models.AutomationTransitionWaiting,
		}); err != nil {
			return err
		}
	}
	return nil
}
