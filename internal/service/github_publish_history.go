package service

import (
	"context"
	"fmt"
	"github.com/openvibely/openvibely/pkg/gitidentity"
	"strings"
)

// publishTaskHistory publishes the task's commits to its source repository.
// Neither the task's local base nor the PR's target branch needs to exist there.
// The caller holds the repository mutation lock throughout preparation and push.
func (s *GitHubService) publishTaskHistory(ctx context.Context, repo *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	dir, branch := strings.TrimSpace(req.WorktreePath), strings.TrimSpace(req.Branch)
	if dir == "" || branch == "" {
		return nil, fmt.Errorf("task worktree path and branch are required")
	}
	if _, err := s.runGit(ctx, dir, nil, "check-ref-format", "refs/heads/"+branch); err != nil {
		return nil, fmt.Errorf("invalid task branch: %w", err)
	}
	current, err := s.runGit(ctx, dir, nil, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || strings.TrimSpace(string(current)) != branch {
		return nil, fmt.Errorf("worktree must be checked out on task branch %q", branch)
	}
	status, err := s.runGit(ctx, dir, nil, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return nil, fmt.Errorf("checking task changes: %w", err)
	}
	created := strings.TrimSpace(string(status)) != ""
	if req.AllowSnapshot {
		// Manual same-repository publication leaves edits uncommitted. Older
		// API-created heads may have no fast-forward path to the local commits.
		legacy := false
		if !created && req.ExpectedHeadSHA != "" && isGitHubCommitSHA(req.ExpectedHeadSHA) {
			_, err := s.runGit(ctx, dir, nil, "merge-base", "--is-ancestor", req.ExpectedHeadSHA, "HEAD")
			legacy = err != nil
		}
		if created || legacy {
			req.PreserveLocalHistory = false
			return s.publishBranchSnapshot(ctx, repo, req)
		}
	}
	// Use the canonical source URL, not a locally configured push remote.
	remote := strings.TrimRight(repo.HTMLURL, "/") + ".git"
	if strings.TrimSpace(repo.HTMLURL) == "" {
		return nil, fmt.Errorf("source repository URL is required")
	}
	var response *GitHubPublishBranchResult
	if managed, err := s.managedOperation(ctx, repo, "publish_pr", "PublishBranch", req, &response); managed {
		return response, err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return nil, publishStepError("authenticate with GitHub to publish branch", branch, err)
	}
	if req.RequireNewBranch || req.ExpectedHeadSHA != "" {
		remoteHead, err := s.githubBranchCommitSHA(ctx, token, repo, branch)
		if err != nil && !isGitHubRefMissingError(err) {
			return nil, publishStepError("look up task branch", branch, fmt.Errorf("checking remote task branch: %w", err))
		}
		if req.AllowMissingBranch && remoteHead == "" {
			req.RequireNewBranch = true
			req.ExpectedHeadSHA = ""
		}
		if req.RequireNewBranch && remoteHead != "" {
			return nil, errRemoteBranchExists
		}
		if !strings.EqualFold(remoteHead, req.ExpectedHeadSHA) {
			return nil, errRemotePRChanged
		}
	}
	previous, err := s.runGit(ctx, dir, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, fmt.Errorf("resolving task HEAD: %w", err)
	}
	if created {
		if strings.TrimSpace(req.CommitMessage) == "" {
			return nil, fmt.Errorf("commit message is required")
		}
		if _, err := s.runGit(ctx, dir, nil, "add", "-A"); err != nil {
			return nil, fmt.Errorf("staging task changes: %w", err)
		}
		name, email := strings.TrimSpace(req.CommitterName), strings.TrimSpace(req.CommitterEmail)
		gitCtx := s.GitContext(ctx)
		if gitidentity.Configured(gitCtx) {
			if err := gitidentity.RequireCommit(gitCtx); err != nil {
				return nil, err
			}
			identity, err := gitidentity.Resolve(gitCtx)
			if err != nil {
				return nil, err
			}
			if identity.Name != "" {
				name = identity.Name
			}
			if identity.Email != "" {
				email = identity.Email
			}
		}
		if name == "" {
			name = "OpenVibely Bot"
		}
		if email == "" {
			email = "bot@openvibely.ai"
		}
		if _, err := s.runGit(ctx, dir, nil, "-c", "user.name="+name, "-c", "user.email="+email, "commit", "-m", req.CommitMessage); err != nil {
			return nil, fmt.Errorf("committing task changes: %w", err)
		}
	}
	head, err := s.runGit(ctx, dir, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, fmt.Errorf("resolving publication HEAD: %w", err)
	}
	sha := strings.TrimSpace(string(head))
	if !isGitHubCommitSHA(sha) {
		return nil, fmt.Errorf("task HEAD is not a GitHub commit SHA")
	}
	ref := "refs/heads/" + branch
	args := []string{"push", "--no-follow-tags"}
	if req.RequireNewBranch {
		// An empty expected value requires the ref to be absent. Even a
		// fast-forward is rejected if the branch appeared after our check.
		args = append(args, "--porcelain", "--force-with-lease="+ref+":")
	}
	out, err := s.runGit(ctx, dir, gitHubTokenEnvForURL(token, remote), append(args, remote, sha+":"+ref)...)
	if req.RequireNewBranch {
		for _, line := range strings.Split(string(out), "\n") {
			// Git reports an identical existing head as up to date (success).
			if strings.HasPrefix(line, "=\t") || strings.HasPrefix(line, "!\t") && strings.Contains(line, "(stale info)") {
				return nil, errRemoteBranchExists
			}
		}
	}
	if err != nil {
		return nil, publishStepError("push commit history for branch", branch, fmt.Errorf("publishing task history failed (remote history must fast-forward): %w", err))
	}
	result := &GitHubPublishBranchResult{HeadSHA: sha, CreatedCommit: created}
	if created {
		result.ParentSHA = strings.TrimSpace(string(previous))
	}
	return result, nil
}
