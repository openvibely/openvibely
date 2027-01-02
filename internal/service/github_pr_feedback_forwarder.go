package service

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type GitHubPRFeedbackProvider interface {
	GetAuthenticatedUserForRepo(ctx context.Context, repo *GitHubRepoRef) (*GitHubAuthenticatedUser, error)
	ListPullRequestFeedback(ctx context.Context, repo *GitHubRepoRef, prNumber int) ([]GitHubPullRequestFeedback, error)
}

type GitHubPRFeedbackForwarder struct {
	github       GitHubPRFeedbackProvider
	prRepo       persistence.TaskPullRequestStore
	feedbackRepo persistence.GitHubPRFeedbackStore
	authRepo     persistence.GitHubAuthStore
	authorize    func(context.Context) error
}

type GitHubPRFeedbackForwardResult struct {
	OK                  bool                              `json:"ok"`
	ScannedPullRequests int                               `json:"scanned_pull_requests"`
	Forwarded           []GitHubPRFeedbackForwardedResult `json:"forwarded"`
	SkippedUnauthorized int                               `json:"skipped_unauthorized"`
	SkippedSelfOrBot    int                               `json:"skipped_self_or_bot"`
	SkippedDuplicate    int                               `json:"skipped_duplicate"`
	SkippedEmpty        int                               `json:"skipped_empty"`
}

type GitHubPRFeedbackForwardedResult struct {
	TaskID            string `json:"task_id"`
	PullRequestNumber int    `json:"pull_request_number"`
	FeedbackKind      string `json:"feedback_kind"`
	GitHubID          string `json:"github_id"`
	AuthorLogin       string `json:"author_login"`
	QueuedMessageID   string `json:"queued_message_id"`
	URL               string `json:"url"`
}

func NewGitHubPRFeedbackForwarder(github GitHubPRFeedbackProvider, prRepo persistence.TaskPullRequestStore, feedbackRepo persistence.GitHubPRFeedbackStore, authRepo persistence.GitHubAuthStore) *GitHubPRFeedbackForwarder {
	return &GitHubPRFeedbackForwarder{github: github, prRepo: prRepo, feedbackRepo: feedbackRepo, authRepo: authRepo}
}

func (f *GitHubPRFeedbackForwarder) ForwardAuthorizedFeedback(ctx context.Context, projectID string, repo *GitHubRepoRef) (*GitHubPRFeedbackForwardResult, error) {
	return f.forwardAuthorizedFeedback(ctx, projectID, repo, make(map[string]bool))
}

// forwardAuthorizedFeedback accepts a nil decision map only so performance
// coverage can measure the pre-cache behavior against the public cached path.
func (f *GitHubPRFeedbackForwarder) forwardAuthorizedFeedback(ctx context.Context, projectID string, repo *GitHubRepoRef, authorizationDecisions map[string]bool) (*GitHubPRFeedbackForwardResult, error) {
	if f == nil || f.github == nil {
		return nil, fmt.Errorf("github feedback provider unavailable")
	}
	if f.prRepo == nil || f.feedbackRepo == nil || f.authRepo == nil {
		return nil, fmt.Errorf("github pr feedback forwarding dependencies unavailable")
	}
	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, fmt.Errorf("project id is required")
	}
	if f.authorize != nil {
		if err := f.authorize(ctx); err != nil {
			return nil, err
		}
	}
	authenticatedUser, err := f.github.GetAuthenticatedUserForRepo(ctx, repo)
	if err != nil {
		return nil, err
	}
	selfLogin := ""
	if authenticatedUser != nil {
		selfLogin = persistence.NormalizeGitHubLogin(authenticatedUser.Login)
	}
	prs, err := f.prRepo.ListOpenByProjectID(ctx, projectID)
	if err != nil {
		return nil, err
	}
	result := &GitHubPRFeedbackForwardResult{OK: true, ScannedPullRequests: len(prs)}
	for _, pr := range prs {
		if pr.PRNumber <= 0 || strings.TrimSpace(pr.TaskID) == "" || strings.TrimSpace(pr.ID) == "" {
			continue
		}
		prRepo, err := parsePersistedGitHubPullRequestURL(pr.PRURL, pr.PRNumber, repo)
		if err != nil {
			continue
		}
		if f.authorize != nil {
			if err := f.authorize(ctx); err != nil {
				return nil, err
			}
		}
		items, err := f.github.ListPullRequestFeedback(ctx, prRepo, pr.PRNumber)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if strings.TrimSpace(item.ID) == "" || strings.TrimSpace(item.Kind) == "" {
				continue
			}
			if strings.TrimSpace(item.Body) == "" && strings.TrimSpace(item.State) == "" {
				result.SkippedEmpty++
				continue
			}
			author := persistence.NormalizeGitHubLogin(item.AuthorLogin)
			if author == "" {
				result.SkippedUnauthorized++
				continue
			}
			if isGitHubPRFeedbackSelfOrBot(author, item.AuthorType, selfLogin) {
				result.SkippedSelfOrBot++
				continue
			}
			authorized, known := authorizationDecisions[author]
			if !known {
				authorized, err = f.authRepo.IsProjectActorAuthorized(ctx, projectID, author)
				if err != nil {
					return nil, err
				}
				if authorizationDecisions != nil {
					authorizationDecisions[author] = authorized
				}
			}
			if !authorized {
				result.SkippedUnauthorized++
				continue
			}
			already, err := f.feedbackRepo.AlreadyForwarded(ctx, prRepo.FullName, pr.PRNumber, item.Kind, item.ID)
			if err != nil {
				return nil, err
			}
			if already {
				result.SkippedDuplicate++
				continue
			}
			queued := &models.ThreadInput{
				Scope:       models.ThreadInputScopeTask,
				ProjectID:   projectID,
				TaskID:      pr.TaskID,
				Content:     formatGitHubPRFeedbackForTask(pr.PRNumber, item),
				Source:      models.TaskOriginSystemAgent,
				OriginAgent: "github-dev-inbox",
			}
			createdAt := item.CreatedAt
			if createdAt.IsZero() {
				createdAt = time.Now().UTC()
			}
			host, err := githubRepositoryWebHost(prRepo)
			if err != nil {
				return nil, err
			}
			// An unmapped sender may be eligible for issue scans. Skip their
			// feedback without blocking mapped reviewers later in the batch.
			// The queue transaction rechecks the binding before admission.
			source, _ := models.GitHubFeedbackExecutionFromContext(ctx)
			requireIdentity := source.RequireIdentity || models.RequiredReviewerIdentity(ctx)
			if requireIdentity {
				if _, err := f.authRepo.ResolveReviewerIdentity(ctx, projectID, host, item.AuthorUserID, author); errors.Is(err, persistence.ErrProjectDenied) {
					result.SkippedUnauthorized++
					continue
				} else if err != nil {
					return nil, err
				}
			}
			feedbackRecord := &models.GitHubPRFeedbackForwarded{
				AuthorUserID:      item.AuthorUserID,
				ProviderHost:      host,
				TaskPullRequestID: pr.ID,
				TaskID:            pr.TaskID,
				RepoFullName:      prRepo.FullName,
				PRNumber:          pr.PRNumber,
				FeedbackKind:      item.Kind,
				GitHubID:          item.ID,
				GitHubNodeID:      item.NodeID,
				AuthorLogin:       author,
				HTMLURL:           item.URL,
				Body:              item.Body,
				CreatedAt:         createdAt,
			}
			// Revalidate the saved execution after provider reads and immediately
			// before each durable handoff; a previous item's check is insufficient.
			if f.authorize != nil {
				if err := f.authorize(ctx); err != nil {
					return nil, err
				}
			}
			recorded, err := f.feedbackRepo.RecordForwardedAndQueue(ctx, feedbackRecord, queued)
			// Without a reviewer precheck the queue is the first place we compare
			// the saved ID. A mismatch after a successful precheck still aborts.
			if !requireIdentity && errors.Is(err, persistence.ErrGitHubReviewerMismatch) {
				result.SkippedUnauthorized++
				continue
			}
			if err != nil {
				return nil, err
			}
			if !recorded {
				result.SkippedDuplicate++
				continue
			}
			result.Forwarded = append(result.Forwarded, GitHubPRFeedbackForwardedResult{
				TaskID:            pr.TaskID,
				PullRequestNumber: pr.PRNumber,
				FeedbackKind:      item.Kind,
				GitHubID:          item.ID,
				AuthorLogin:       author,
				QueuedMessageID:   queued.ID,
				URL:               item.URL,
			})
		}
	}
	return result, nil
}

func parsePersistedGitHubPullRequestURL(raw string, expectedPRNumber int, selectedRepo *GitHubRepoRef) (*GitHubRepoRef, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid pull request URL")
	}
	selectedHost, err := githubRepositoryWebHost(selectedRepo)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(parsed.Scheme, "https") || !strings.EqualFold(parsed.Host, selectedHost) || parsed.User != nil || parsed.RawPath != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("unsupported pull request URL")
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 4 || !strings.EqualFold(parts[2], "pull") {
		return nil, fmt.Errorf("invalid pull request URL")
	}
	prNumber, err := strconv.Atoi(parts[3])
	if err != nil || prNumber <= 0 || prNumber != expectedPRNumber {
		return nil, fmt.Errorf("pull request URL number does not match persisted number")
	}
	owner := strings.ToLower(strings.TrimSpace(parts[0]))
	repo := strings.ToLower(strings.TrimSpace(parts[1]))
	for _, segment := range []string{owner, repo} {
		if segment == "" || segment == "." || segment == ".." {
			return nil, fmt.Errorf("invalid pull request repository")
		}
		for _, char := range segment {
			if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '-' && char != '_' && char != '.' {
				return nil, fmt.Errorf("invalid pull request repository")
			}
		}
	}
	webBaseURL := "https://" + selectedHost
	return &GitHubRepoRef{
		Owner:        owner,
		Name:         repo,
		FullName:     owner + "/" + repo,
		CloneURL:     fmt.Sprintf("%s/%s/%s.git", webBaseURL, owner, repo),
		HTMLURL:      fmt.Sprintf("%s/%s/%s", webBaseURL, owner, repo),
		ProjectID:    selectedRepo.ProjectID,
		ConnectionID: selectedRepo.ConnectionID,
		APIBaseURL:   strings.TrimSpace(selectedRepo.APIBaseURL),
	}, nil
}

func githubRepositoryWebHost(repo *GitHubRepoRef) (string, error) {
	if repo == nil {
		return "", fmt.Errorf("repository reference is required")
	}
	for _, raw := range []string{repo.HTMLURL, repo.CloneURL} {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		parsed, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Host == "" || parsed.User != nil {
			return "", fmt.Errorf("repository URL has no valid HTTPS host")
		}
		return parsed.Host, nil
	}
	if strings.TrimSpace(repo.APIBaseURL) != "" {
		parsed, err := url.Parse(strings.TrimSpace(repo.APIBaseURL))
		if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Host == "" || parsed.User != nil {
			return "", fmt.Errorf("GitHub API endpoint has no valid HTTPS host")
		}
		return parsed.Host, nil
	}
	return "github.com", nil
}

func isGitHubPRFeedbackSelfOrBot(authorLogin, authorType, selfLogin string) bool {
	authorLogin = persistence.NormalizeGitHubLogin(authorLogin)
	selfLogin = persistence.NormalizeGitHubLogin(selfLogin)
	if authorLogin != "" && selfLogin != "" && authorLogin == selfLogin {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(authorType), "Bot")
}

func formatGitHubPRFeedbackForTask(prNumber int, item GitHubPullRequestFeedback) string {
	kind := strings.ReplaceAll(strings.TrimSpace(item.Kind), "_", " ")
	if kind == "" {
		kind = "feedback"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "GitHub PR #%d received authorized %s feedback from @%s.\n", prNumber, kind, persistence.NormalizeGitHubLogin(item.AuthorLogin))
	if strings.TrimSpace(item.State) != "" {
		fmt.Fprintf(&b, "Review state: %s\n", strings.TrimSpace(item.State))
	}
	if strings.TrimSpace(item.Path) != "" {
		fmt.Fprintf(&b, "File: %s", strings.TrimSpace(item.Path))
		if item.Line > 0 {
			fmt.Fprintf(&b, ":%d", item.Line)
		}
		b.WriteString("\n")
	}
	if strings.TrimSpace(item.URL) != "" {
		fmt.Fprintf(&b, "GitHub URL: %s\n", strings.TrimSpace(item.URL))
	}
	body := strings.TrimSpace(item.Body)
	if body != "" {
		b.WriteString("\nFeedback:\n")
		b.WriteString(body)
		b.WriteString("\n")
	}
	b.WriteString("\nPlease address this GitHub PR feedback in the task worktree, then update or reuse the PR when ready.")
	return strings.TrimSpace(b.String())
}
