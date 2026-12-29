package service

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type TaskPullRequestGitHubProvider interface {
	ResolveRepo(ctx context.Context, repoURL, repoPath string) (*GitHubRepoRef, error)
	DefaultBranch(ctx context.Context, repo *GitHubRepoRef) (string, error)
	PublishBranch(ctx context.Context, repo *GitHubRepoRef, publishReq GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error)
	GetPullRequest(ctx context.Context, repo *GitHubRepoRef, number int) (*GitHubPullRequest, error)
	FindPullRequestByBranch(ctx context.Context, repo *GitHubRepoRef, branch string) (*GitHubPullRequest, error)
	CreatePullRequest(ctx context.Context, repo *GitHubRepoRef, createReq GitHubCreatePullRequestRequest) (*GitHubPullRequest, error)
	GlobalAPIEndpoint(ctx context.Context) string
}

type pullRequestRepositoryReader interface {
	RepositoryOptions(context.Context, *GitHubRepoRef) (*GitHubRepositoryOptions, error)
}

type pullRequestBaseValidator interface {
	ValidatePullRequestBase(context.Context, *GitHubRepoRef, string) error
}

type pullRequestTargetFinder interface {
	FindPullRequestForTarget(context.Context, *GitHubRepoRef, string, string, string) (*GitHubPullRequest, error)
}

type taskPullRequestBodyUpdater interface {
	UpdatePullRequestBody(ctx context.Context, repo *GitHubRepoRef, number int, body string) error
}

type taskPullRequestBranchReplacer interface {
	GetPullRequest(ctx context.Context, repo *GitHubRepoRef, number int) (*GitHubPullRequest, error)
	ReplaceBranchHead(ctx context.Context, repo *GitHubRepoRef, req GitHubReplaceBranchHeadRequest) (string, error)
}

type TaskPullRequestService struct {
	github             TaskPullRequestGitHubProvider
	repo               persistence.TaskPullRequestStore
	taskCommitStatRepo persistence.TaskCommitStatStore
	taskRepo           persistence.TaskStore
	automationGraph    *AutomationGraphService
}

var errPublicationUnchanged = errors.New("no new changes since the last PR")
var errReplacementDraftNeeded = errors.New("pull request needs a new draft")

// Carry the resolved target out of the repository lock for manual generation.
type manualPRDraftNeeded struct{ base string }

func (*manualPRDraftNeeded) Error() string { return "manual pull request needs a draft" }

type OpenTaskPullRequestOptions struct {
	closingIssueRef         string
	previousClosingIssueRef string
	TargetRepoURL           string
	Title                   string
	Body                    string
	BodyForCreationOnly     bool                                                         // Generated drafts must never replace an existing PR description.
	GenerateDraft           func(context.Context, *models.Task, string) (string, string) `json:"-"`
	Base                    string
	Draft                   bool
	DiffSummary             string
	IssueNumber             *int
	IssueURL                string
	followupPR              int // Allow replacement only after GitHub confirms closure.
	// An automatic retry can discover a published PR before its local record was saved.
	automatic bool
}

type OpenTaskPullRequestResult struct {
	PullRequest          *GitHubPullRequest
	Record               *models.TaskPullRequest
	ReusedExistingRecord bool
	ReusedRemote         bool
	Created              bool
}

func NewTaskPullRequestService(github TaskPullRequestGitHubProvider, repo persistence.TaskPullRequestStore) *TaskPullRequestService {
	return &TaskPullRequestService{github: github, repo: repo}
}

func (s *TaskPullRequestService) SetAutomationGraphService(graph *AutomationGraphService) *TaskPullRequestService {
	s.automationGraph = graph
	return s
}

func (s *TaskPullRequestService) SetTaskRepo(repo persistence.TaskStore) *TaskPullRequestService {
	s.taskRepo = repo
	return s
}

func (s *TaskPullRequestService) CheckSharedPublication(ctx context.Context, task *models.Task) error {
	err := checkSharedWriters(ctx, s.taskRepo, task)
	if errors.Is(err, errSwarmWorkersActive) {
		return errors.New("Wait for swarm workers to finish before publishing a pull request.")
	}
	return err
}

func (s *TaskPullRequestService) SetTaskCommitStatRepo(repo persistence.TaskCommitStatStore) *TaskPullRequestService {
	s.taskCommitStatRepo = repo
	return s
}

func IsOpenPullRequestState(state string) bool {
	return strings.EqualFold(strings.TrimSpace(state), "open")
}

func isClosedPullRequest(pr *GitHubPullRequest) bool {
	return pr != nil && (pr.Merged || strings.EqualFold(pr.State, "closed") || strings.EqualFold(pr.State, "merged"))
}

func ValidateTaskPullRequestLiveState(project *models.Project, task *models.Task, repoRef *GitHubRepoRef, pr *GitHubPullRequest) error {
	if pr == nil {
		return fmt.Errorf("pull request was not found")
	}
	if !IsOpenPullRequestState(pr.State) {
		state := strings.TrimSpace(pr.State)
		if state == "" {
			state = "not open"
		}
		return fmt.Errorf("pull request #%d is %s", pr.Number, state)
	}
	return validatePullRequestSource(project, task, repoRef, pr)
}

func validatePullRequestSource(project *models.Project, task *models.Task, repoRef *GitHubRepoRef, pr *GitHubPullRequest) error {
	branch := strings.TrimSpace(task.WorktreeBranch)
	if branch == "" {
		return fmt.Errorf("task has no worktree branch")
	}
	if strings.TrimSpace(pr.HeadRef) != branch {
		return fmt.Errorf("pull request #%d head branch %q does not match task worktree branch %q", pr.Number, pr.HeadRef, branch)
	}
	expectedRepo := expectedTaskPullRequestRepoFullName(project, repoRef)
	if expectedRepo == "" {
		return fmt.Errorf("project repository is unavailable for pull request verification")
	}
	if !strings.EqualFold(strings.TrimSpace(pr.HeadRepoFullName), expectedRepo) {
		return fmt.Errorf("pull request #%d head repository %q does not match project repository %q", pr.Number, pr.HeadRepoFullName, expectedRepo)
	}
	return nil
}

func ValidateTaskPullRequestCurrentPublication(project *models.Project, task *models.Task, repoRef *GitHubRepoRef, pr *GitHubPullRequest, publishedHeadSHA string) error {
	if err := ValidateTaskPullRequestLiveState(project, task, repoRef, pr); err != nil {
		return err
	}
	publishedHeadSHA = strings.TrimSpace(publishedHeadSHA)
	if publishedHeadSHA == "" {
		return fmt.Errorf("pull request publication head is not recorded")
	}
	liveHeadSHA := strings.TrimSpace(pr.HeadSHA)
	if liveHeadSHA == "" {
		return fmt.Errorf("pull request #%d head sha is unavailable", pr.Number)
	}
	if !strings.EqualFold(liveHeadSHA, publishedHeadSHA) {
		return fmt.Errorf("pull request #%d head sha %q does not match published branch head %q", pr.Number, liveHeadSHA, publishedHeadSHA)
	}
	return nil
}

func expectedTaskPullRequestRepoFullName(project *models.Project, repoRef *GitHubRepoRef) string {
	if repoRef != nil {
		if fullName := strings.TrimSpace(repoRef.FullName); fullName != "" {
			return fullName
		}
		return strings.Trim(strings.TrimSpace(repoRef.Owner)+"/"+strings.TrimSpace(repoRef.Name), "/")
	}
	if project != nil && strings.TrimSpace(project.RepoURL) != "" {
		if parsed, err := ParseGitHubRepoURL(project.RepoURL); err == nil {
			return strings.TrimSpace(parsed.FullName)
		}
	}
	return ""
}

func (s *TaskPullRequestService) ReplaceBranchHeadForTask(ctx context.Context, project *models.Project, task *models.Task, expectedHead string) (*models.TaskPullRequest, error) {
	return s.replaceBranchHeadWithRepositoryMutation(ctx, project, task, expectedHead)
}

func (s *TaskPullRequestService) ReplaceBranchHeadForAutomationTask(ctx context.Context, project *models.Project, task *models.Task, expectedHead string) (*models.TaskPullRequest, error) {
	return s.replaceBranchHeadWithRepositoryMutation(ctx, project, task, expectedHead)
}

func (s *TaskPullRequestService) replaceBranchHeadWithRepositoryMutation(ctx context.Context, project *models.Project, task *models.Task, expectedHead string) (*models.TaskPullRequest, error) {
	if project == nil || strings.TrimSpace(project.RepoPath) == "" {
		return nil, fmt.Errorf("project has no repository path configured")
	}
	var result *models.TaskPullRequest
	err := WithRepositoryMutation(project.RepoPath, func() error {
		var err error
		result, err = s.replaceBranchHeadForTask(ctx, project, task, expectedHead)
		return err
	})
	return result, err
}

func (s *TaskPullRequestService) replaceBranchHeadForTask(ctx context.Context, project *models.Project, task *models.Task, expectedHead string) (*models.TaskPullRequest, error) {
	if task == nil {
		return nil, fmt.Errorf("task is required")
	}
	if project == nil {
		return nil, fmt.Errorf("project is required")
	}
	if task.ProjectID != "" && project.ID != "" && task.ProjectID != project.ID {
		return nil, fmt.Errorf("task does not belong to project")
	}
	if strings.TrimSpace(task.WorktreePath) == "" {
		return nil, fmt.Errorf("task has no worktree path")
	}
	if strings.TrimSpace(task.WorktreeBranch) == "" {
		return nil, fmt.Errorf("task has no worktree branch")
	}
	if s == nil || s.github == nil {
		return nil, fmt.Errorf("github integration is not configured")
	}
	if s.repo == nil {
		return nil, fmt.Errorf("task pull request repository not available")
	}
	if strings.TrimSpace(project.RepoPath) == "" {
		return nil, fmt.Errorf("project has no repository path configured")
	}
	existingPR, err := s.repo.GetByTaskID(ctx, task.ID)
	if err != nil {
		return nil, fmt.Errorf("checking existing pull request: %w", err)
	}
	if existingPR == nil {
		return nil, fmt.Errorf("task has no linked pull request to replace")
	}
	replacer, ok := s.github.(taskPullRequestBranchReplacer)
	if !ok {
		return nil, fmt.Errorf("github integration does not support branch replacement")
	}
	repoPathForResolution := ""
	if strings.TrimSpace(project.RepoURL) == "" {
		repoPathForResolution = project.RepoPath
	}
	repoRef, err := s.github.ResolveRepo(ctx, project.RepoURL, repoPathForResolution)
	if err != nil {
		return nil, fmt.Errorf("resolving repository: %w", err)
	}
	repoRef.ProjectID = project.ID
	if err := ConfigureProjectGitHub(ctx, s.github, repoRef); err != nil {
		return nil, fmt.Errorf("configuring GitHub API endpoint: %w", err)
	}
	targetRepo, err := TaskPullRequestTarget(existingPR.PRURL, existingPR.PRNumber, repoRef)
	if err != nil {
		return nil, err
	}
	if existingPR.HeadRepoURL != "" {
		head, err := SameHostGitHubRepo(existingPR.HeadRepoURL, repoRef)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(head.FullName, repoRef.FullName) {
			if err := s.validatePublicationRepository(ctx, repoRef, head); err != nil {
				return nil, err
			}
		}
		repoRef = head
	}
	linkedPR, err := replacer.GetPullRequest(ctx, targetRepo, existingPR.PRNumber)
	if err != nil {
		return nil, fmt.Errorf("fetching linked pull request: %w", err)
	}
	if linkedPR == nil {
		return nil, fmt.Errorf("linked pull request #%d was not found", existingPR.PRNumber)
	}
	if err := ValidateTaskPullRequestLiveState(project, task, repoRef, linkedPR); err != nil {
		return nil, err
	}
	replacementHead, err := replacer.ReplaceBranchHead(ctx, repoRef, GitHubReplaceBranchHeadRequest{
		WorktreePath: task.WorktreePath,
		Branch:       task.WorktreeBranch,
		ExpectedHead: expectedHead,
	})
	if err != nil {
		return nil, fmt.Errorf("replacing pull request branch head: %w", err)
	}
	replacementHead = strings.TrimSpace(replacementHead)
	if !isGitHubCommitSHA(replacementHead) {
		return nil, fmt.Errorf("replacement pull request branch head is unavailable")
	}
	existingPR.PublishedHeadSHA = replacementHead
	existingPR.ReusedReviewID = ""
	if err := s.repo.Upsert(ctx, existingPR); err != nil {
		return nil, fmt.Errorf("recording replacement pull request branch head: %w", err)
	}
	if err := s.repo.SetNeedsRepublish(ctx, task.ID, false); err != nil {
		return nil, fmt.Errorf("clearing pull request publication requirement: %w", err)
	}
	existingPR.NeedsRepublish = false
	return existingPR, nil
}

func (s *TaskPullRequestService) OpenForTask(ctx context.Context, project *models.Project, task *models.Task, opts OpenTaskPullRequestOptions) (*OpenTaskPullRequestResult, error) {
	return s.openForTaskWithRepositoryMutation(ctx, project, task, opts, nil)
}

// OpenForTaskValidated serializes publication and reloads authoritative project
// and task state inside the same repository mutation boundary before any Git write.
func (s *TaskPullRequestService) OpenForTaskValidated(ctx context.Context, project *models.Project, task *models.Task, opts OpenTaskPullRequestOptions, validate func() (*models.Project, *models.Task, error)) (*OpenTaskPullRequestResult, error) {
	return s.openForTaskWithRepositoryMutation(ctx, project, task, opts, validate)
}

func (s *TaskPullRequestService) OpenForAutomationTask(ctx context.Context, project *models.Project, task *models.Task, opts OpenTaskPullRequestOptions) (*OpenTaskPullRequestResult, error) {
	return s.openForTaskWithRepositoryMutation(ctx, project, task, opts, nil)
}

func (s *TaskPullRequestService) openForTaskWithRepositoryMutation(ctx context.Context, project *models.Project, task *models.Task, opts OpenTaskPullRequestOptions, validate func() (*models.Project, *models.Task, error)) (*OpenTaskPullRequestResult, error) {
	if project == nil || strings.TrimSpace(project.RepoPath) == "" {
		return nil, fmt.Errorf("project has no repository path configured")
	}
	var result *OpenTaskPullRequestResult
	currentTask := task
	publish := func() error {
		currentProject := project
		if validate != nil {
			var err error
			currentProject, currentTask, err = validate()
			if err != nil {
				return err
			}
		}
		if err := s.CheckSharedPublication(ctx, currentTask); err != nil {
			return err
		}
		var err error
		result, err = s.openForTask(ctx, currentProject, currentTask, opts)
		return err
	}
	// Match merge lock order and release both locks while generating a draft.
	attempt := func() error {
		if task != nil && task.SwarmStatus == models.DynamicSwarm && task.SwarmRole == models.SwarmRoleParent {
			unlock := persistence.LockTaskLifecycle(task.ID)
			defer unlock()
		}
		return WithRepositoryMutation(project.RepoPath, publish)
	}
	err := attempt()
	var draft *manualPRDraftNeeded
	if errors.As(err, &draft) && opts.GenerateDraft != nil {
		// Generate outside the lease, then revalidate before the only push.
		opts.Title, opts.Body = opts.GenerateDraft(ctx, currentTask, draft.base)
		opts.BodyForCreationOnly = true
		opts.GenerateDraft = nil
		err = attempt()
	}
	return result, err
}

func branchPublicationMessage(repo *GitHubRepoRef, branch string, err error) string {
	operation := "publish task branch"
	var step *githubPublishStepError
	if errors.As(err, &step) {
		operation = step.operation
		if step.branch != "" {
			branch = step.branch
		}
	}
	// Never interpolate the remote URL, provider response, or local Git output.
	return fmt.Sprintf("Could not %s %q in %q.", operation, branch, repo.Owner+"/"+repo.Name)
}

// manualPRLocalBase keeps the draft and snapshot on the same local history.
// An upstream PR target may not have a matching branch in this checkout.
func manualPRLocalBase(ctx context.Context, task *models.Task, target string) string {
	fallback := strings.TrimSpace(task.MergeTargetBranch)
	if target == "" || task.WorktreePath == "" {
		return fallback
	}
	if fallback != "" && target != fallback {
		if _, err := defaultRunGit(ctx, task.WorktreePath, nil, "show-ref", "--verify", "--quiet", "refs/heads/"+target); err != nil {
			return fallback
		}
	}
	return target
}

func taskHeadAlreadyPublished(ctx context.Context, dir string, pr *models.TaskPullRequest) bool {
	if pr == nil || pr.PRNumber <= 0 || pr.PublishedHeadSHA == "" || pr.NeedsRepublish {
		return false
	}
	head, err := defaultRunGit(ctx, dir, nil, "rev-parse", "HEAD")
	return err == nil && strings.TrimSpace(string(head)) == pr.PublishedHeadSHA
}

func (s *TaskPullRequestService) openForTask(ctx context.Context, project *models.Project, task *models.Task, opts OpenTaskPullRequestOptions) (*OpenTaskPullRequestResult, error) {
	if task == nil {
		return nil, fmt.Errorf("task is required")
	}
	if project == nil {
		return nil, fmt.Errorf("project is required")
	}
	if task.ProjectID != "" && project.ID != "" && task.ProjectID != project.ID {
		return nil, fmt.Errorf("task does not belong to project")
	}
	if strings.TrimSpace(task.WorktreeBranch) == "" {
		return nil, fmt.Errorf("task has no worktree branch")
	}
	if s == nil || s.github == nil {
		return nil, fmt.Errorf("github integration is not configured")
	}
	if s.repo == nil {
		return nil, fmt.Errorf("task pull request repository not available")
	}
	if strings.TrimSpace(project.RepoPath) == "" {
		return nil, fmt.Errorf("project has no repository path configured")
	}

	// Keep detailed errors for manual callers. Automatic publication persists
	// only the operation description and safe diagnostics in task history.
	publicationError := func(message string, cause error) error {
		if !opts.automatic {
			return cause
		}
		return &gitPublicationError{message: message, cause: cause}
	}
	existingPR, err := s.repo.GetByTaskID(ctx, task.ID)
	if err != nil {
		return nil, publicationError("Could not read the saved PR record.", fmt.Errorf("checking existing pull request: %w", err))
	}

	needsDraft := opts.GenerateDraft != nil && task.WorktreePath != "" && opts.Title == "" && opts.Body == ""
	if needsDraft && existingPR == nil {
		return nil, &manualPRDraftNeeded{base: opts.Base}
	}

	repoPathForResolution := ""
	if strings.TrimSpace(project.RepoURL) == "" {
		repoPathForResolution = project.RepoPath
	}
	repoRef, err := s.github.ResolveRepo(ctx, project.RepoURL, repoPathForResolution)
	if err != nil {
		return nil, publicationError("Could not identify the GitHub repository. Check the project remote URL.", fmt.Errorf("resolving repository: %w", err))
	}
	repoRef.ProjectID = project.ID
	if err := ConfigureProjectGitHub(ctx, s.github, repoRef); err != nil {
		return nil, publicationError("Could not configure the GitHub API endpoint. Check the repository host.", fmt.Errorf("configuring GitHub API endpoint: %w", err))
	}
	// Keep the project as the issue source even when publication uses a personal fork.
	projectSource := repoRef
	headRepo := repoRef
	if existingPR != nil && existingPR.HeadRepoURL != "" {
		headRepo, err = SameHostGitHubRepo(existingPR.HeadRepoURL, repoRef)
		if err != nil {
			return nil, publicationError("Could not verify the source or target repository for the PR.", err)
		}
		if !strings.EqualFold(headRepo.FullName, repoRef.FullName) {
			if err := s.validatePublicationRepository(ctx, repoRef, headRepo); err != nil {
				return nil, publicationError("Could not verify the source or target repository for the PR.", err)
			}
		}
	}
	// Keep the shared source branch's push guard even when the selected
	// destination doesn't match the most recently created PR.
	previousPR := existingPR
	manualTarget := !opts.automatic && opts.followupPR == 0 && opts.TargetRepoURL != "" && opts.Base != ""
	if opts.TargetRepoURL != "" && opts.followupPR == 0 {
		repoRef, err = SameHostGitHubRepo(opts.TargetRepoURL, headRepo)
		if err != nil {
			return nil, publicationError("Could not verify the source or target repository for the PR.", err)
		}
	}
	if existingPR != nil {
		// The published commit belongs to the shared source branch, even when
		// View PR points to a different destination.
		if opts.automatic && opts.followupPR == 0 {
			if existingPR.PRNumber <= 0 {
				return nil, errors.New("Check the linked PR number.")
			}
			if taskHeadAlreadyPublished(ctx, task.WorktreePath, existingPR) {
				return nil, errPublicationUnchanged
			}
		}
		linked, err := TaskPullRequestTarget(existingPR.PRURL, existingPR.PRNumber, headRepo)
		if err != nil {
			return nil, publicationError("Could not verify the source or target repository for the PR.", err)
		}
		// Explicit follow-ups and manual callers without a selection use the linked PR.
		if opts.followupPR != 0 || (!opts.automatic && opts.TargetRepoURL == "") {
			repoRef = linked
		} else if !strings.EqualFold(repoRef.FullName, linked.FullName) || (opts.Base != "" && existingPR.BaseBranch != "" && opts.Base != existingPR.BaseBranch) {
			existingPR = nil
			if needsDraft {
				return nil, &manualPRDraftNeeded{base: opts.Base}
			}
		}
	}
	if existingPR != nil {
		if opts.automatic && opts.followupPR == 0 {
			opts.followupPR = existingPR.PRNumber
		}
		if existingPR.BaseBranch != "" {
			opts.Base = existingPR.BaseBranch
		}
		// A composer selection needs the live base even for a same-repository PR.
		if manualTarget || (!opts.automatic && !strings.EqualFold(repoRef.FullName, headRepo.FullName)) {
			opts.followupPR = existingPR.PRNumber
		} else if needsDraft {
			live, err := s.github.GetPullRequest(ctx, repoRef, existingPR.PRNumber)
			if err != nil {
				return nil, fmt.Errorf("checking linked pull request #%d: %w", existingPR.PRNumber, err)
			}
			if live == nil || live.Number != existingPR.PRNumber {
				return nil, fmt.Errorf("could not verify linked pull request #%d", existingPR.PRNumber)
			}
			if isClosedPullRequest(live) {
				return nil, &manualPRDraftNeeded{base: opts.Base}
			}
			if err := ValidateTaskPullRequestLiveState(project, task, headRepo, live); err != nil {
				return nil, err
			}
		}
	}
	if opts.Base == "" && !strings.EqualFold(repoRef.FullName, headRepo.FullName) {
		opts.Base, err = s.github.DefaultBranch(ctx, repoRef)
		if err != nil {
			return nil, publicationError("Could not verify the source or target repository for the PR.", err)
		}
	}
	var validatedExistingPR *GitHubPullRequest
	replacing := false
	if number := opts.followupPR; number > 0 {
		if existingPR == nil || existingPR.PRNumber != number {
			return nil, publicationError("The linked PR record changed before publication.", fmt.Errorf("linked pull request #%d is no longer the recorded pull request", number))
		}
		livePR, err := s.github.GetPullRequest(ctx, repoRef, number)
		if err != nil {
			return nil, publicationError("Could not fetch the linked PR from GitHub.", fmt.Errorf("checking linked pull request #%d: %w", number, err))
		}
		if isClosedPullRequest(livePR) {
			if livePR.Number != number || validatePullRequestSource(project, task, headRepo, livePR) != nil {
				return nil, publicationError("The previous PR source changed.", errRemotePRChanged)
			}
			replacing = true
		} else if err := ValidateTaskPullRequestLiveState(project, task, headRepo, livePR); err != nil {
			message := "The linked PR source repository does not match the task repository."
			switch {
			case livePR == nil:
				message = "GitHub did not return the linked PR."
			case !IsOpenPullRequestState(livePR.State):
				message = "The linked PR is no longer open."
			case strings.TrimSpace(livePR.HeadRef) != strings.TrimSpace(task.WorktreeBranch):
				message = "The linked PR source branch does not match the task branch."
			}
			return nil, publicationError(fmt.Sprintf("PR #%d could not be verified. %s", number, message), fmt.Errorf("linked pull request #%d is unavailable: %w", number, err))
		}
		if manualTarget && (livePR.Number != number || livePR.BaseRef == "") {
			return nil, fmt.Errorf("could not verify the target branch of linked pull request #%d", number)
		}
		// A closed PR's last base does not constrain its automatic replacement.
		if !(opts.automatic && replacing) && opts.Base != "" && livePR.BaseRef != "" && opts.Base != livePR.BaseRef {
			if !manualTarget {
				return nil, publicationError("The linked PR now targets a different branch.", fmt.Errorf("linked pull request target has changed"))
			}
			// GitHub retargeted this PR. Keep its source guard and latest link,
			// then look up the selected destination as for any other branch.
			previousPR.BaseBranch = livePR.BaseRef
			existingPR = nil
		}
		if replacing || existingPR == nil {
			// Return before pushing so the caller can generate outside the repository lock.
			if needsDraft {
				return nil, &manualPRDraftNeeded{base: opts.Base}
			}
			if opts.automatic && opts.Body == "" {
				return nil, errReplacementDraftNeeded
			}
		}
		if !replacing {
			validatedExistingPR = livePR
		}
	}

	// An explicit follow-up can replace a linked upstream PR without a target URL.
	linkedUpstream := opts.automatic && replacing && !strings.EqualFold(repoRef.FullName, projectSource.FullName)
	validateTarget := linkedUpstream || (opts.TargetRepoURL != "" && (existingPR == nil || replacing))
	if validateTarget {
		// An explicit automatic target pins a parent. A changed local origin
		// must not turn that into a direct push to the upstream repository.
		if opts.automatic || !strings.EqualFold(repoRef.FullName, headRepo.FullName) {
			provider, ok := s.github.(pullRequestRepositoryReader)
			if !ok {
				return nil, publicationError("Could not verify the source or target repository for the PR.", fmt.Errorf("GitHub integration cannot verify the upstream repository"))
			}
			metadata, err := provider.RepositoryOptions(ctx, headRepo)
			if err != nil {
				return nil, publicationError("Could not verify the source or target repository for the PR.", err)
			}
			if metadata == nil || metadata.Parent == nil || !strings.EqualFold(metadata.Parent.FullName, repoRef.FullName) {
				return nil, publicationError("The Auto-PR repository is no longer the upstream parent. Check the webhook or project settings.", fmt.Errorf("PR target must be the project repository or its upstream parent"))
			}
		}
	}

	issueRepo := projectSource
	if previousPR == nil {
		if provider, ok := s.github.(taskPublicationRepositoryProvider); ok {
			headRepo, err = provider.PreparePublicationRepository(ctx, headRepo)
			if err != nil {
				return nil, publicationError("Could not prepare the repository for publication. Check write access and fork settings.", fmt.Errorf("preparing publication repository: %w", err))
			}
		}
	}

	issueOpts := opts
	if existingPR != nil {
		if opts.IssueNumber != nil && existingPR.IssueNumber != nil && *opts.IssueNumber == *existingPR.IssueNumber && strings.TrimSpace(issueOpts.IssueURL) == "" {
			issueOpts.IssueURL = existingPR.IssueURL
		}
		opts.previousClosingIssueRef = taskIssueClosingRef(OpenTaskPullRequestOptions{IssueNumber: existingPR.IssueNumber, IssueURL: existingPR.IssueURL}, issueRepo.HTMLURL)
	}
	opts.closingIssueRef = taskIssueClosingRef(issueOpts, issueRepo.HTMLURL)
	createReq := s.buildCreatePullRequestRequest(ctx, project, task, opts, repoRef)
	if validateTarget {
		if validator, ok := s.github.(pullRequestBaseValidator); ok {
			if err := validator.ValidatePullRequestBase(ctx, repoRef, createReq.Base); err != nil {
				return nil, publicationError("Could not verify the target branch in the Auto-PR repository.", err)
			}
		}
	}
	if !strings.EqualFold(repoRef.FullName, headRepo.FullName) {
		createReq.Head = headRepo.Owner + ":" + task.WorktreeBranch
		createReq.HeadRepo = headRepo.Name
	}
	// A full revert has no diff for a new draft, but an older open PR at
	// the configured destination still needs the new commits.
	if opts.automatic && previousPR != nil && existingPR == nil && opts.Body == "" {
		match, err := s.findPullRequestForTarget(ctx, repoRef, headRepo, createReq)
		if err != nil {
			return nil, publicationError("Could not check for an existing PR at the Auto-PR destination.", err)
		}
		if match == nil || isClosedPullRequest(match) {
			return nil, errReplacementDraftNeeded
		}
		if match.BaseRef != createReq.Base || ValidateTaskPullRequestLiveState(project, task, headRepo, match) != nil {
			return nil, errRemotePRChanged
		}
		validatedExistingPR = match
	}
	commitMessage := worktreeChangeSubject(task.WorktreePath, opts.DiffSummary)
	// A clean worktree can still have committed changes to publish against the base.
	if commitMessage == "" {
		title, _, _ := strings.Cut(strings.TrimSpace(createReq.Title), "\n")
		commitMessage = truncateCommitSubject(title)
	}
	if commitMessage == "" {
		commitMessage = "Publish branch " + task.WorktreeBranch
	}
	// A successful push can precede a failed PR lookup or creation. Keep the
	// retry guard separate from the last verified PR until GitHub confirms it.
	pendingHead, err := s.repo.GetPendingHead(ctx, task.ID, headRepo.HTMLURL, task.WorktreeBranch)
	if err != nil {
		return nil, publicationError("Could not read the last saved branch push.", fmt.Errorf("checking the last branch push: %w", err))
	}
	expectedHead := pendingHead
	if previousPR != nil && expectedHead == "" {
		expectedHead = strings.TrimSpace(previousPR.PublishedHeadSHA)
		if opts.automatic && expectedHead == "" {
			return nil, errors.New("Cannot verify the last published PR commit. Review the remote branch before publishing.")
		}
	}
	if validatedExistingPR != nil && expectedHead != "" && !strings.EqualFold(validatedExistingPR.HeadSHA, expectedHead) {
		return nil, errRemotePRChanged
	}
	sameRepo := strings.EqualFold(repoRef.FullName, headRepo.FullName)
	localBase := task.MergeTargetBranch
	if !opts.automatic && sameRepo {
		localBase = manualPRLocalBase(ctx, task, createReq.Base)
	}
	allowMissing := replacing || (!opts.automatic && sameRepo && previousPR != nil)
	if previousPR != nil && existingPR == nil && (previousPR.PRState == "closed" || previousPR.PRState == "merged") {
		allowMissing = true
	}
	publishResult, err := s.github.PublishBranch(ctx, headRepo, GitHubPublishBranchRequest{
		RepoPath:             project.RepoPath,
		WorktreePath:         task.WorktreePath,
		Branch:               task.WorktreeBranch,
		BaseBranch:           createReq.Base,
		ExpectedHeadSHA:      expectedHead,
		AllowMissingBranch:   allowMissing,
		RequireNewBranch:     opts.automatic && existingPR == nil && expectedHead == "",
		PreserveLocalHistory: !sameRepo || task.WorktreePath != "",
		AllowSnapshot:        sameRepo,
		LocalBaseBranch:      localBase,
		CommitMessage:        commitMessage,
		CommitterName:        "OpenVibely Bot",
		CommitterEmail:       "bot@openvibely.ai",
	})
	if err != nil {
		return nil, publicationError(branchPublicationMessage(headRepo, task.WorktreeBranch, err), fmt.Errorf("publishing branch: %w", err))
	}
	publishedHeadSHA := ""
	if publishResult != nil {
		publishedHeadSHA = strings.TrimSpace(publishResult.HeadSHA)
	}
	if publishedHeadSHA == "" {
		return nil, publicationError("GitHub did not return a commit ID for the published branch.", fmt.Errorf("publishing branch did not return a remote head sha"))
	}
	// A legacy API publication can have the same tree under a different local SHA.
	if opts.automatic && replacing && !existingPR.NeedsRepublish && strings.EqualFold(publishedHeadSHA, existingPR.PublishedHeadSHA) {
		return nil, errPublicationUnchanged
	}
	if expectedHead != publishedHeadSHA {
		// The push is already visible on GitHub, even if this run was cancelled.
		if err := s.repo.SavePendingHead(context.WithoutCancel(ctx), task.ID, headRepo.HTMLURL, task.WorktreeBranch, publishedHeadSHA); err != nil {
			return nil, publicationError("Branch published, but the new commit ID could not be saved locally.", fmt.Errorf("saving the published branch head: %w", err))
		}
	}
	if publishResult != nil && publishResult.CreatedCommit {
		s.recordPublishedCommitStat(ctx, task, publishResult, createReq.Base, commitMessage)
	}
	if validatedExistingPR != nil {
		// The guarded push verified the head. GitHub's PR response may lag behind it.
		publishedPR := *validatedExistingPR
		publishedPR.HeadSHA = publishedHeadSHA
		validatedExistingPR = &publishedPR
	}
	// Record the user's choice only after the verified PR is saved, while the
	// repository lock still orders it with respect to automatic publications.
	finish := func(result *OpenTaskPullRequestResult) (*OpenTaskPullRequestResult, error) {
		if s.automationGraph != nil && !opts.automatic {
			if err := s.automationGraph.recordManualPullRequestReview(ctx, task, projectSource, repoRef, result.PullRequest); err != nil {
				return nil, publicationError("PR published, but workflow tracking could not be updated. Retry Create PR for the same destination.", err)
			}
		}
		return result, nil
	}
	if existingPR != nil && !replacing && (validatedExistingPR != nil || IsOpenPullRequestState(existingPR.PRState)) {
		livePR := validatedExistingPR
		if livePR == nil {
			livePR, err = s.github.GetPullRequest(ctx, repoRef, existingPR.PRNumber)
			if err != nil {
				return nil, publicationError("Branch published, but the linked PR could not be fetched.", fmt.Errorf("verifying existing pull request #%d: %w", existingPR.PRNumber, err))
			}
		}
		if err := ValidateTaskPullRequestCurrentPublication(project, task, headRepo, livePR, publishedHeadSHA); err == nil {
			if body, update := reusedPullRequestBody(livePR.Body, createReq.Body, existingPR.IssueNumber, opts); update {
				if updater, ok := s.github.(taskPullRequestBodyUpdater); ok {
					if err := updater.UpdatePullRequestBody(ctx, repoRef, existingPR.PRNumber, body); err != nil {
						return nil, publicationError("Branch published, but the PR description could not be updated.", fmt.Errorf("updating existing pull request #%d body: %w", existingPR.PRNumber, err))
					}
					livePR.Body = body
				}
			}
			liveURL := strings.TrimSpace(livePR.URL)
			liveState := strings.TrimSpace(livePR.State)
			changed := existingPR.HeadRepoURL != headRepo.HTMLURL || pendingHead != "" || existingPR.ReusedReviewID != ""
			existingPR.ReusedReviewID = ""
			existingPR.HeadRepoURL = headRepo.HTMLURL
			if livePR.BaseRef != "" && existingPR.BaseBranch != livePR.BaseRef {
				existingPR.BaseBranch = livePR.BaseRef
				changed = true
			}
			changed = changed || existingPR.PRURL != liveURL || existingPR.PRState != liveState || existingPR.PublishedHeadSHA != publishedHeadSHA
			existingPR.PRURL = liveURL
			existingPR.PRState = liveState
			existingPR.PublishedHeadSHA = publishedHeadSHA
			changed = mergeTaskPullRequestIssueMetadata(existingPR, opts) || changed
			if changed {
				if err := s.repo.Upsert(ctx, existingPR); err != nil {
					return nil, publicationError("PR published, but its record could not be saved locally.", fmt.Errorf("saving pull request publication state: %w", err))
				}
			}
			if existingPR.NeedsRepublish {
				if err := s.repo.SetNeedsRepublish(ctx, task.ID, false); err != nil {
					return nil, publicationError("PR published, but its local publication status could not be updated.", fmt.Errorf("clearing pull request publication requirement: %w", err))
				}
				existingPR.NeedsRepublish = false
			}
			return finish(&OpenTaskPullRequestResult{
				PullRequest:          livePR,
				Record:               existingPR,
				ReusedExistingRecord: true,
			})
		}
	}

	// A retargeted manual PR can verify the shared head without matching the base.
	foundPR := validatedExistingPR
	if foundPR == nil || foundPR.BaseRef != createReq.Base {
		foundPR, err = s.findPullRequestForTarget(ctx, repoRef, headRepo, createReq)
		if err != nil {
			return nil, publicationError("Branch published, but the search for an existing PR failed.", fmt.Errorf("finding pull request: %w", err))
		}
	}

	pr := foundPR
	if pr != nil && !IsOpenPullRequestState(pr.State) {
		pr = nil
	}
	created := false
	if pr == nil {
		pr, err = s.github.CreatePullRequest(ctx, repoRef, createReq)
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "pull request already exists") {
				retryPR, findErr := s.findPullRequestForTarget(ctx, repoRef, headRepo, createReq)
				if findErr == nil && retryPR != nil {
					pr = retryPR
				} else {
					return nil, publicationError("Branch published, but PR creation failed.", fmt.Errorf("creating pull request: %w", err))
				}
			} else {
				return nil, publicationError("Branch published, but PR creation failed.", fmt.Errorf("creating pull request: %w", err))
			}
		} else {
			created = true
		}
	}
	if pr == nil {
		return nil, publicationError("Branch published, but GitHub returned no PR.", fmt.Errorf("pull request was not created or found"))
	}
	prNumber := pr.Number
	if strings.TrimSpace(pr.HeadRef) == "" || strings.TrimSpace(pr.HeadRepoFullName) == "" || strings.TrimSpace(pr.HeadSHA) == "" || (manualTarget && !created && pr.BaseRef == "") {
		livePR, err := s.github.GetPullRequest(ctx, repoRef, prNumber)
		if err != nil {
			return nil, publicationError("Branch published, but the PR could not be fetched for verification.", fmt.Errorf("verifying pull request #%d: %w", prNumber, err))
		}
		pr = livePR
	}
	if err := ValidateTaskPullRequestCurrentPublication(project, task, headRepo, pr, publishedHeadSHA); err != nil {
		return nil, publicationError("Branch published, but the PR is closed or does not match the published branch and commit.", fmt.Errorf("pull request #%d is not current: %w", prNumber, err))
	}
	if !created {
		if manualTarget && pr.BaseRef != createReq.Base {
			return nil, fmt.Errorf("pull request #%d does not target the selected branch %q", prNumber, createReq.Base)
		}
		if body, update := reusedPullRequestBody(pr.Body, createReq.Body, nil, opts); update {
			if updater, ok := s.github.(taskPullRequestBodyUpdater); ok {
				if err := updater.UpdatePullRequestBody(ctx, repoRef, prNumber, body); err != nil {
					return nil, publicationError("Branch published, but the PR description could not be updated.", fmt.Errorf("updating existing pull request #%d body: %w", prNumber, err))
				}
				pr.Body = body
			}
		}
	}

	record := &models.TaskPullRequest{
		TaskID:           task.ID,
		HeadRepoURL:      headRepo.HTMLURL,
		BaseBranch:       createReq.Base,
		PRNumber:         pr.Number,
		PRURL:            pr.URL,
		PRState:          pr.State,
		PublishedHeadSHA: publishedHeadSHA,
		IssueNumber:      opts.IssueNumber,
		IssueURL:         strings.TrimSpace(opts.IssueURL),
	}
	// Reusing an older PR updates the shared branch, but View PR continues
	// to point at the most recently created PR.
	tracked := record
	if !created && previousPR != nil && existingPR == nil {
		previousPR.PublishedHeadSHA = publishedHeadSHA
		// Save the verified workflow destination with the push, before review
		// registration can fail. A later manual publication supersedes it.
		previousPR.ReusedReviewID = ""
		if opts.automatic && opts.IssueNumber != nil {
			previousPR.ReusedReviewID = githubPullRequestResourceID(repoRef, pr.Number)
		}
		tracked = previousPR
	}
	if err := s.repo.Upsert(ctx, tracked); err != nil {
		return nil, publicationError("PR published, but its record could not be saved locally.", fmt.Errorf("saving pull request record: %w", err))
	}
	if err := s.repo.SetNeedsRepublish(ctx, task.ID, false); err != nil {
		return nil, publicationError("PR published, but its local publication status could not be updated.", fmt.Errorf("clearing pull request publication requirement: %w", err))
	}
	record.NeedsRepublish = false
	return finish(&OpenTaskPullRequestResult{
		PullRequest:  pr,
		Record:       record,
		ReusedRemote: foundPR != nil || !created,
		Created:      created,
	})
}

// Resolve the issue against its source, never the PR destination.
func taskIssueClosingRef(opts OpenTaskPullRequestOptions, sourceRepoURL string) string {
	if raw := strings.TrimSpace(opts.IssueURL); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return ""
		}
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) != 4 || parts[2] != "issues" {
			return ""
		}
		n, err := strconv.Atoi(parts[3])
		if err != nil || n <= 0 || (opts.IssueNumber != nil && *opts.IssueNumber != n) {
			return ""
		}
		u.RawQuery, u.Fragment = "", ""
		return strings.TrimRight(u.String(), "/")
	}
	if opts.IssueNumber == nil || *opts.IssueNumber <= 0 {
		return ""
	}
	repo, err := ParseGitHubRepoURL(sourceRepoURL)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s/issues/%d", strings.TrimRight(repo.HTMLURL, "/"), *opts.IssueNumber)
}

// closingIssueNumber reads the number from an already validated issue URL.
func closingIssueNumber(ref string) int {
	n, err := strconv.Atoi(ref[strings.LastIndex(ref, "/")+1:])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// Qualify only closing references for the linked issue; leave other prose intact.
func qualifyIssueClosingReferences(body string, opts OpenTaskPullRequestOptions) string {
	if opts.closingIssueRef == "" {
		return body
	}
	var issueNumber int
	if opts.IssueNumber != nil {
		issueNumber = *opts.IssueNumber
	} else {
		// closingIssueRef is the validated, canonical issue URL. URL-only
		// callers still identify the issue whose shorthand needs qualifying.
		issueNumber = closingIssueNumber(opts.closingIssueRef)
		if issueNumber == 0 {
			return body
		}
	}
	pattern := regexp.MustCompile(fmt.Sprintf(`(?i)(\b(?:close[sd]?|fix(?:es|ed)?|resolve[sd]?)\s+)#%d(\b)`, issueNumber))
	return pattern.ReplaceAllStringFunc(body, func(match string) string {
		i := strings.LastIndex(match, "#")
		return match[:i] + opts.closingIssueRef
	})
}

func reusedPullRequestBody(existingBody, defaultBody string, previousIssueNumber *int, opts OpenTaskPullRequestOptions) (string, bool) {
	if opts.automatic || opts.BodyForCreationOnly {
		return "", false
	}
	if body := strings.TrimSpace(opts.Body); body != "" {
		return qualifyIssueClosingReferences(body, opts), true
	}
	if opts.closingIssueRef == "" {
		return "", false
	}

	closingLine := "Closes " + opts.closingIssueRef
	originalBody := strings.TrimSpace(existingBody)
	body := originalBody
	previousNumber := closingIssueNumber(opts.previousClosingIssueRef)
	if previousNumber == 0 && previousIssueNumber != nil {
		previousNumber = *previousIssueNumber
	}
	issueChanged := opts.previousClosingIssueRef != "" && !strings.EqualFold(opts.previousClosingIssueRef, opts.closingIssueRef)
	if opts.previousClosingIssueRef == "" && previousNumber > 0 {
		issueChanged = previousNumber != closingIssueNumber(opts.closingIssueRef)
	}
	if issueChanged {
		if previousNumber > 0 {
			body = removePullRequestIssueClosingLine(body, fmt.Sprintf("#%d", previousNumber))
		}
		if opts.previousClosingIssueRef != "" {
			body = removePullRequestIssueClosingLine(body, opts.previousClosingIssueRef)
		}
	}
	body = qualifyIssueClosingReferences(body, opts)
	if pullRequestBodyClosesIssue(body, opts.closingIssueRef) {
		if body != originalBody {
			return body, true
		}
		return "", false
	}
	if body == "" {
		return qualifyIssueClosingReferences(strings.TrimSpace(defaultBody), opts), true
	}
	return body + "\n\n" + closingLine, true
}

func removePullRequestIssueClosingLine(body string, issueRef string) string {
	lines := strings.Split(body, "\n")
	kept := lines[:0]
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if pullRequestClosingLineMatchesIssue(line, issueRef) {
			if i+1 < len(lines) && len(kept) > 0 && strings.TrimSpace(lines[i+1]) == "" && strings.TrimSpace(kept[len(kept)-1]) == "" {
				i++
			}
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func pullRequestClosingLineMatchesIssue(line string, issueRef string) bool {
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) == 3 && (fields[0] == "-" || fields[0] == "*" || fields[0] == "+") {
		fields = fields[1:]
	}
	if len(fields) != 2 {
		return false
	}
	keyword := strings.ToLower(strings.Trim(fields[0], "*_`:-[]()"))
	switch keyword {
	case "close", "closes", "closed", "fix", "fixes", "fixed", "resolve", "resolves", "resolved":
		ref := strings.Trim(fields[1], "*_`.,;:[]()")
		return strings.EqualFold(ref, issueRef)
	default:
		return false
	}
}

func pullRequestBodyClosesIssue(body string, issueRef string) bool {
	for _, line := range strings.Split(body, "\n") {
		fields := strings.Fields(line)
		for i := 0; i+1 < len(fields); i++ {
			keyword := strings.ToLower(strings.Trim(fields[i], "*_`:-[]()"))
			switch keyword {
			case "close", "closes", "closed", "fix", "fixes", "fixed", "resolve", "resolves", "resolved":
				ref := strings.Trim(fields[i+1], "*_`.,;:[]()")
				if strings.EqualFold(ref, issueRef) {
					return true
				}
			}
		}
	}
	return false
}

func (s *TaskPullRequestService) recordPublishedCommitStat(ctx context.Context, task *models.Task, publishResult *GitHubPublishBranchResult, fallbackBaseRef, subject string) {
	if s == nil || s.taskCommitStatRepo == nil || task == nil || publishResult == nil || strings.TrimSpace(task.WorktreePath) == "" {
		return
	}
	commitSHA := strings.TrimSpace(publishResult.HeadSHA)
	baseRef := strings.TrimSpace(publishResult.ParentSHA)
	if baseRef == "" {
		baseRef = fallbackBaseRef
	}
	stat, err := collectPublishedBranchCommitStat(task.WorktreePath, baseRef, commitSHA, subject, "OpenVibely Bot", publishResult.CommitStats)
	if err != nil {
		applog.Infof("[task-commit-stats] error collecting published commit stat task=%s sha=%s: %v", task.ID, commitSHA, err)
		return
	}
	applyTaskCommitStatContext(ctx, stat, nil, task, nil)
	if err := s.taskCommitStatRepo.UpsertProducedCommitStat(ctx, stat); err != nil {
		applog.Infof("[task-commit-stats] error recording published commit stat task=%s sha=%s: %v", task.ID, commitSHA, err)
	}
}

func (s *TaskPullRequestService) buildCreatePullRequestRequest(ctx context.Context, project *models.Project, task *models.Task, opts OpenTaskPullRequestOptions, repoRef *GitHubRepoRef) GitHubCreatePullRequestRequest {
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = task.Title
	}
	if opts.closingIssueRef == "" {
		opts.closingIssueRef = taskIssueClosingRef(opts, project.RepoURL)
	}
	body := qualifyIssueClosingReferences(strings.TrimSpace(opts.Body), opts)
	if body == "" {
		summary := strings.TrimSpace(task.Title)
		if opts.IssueNumber != nil {
			summary = strings.TrimSpace(strings.TrimSuffix(summary, fmt.Sprintf("(#%d)", *opts.IssueNumber)))
		}
		body = "## Summary\n- " + summary
		if opts.closingIssueRef != "" {
			body += "\n\nCloses " + opts.closingIssueRef
		}
	}
	base := strings.TrimSpace(opts.Base)
	if base == "" {
		base = strings.TrimSpace(task.MergeTargetBranch)
	}
	if base == "" && s.github != nil && repoRef != nil {
		if defaultBranch, err := s.github.DefaultBranch(ctx, repoRef); err == nil {
			base = strings.TrimSpace(defaultBranch)
		}
	}
	if base == "" {
		base = GetDefaultBranch(project.RepoPath)
	}
	if base == "" {
		base = "main"
	}
	return GitHubCreatePullRequestRequest{
		Title: title,
		Body:  body,
		Head:  task.WorktreeBranch,
		Base:  base,
		Draft: opts.Draft,
	}
}

func mergeTaskPullRequestIssueMetadata(record *models.TaskPullRequest, opts OpenTaskPullRequestOptions) bool {
	if record == nil {
		return false
	}
	changed := false
	issueURL := strings.TrimSpace(opts.IssueURL)
	if opts.IssueNumber != nil && (record.IssueNumber == nil || *record.IssueNumber != *opts.IssueNumber) {
		issueNumber := *opts.IssueNumber
		record.IssueNumber = &issueNumber
		if issueURL == "" && record.IssueURL != "" {
			record.IssueURL = ""
		}
		changed = true
	}
	if issueURL != "" && record.IssueURL != issueURL {
		record.IssueURL = issueURL
		if opts.IssueNumber == nil && record.IssueNumber != nil {
			record.IssueNumber = nil
		}
		changed = true
	}
	return changed
}

// Target-aware lookup avoids adopting another PR from a similarly named fork
// branch or a PR against a different base branch.
func (s *TaskPullRequestService) findPullRequestForTarget(ctx context.Context, target, head *GitHubRepoRef, req GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
	var pr *GitHubPullRequest
	var err error
	if provider, ok := s.github.(pullRequestTargetFinder); ok {
		pr, err = provider.FindPullRequestForTarget(ctx, target, req.Head, head.FullName, req.Base)
	} else {
		pr, err = s.github.FindPullRequestByBranch(ctx, target, req.Head)
	}
	if pr != nil && pr.BaseRef != "" && req.Base != "" && pr.BaseRef != req.Base {
		return nil, err
	}
	return pr, err
}

func (s *TaskPullRequestService) validatePublicationRepository(ctx context.Context, project, head *GitHubRepoRef) error {
	provider, ok := s.github.(taskPublicationRepositoryProvider)
	if !ok {
		return fmt.Errorf("project repository differs from the linked pull request source")
	}
	return provider.ValidatePublicationRepository(ctx, project, head)
}
