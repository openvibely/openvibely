package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
)

type TaskPullRequestRepo struct {
	db          *sql.DB
	broadcaster *events.Broadcaster
}

func NewTaskPullRequestRepo(db *sql.DB) *TaskPullRequestRepo {
	return &TaskPullRequestRepo{db: db}
}

func (r *TaskPullRequestRepo) SetBroadcaster(b *events.Broadcaster) { r.broadcaster = b }

func (r *TaskPullRequestRepo) GetByTaskID(ctx context.Context, taskID string) (*models.TaskPullRequest, error) {
	return r.getOne(ctx,
		`SELECT id, task_id, pr_number, pr_url, pr_state, published_head_sha, published_local_head_sha, pending_head_sha, pending_local_head_sha, needs_republish, issue_number, issue_url, head_repo_url, base_branch, created_at, updated_at
			 FROM task_pull_requests WHERE task_id = ?`, taskID)
}

func (r *TaskPullRequestRepo) GetByIssueNumber(ctx context.Context, issueNumber int) (*models.TaskPullRequest, error) {
	if issueNumber <= 0 {
		return nil, nil
	}
	return r.getOne(ctx,
		`SELECT id, task_id, pr_number, pr_url, pr_state, published_head_sha, published_local_head_sha, pending_head_sha, pending_local_head_sha, needs_republish, issue_number, issue_url, head_repo_url, base_branch, created_at, updated_at
			 FROM task_pull_requests WHERE issue_number = ? ORDER BY updated_at DESC, created_at DESC LIMIT 1`, issueNumber)
}

func (r *TaskPullRequestRepo) ListOpenByProjectID(ctx context.Context, projectID string) ([]models.TaskPullRequest, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT pr.id, pr.task_id, pr.pr_number, pr.pr_url, pr.pr_state, pr.published_head_sha, pr.published_local_head_sha, pr.pending_head_sha, pr.pending_local_head_sha, pr.needs_republish, pr.issue_number, pr.issue_url, pr.head_repo_url, pr.base_branch, pr.created_at, pr.updated_at
			 FROM task_pull_requests pr
			 JOIN tasks t ON t.id = pr.task_id
			 WHERE t.project_id = ? AND lower(pr.pr_state) = 'open'
			 ORDER BY pr.updated_at DESC, pr.created_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing task pull requests by project: %w", err)
	}
	defer rows.Close()

	var prs []models.TaskPullRequest
	for rows.Next() {
		var pr models.TaskPullRequest
		if err := rows.Scan(&pr.ID, &pr.TaskID, &pr.PRNumber, &pr.PRURL, &pr.PRState, &pr.PublishedHeadSHA, &pr.PublishedLocalHeadSHA, &pr.PendingHeadSHA, &pr.PendingLocalHeadSHA, &pr.NeedsRepublish, &pr.IssueNumber, &pr.IssueURL, &pr.HeadRepoURL, &pr.BaseBranch, &pr.CreatedAt, &pr.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scanning task pull request: %w", err)
		}
		prs = append(prs, pr)
	}
	return prs, rows.Err()
}

func (r *TaskPullRequestRepo) getOne(ctx context.Context, query string, args ...any) (*models.TaskPullRequest, error) {
	var pr models.TaskPullRequest
	err := r.db.QueryRowContext(ctx, query, args...).
		Scan(&pr.ID, &pr.TaskID, &pr.PRNumber, &pr.PRURL, &pr.PRState, &pr.PublishedHeadSHA, &pr.PublishedLocalHeadSHA, &pr.PendingHeadSHA, &pr.PendingLocalHeadSHA, &pr.NeedsRepublish, &pr.IssueNumber, &pr.IssueURL, &pr.HeadRepoURL, &pr.BaseBranch, &pr.CreatedAt, &pr.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting task pull request: %w", err)
	}
	return &pr, nil
}

func (r *TaskPullRequestRepo) Upsert(ctx context.Context, pr *models.TaskPullRequest) error {
	if pr == nil {
		return fmt.Errorf("task pull request is nil")
	}
	err := queryRowBoundSQLite(ctx, r.db,
		`INSERT INTO task_pull_requests (id, task_id, pr_number, pr_url, pr_state, published_head_sha, published_local_head_sha, pending_head_sha, pending_local_head_sha, needs_republish, issue_number, issue_url, head_repo_url, base_branch)
				 VALUES (lower(hex(randomblob(16))), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				 ON CONFLICT(task_id) DO UPDATE SET
					pr_number = excluded.pr_number,
					pr_url = excluded.pr_url,
					pr_state = excluded.pr_state,
					published_head_sha = excluded.published_head_sha,
					published_local_head_sha = excluded.published_local_head_sha,
					pending_head_sha = excluded.pending_head_sha,
					pending_local_head_sha = excluded.pending_local_head_sha,
					issue_number = excluded.issue_number,
					issue_url = excluded.issue_url,
 head_repo_url = CASE WHEN excluded.head_repo_url != '' THEN excluded.head_repo_url ELSE task_pull_requests.head_repo_url END,
 base_branch = CASE WHEN excluded.base_branch != '' THEN excluded.base_branch ELSE task_pull_requests.base_branch END,
					updated_at = datetime('now')
				 RETURNING id, created_at, updated_at, needs_republish`,
		pr.TaskID, pr.PRNumber, pr.PRURL, pr.PRState, pr.PublishedHeadSHA, pr.PublishedLocalHeadSHA, pr.PendingHeadSHA, pr.PendingLocalHeadSHA, pr.NeedsRepublish, pr.IssueNumber, pr.IssueURL, pr.HeadRepoURL, pr.BaseBranch).Scan(&pr.ID, &pr.CreatedAt, &pr.UpdatedAt, &pr.NeedsRepublish)
	if err != nil {
		return err
	}
	r.publishChange(ctx, pr.TaskID)
	return nil
}

// UpdateRemoteState preserves publication data even if a push finished during the GitHub lookup.
func (r *TaskPullRequestRepo) UpdateRemoteState(ctx context.Context, taskID string, number int, previousURL, state, url string) error {
	result, err := execBoundSQLite(ctx, r.db, `UPDATE task_pull_requests
		 SET pr_state = ?, pr_url = ?, updated_at = datetime('now')
		 WHERE task_id = ? AND pr_number = ? AND pr_url = ?`, state, url, taskID, number, previousURL)
	if err != nil {
		return fmt.Errorf("refreshing task pull request: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated == 0 {
		return fmt.Errorf("linked pull request changed during refresh for task %s", taskID)
	}
	r.publishChange(ctx, taskID)
	return nil
}

func (r *TaskPullRequestRepo) publishChange(ctx context.Context, taskID string) {
	if r.broadcaster != nil {
		event := events.TaskEvent{Type: events.TaskBoardUpdated, TaskID: taskID, PullRequestChanged: true}
		if err := r.db.QueryRowContext(ctx, `SELECT project_id, title, status, category FROM tasks WHERE id = ?`, taskID).Scan(&event.ProjectID, &event.TaskName, &event.Status, &event.Category); err == nil {
			r.broadcaster.Publish(event)
		}
	}
}

func (r *TaskPullRequestRepo) SetNeedsRepublish(ctx context.Context, taskID string, needsRepublish bool) error {
	result, err := execBoundSQLite(ctx, r.db,
		`UPDATE task_pull_requests SET needs_republish = ? WHERE task_id = ?`,
		needsRepublish, taskID)
	if err != nil {
		return fmt.Errorf("updating task pull request publication requirement: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking task pull request publication update: %w", err)
	}
	if updated == 0 {
		return fmt.Errorf("task pull request not found for task %s", taskID)
	}
	return nil
}
