package service

import (
	"context"
	"fmt"

	"github.com/openvibely/openvibely/internal/service/authz"
)

// Reads may take long enough for authorization to change. Recheck immediately
// before each mutation, including mutations reached through multi-call helpers.
// This cannot revoke a request already dispatched to GitHub.
type authorizedGitHubRuntimeProvider struct {
	GitHubIssueRuntimeProvider
	options githubIssueRuntimeOptions
}

func (p *authorizedGitHubRuntimeProvider) PublishBranch(ctx context.Context, repo *GitHubRepoRef, req GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
	ctx, err := authorizeGitHubRuntime(ctx, p.options, authz.Manage)
	if err != nil {
		return nil, err
	}
	return p.GitHubIssueRuntimeProvider.PublishBranch(ctx, repo, req)
}
func (p *authorizedGitHubRuntimeProvider) CreatePullRequest(ctx context.Context, repo *GitHubRepoRef, req GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
	ctx, err := authorizeGitHubRuntime(ctx, p.options, authz.Manage)
	if err != nil {
		return nil, err
	}
	return p.GitHubIssueRuntimeProvider.CreatePullRequest(ctx, repo, req)
}
func (p *authorizedGitHubRuntimeProvider) EnsureIssueLabels(ctx context.Context, repo *GitHubRepoRef, labels []string) error {
	ctx, err := authorizeGitHubRuntime(ctx, p.options, authz.Manage)
	if err != nil {
		return err
	}
	return p.GitHubIssueRuntimeProvider.EnsureIssueLabels(ctx, repo, labels)
}
func (p *authorizedGitHubRuntimeProvider) CreateIssue(ctx context.Context, repo *GitHubRepoRef, req GitHubCreateIssueRequest) (*GitHubIssue, error) {
	ctx, err := authorizeGitHubRuntime(ctx, p.options, authz.Manage)
	if err != nil {
		return nil, err
	}
	return p.GitHubIssueRuntimeProvider.CreateIssue(ctx, repo, req)
}
func (p *authorizedGitHubRuntimeProvider) CommentOnIssue(ctx context.Context, repo *GitHubRepoRef, number int, body string) error {
	ctx, err := authorizeGitHubRuntime(ctx, p.options, authz.Manage)
	if err != nil {
		return err
	}
	return p.GitHubIssueRuntimeProvider.CommentOnIssue(ctx, repo, number, body)
}
func (p *authorizedGitHubRuntimeProvider) AddLabelsToIssue(ctx context.Context, repo *GitHubRepoRef, number int, labels []string) error {
	ctx, err := authorizeGitHubRuntime(ctx, p.options, authz.Manage)
	if err != nil {
		return err
	}
	return p.GitHubIssueRuntimeProvider.AddLabelsToIssue(ctx, repo, number, labels)
}
func (p *authorizedGitHubRuntimeProvider) CloseIssue(ctx context.Context, repo *GitHubRepoRef, number int) error {
	ctx, err := authorizeGitHubRuntime(ctx, p.options, authz.Manage)
	if err != nil {
		return err
	}
	return p.GitHubIssueRuntimeProvider.CloseIssue(ctx, repo, number)
}

// Preserve optional provider capabilities; wrapping must neither hide supported
// operations nor advertise capabilities an embedded provider does not have.
func guardGitHubRuntimeProvider(opts githubIssueRuntimeOptions) GitHubIssueRuntimeProvider {
	base := &authorizedGitHubRuntimeProvider{GitHubIssueRuntimeProvider: opts.GitHub, options: opts}
	body, hasBody := opts.GitHub.(taskPullRequestBodyUpdater)
	branch, hasBranch := opts.GitHub.(taskPullRequestBranchReplacer)
	if hasBody && hasBranch {
		return struct {
			*authorizedGitHubRuntimeProvider
			taskPullRequestBodyUpdater
			githubRuntimeBranchReplacement
		}{base, authorizedGitHubBodyUpdater{body, opts}, authorizedGitHubBranchReplacer{branch, opts}}
	}
	if hasBody {
		return struct {
			*authorizedGitHubRuntimeProvider
			taskPullRequestBodyUpdater
		}{base, authorizedGitHubBodyUpdater{body, opts}}
	}
	if hasBranch {
		return struct {
			*authorizedGitHubRuntimeProvider
			githubRuntimeBranchReplacement
		}{base, authorizedGitHubBranchReplacer{branch, opts}}
	}
	return base
}

type githubRuntimeBranchReplacement interface {
	ReplaceBranchHead(context.Context, *GitHubRepoRef, GitHubReplaceBranchHeadRequest) (string, error)
}
type authorizedGitHubBodyUpdater struct {
	provider taskPullRequestBodyUpdater
	options  githubIssueRuntimeOptions
}

func (p authorizedGitHubBodyUpdater) UpdatePullRequestBody(ctx context.Context, repo *GitHubRepoRef, number int, body string) error {
	ctx, err := authorizeGitHubRuntime(ctx, p.options, authz.Manage)
	if err != nil {
		return err
	}
	return p.provider.UpdatePullRequestBody(ctx, repo, number, body)
}

type authorizedGitHubBranchReplacer struct {
	provider taskPullRequestBranchReplacer
	options  githubIssueRuntimeOptions
}

func (p authorizedGitHubBranchReplacer) ReplaceBranchHead(ctx context.Context, repo *GitHubRepoRef, req GitHubReplaceBranchHeadRequest) (string, error) {
	ctx, err := authorizeGitHubRuntime(ctx, p.options, authz.Manage)
	if err != nil {
		return "", err
	}
	return p.provider.ReplaceBranchHead(ctx, repo, req)
}

func (p *authorizedGitHubRuntimeProvider) PreparePublicationRepository(ctx context.Context, repo *GitHubRepoRef) (*GitHubRepoRef, error) {
	ctx, err := authorizeGitHubRuntime(ctx, p.options, authz.Manage)
	if err != nil {
		return nil, err
	}
	if provider, ok := p.GitHubIssueRuntimeProvider.(taskPublicationRepositoryProvider); ok {
		return provider.PreparePublicationRepository(ctx, repo)
	}
	return repo, nil
}
func (p *authorizedGitHubRuntimeProvider) ValidatePublicationRepository(ctx context.Context, repo, head *GitHubRepoRef) error {
	ctx, err := authorizeGitHubRuntime(ctx, p.options, authz.Manage)
	if err != nil {
		return err
	}
	if provider, ok := p.GitHubIssueRuntimeProvider.(taskPublicationRepositoryProvider); ok {
		return provider.ValidatePublicationRepository(ctx, repo, head)
	}
	return fmt.Errorf("GitHub integration cannot verify the publication fork")
}

// Forward read-only PR target checks through the runtime guard. Publication
// and PR mutations still go through the authorization checks above.
func (p *authorizedGitHubRuntimeProvider) RepositoryOptions(ctx context.Context, repo *GitHubRepoRef) (*GitHubRepositoryOptions, error) {
	if provider, ok := p.GitHubIssueRuntimeProvider.(pullRequestRepositoryReader); ok {
		return provider.RepositoryOptions(ctx, repo)
	}
	return nil, fmt.Errorf("GitHub integration cannot verify the upstream repository")
}

func (p *authorizedGitHubRuntimeProvider) ValidatePullRequestBase(ctx context.Context, repo *GitHubRepoRef, base string) error {
	if provider, ok := p.GitHubIssueRuntimeProvider.(pullRequestBaseValidator); ok {
		return provider.ValidatePullRequestBase(ctx, repo, base)
	}
	return fmt.Errorf("GitHub integration cannot verify the target branch")
}

func (p *authorizedGitHubRuntimeProvider) FindPullRequestForTarget(ctx context.Context, repo *GitHubRepoRef, head, headRepo, base string) (*GitHubPullRequest, error) {
	if provider, ok := p.GitHubIssueRuntimeProvider.(pullRequestTargetFinder); ok {
		return provider.FindPullRequestForTarget(ctx, repo, head, headRepo, base)
	}
	return p.FindPullRequestByBranch(ctx, repo, head)
}
