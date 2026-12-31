package models

import "time"

type TaskPullRequest struct {
	HeadRepoURL      string    `json:"head_repo_url"`
	BaseBranch       string    `json:"base_branch"`
	ID               string    `json:"id"`
	TaskID           string    `json:"task_id"`
	PRNumber         int       `json:"pr_number"`
	PRURL            string    `json:"pr_url"`
	PRState          string    `json:"pr_state"`
	PublishedHeadSHA string    `json:"published_head_sha"`
	ReusedReviewID   string    `json:"reused_review_id,omitempty"` // Workflow PR for this commit when Auto-PR reused a different PR than View PR.
	NeedsRepublish   bool      `json:"needs_republish"`
	IssueNumber      *int      `json:"issue_number,omitempty"`
	IssueURL         string    `json:"issue_url"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}
