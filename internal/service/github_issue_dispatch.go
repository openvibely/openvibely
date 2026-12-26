package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/persistence"
)

// Only cross the duplicate-protection boundary after authorization. From this
// point a failed request may have reached GitHub and must not be retried.
func markIssueDispatch(ctx context.Context) error {
	d := persistence.IssueDispatch(ctx)
	if d == nil || d.Dispatched {
		return nil
	}
	if err := d.Store.MarkGitHubIssueDedupDispatched(ctx, d.Project, d.Repository, d.Fingerprint, d.Claim.OwnerToken); err != nil {
		return err
	}
	d.Dispatched = true
	return nil
}

func releaseIssueDispatch(ctx context.Context, d *persistence.GitHubIssueDispatch) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), automationGitHubIssueDedupPersistenceTimeout)
	defer cancel()
	return d.Store.ReleaseGitHubIssueDedupLease(ctx, d.Project, d.Repository, d.Fingerprint, d.Claim.OwnerToken)
}

func (r *ChannelMessageRouter) SetIssueAutomations(store persistence.AutomationStore) {
	r.issueStore = store
}

func (r *ChannelMessageRouter) sendReviewedIssue(ctx context.Context, review persistence.ReviewedAction) (channel.Result, error) {
	blocked := channel.Result{Blocked: true}
	o := review.Origin
	var req GitHubCreateIssueRequest
	_, repo, ok := strings.Cut(review.Target, "/")
	if r.issueStore == nil || o.Provider != "github" || review.Operation != "create_issue" || !ok || json.Unmarshal([]byte(review.Body), &req) != nil || req.Title == "" {
		return blocked, channel.ErrUnavailable
	}
	ctx = withChannelActor(ctx, o.Principal)
	d := &persistence.GitHubIssueDispatch{Store: r.issueStore, Project: o.Project, Repository: repo, Fingerprint: githubIssueDedupFingerprint(req.Title), ReviewedIssue: *review.Issue}
	claim, err := d.Store.AcquireGitHubIssueDedupLease(ctx, o.Project, repo, d.Fingerprint, d.Claim.OwnerToken, d.Claim.Source, time.Now().UTC(), automationGitHubIssueDedupLeaseDuration)
	if err != nil {
		return blocked, err
	}
	if claim.IssueNumber != 0 {
		return blocked, channel.ErrConflict
	}
	ctx = persistence.WithIssueDispatch(ctx, d)
	result := r.sendBound(ctx, review.Action, nil)
	if !d.Dispatched || d.ConfirmedUnsent {
		return blocked, releaseIssueDispatch(ctx, d)
	}
	if !result.OK {
		// Conflicting provider evidence must also appear as uncertain in Alerts.
		return channel.Result{}, nil
	}
	var issue GitHubIssue
	if json.Unmarshal(result.Data, &issue) != nil || issue.Number <= 0 {
		return channel.Result{}, persistence.ErrAutomationExternalReconciliation
	}
	d.Claim = claim
	return result, completeIssueDispatch(ctx, d, &issue, req.Title, req.Labels)
}

func completeIssueDispatch(ctx context.Context, d *persistence.GitHubIssueDispatch, issue *GitHubIssue, title string, requiredLabels []string) error {
	if missing := missingGitHubIssueLabels(requiredLabels, issue.Labels); len(missing) > 0 {
		return fmt.Errorf("%w: created GitHub issue #%d is missing required category labels: %s",
			persistence.ErrAutomationExternalReconciliation, issue.Number, strings.Join(missing, ", "))
	}

	persistenceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), automationGitHubIssueDedupPersistenceTimeout)
	completeErr := d.Store.CompleteGitHubIssueDedupLease(persistenceCtx, d.Project, d.Repository, d.Fingerprint, d.Claim.OwnerToken, issue.Number)
	cancel()
	if completeErr != nil {
		return fmt.Errorf("%w: recording created GitHub issue #%d locally: %v", persistence.ErrAutomationExternalReconciliation, issue.Number, completeErr)
	}
	d.Claim.IssueNumber = issue.Number
	opts := githubIssueRuntimeOptions{ProjectID: d.Project, AutomationRepo: d.Store, TaskCreatedVia: d.TaskCreatedVia}
	repo := &GitHubRepoRef{FullName: d.Repository}
	if _, projectionErr := repairAutomationGitHubIssueProjection(opts, repo, title, d.Claim); projectionErr != nil {
		return fmt.Errorf("%w: recording created GitHub issue #%d projection: %v", persistence.ErrAutomationExternalReconciliation, issue.Number, projectionErr)
	}
	return nil
}
