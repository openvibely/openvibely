package models

import "time"

type TaskPullRequest struct {
	HeadRepoURL string `json:"head_repo_url"`
	BaseBranch  string `json:"base_branch"`
	ID          string `json:"id"`
	TaskID      string `json:"task_id"`
	PRNumber    int    `json:"pr_number"`
	PRURL       string `json:"pr_url"`
	PRState     string `json:"pr_state"`
	// Pending heads identify a manual update until its remote outcome is confirmed.
	PendingHeadSHA        string    `json:"pending_head_sha,omitempty"`
	PendingLocalHeadSHA   string    `json:"pending_local_head_sha,omitempty"`
	PublishedLocalHeadSHA string    `json:"published_local_head_sha"`
	PublishedHeadSHA      string    `json:"published_head_sha"`
	NeedsRepublish        bool      `json:"needs_republish"`
	IssueNumber           *int      `json:"issue_number,omitempty"`
	IssueURL              string    `json:"issue_url"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}
