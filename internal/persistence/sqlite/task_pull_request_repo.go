package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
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
		`SELECT id, task_id, pr_number, pr_url, pr_state, published_head_sha, reused_review_id, needs_republish, issue_number, issue_url, head_repo_url, base_branch, created_at, updated_at
			 FROM task_pull_requests WHERE task_id = ? AND `+taskResourcePredicate(ctx, "task_pull_requests.task_id", false), taskID)
}

func (r *TaskPullRequestRepo) GetByIssueNumber(ctx context.Context, issueNumber int) (*models.TaskPullRequest, error) {
	if issueNumber <= 0 {
		return nil, nil
	}
	return r.getOne(ctx,
		`SELECT id, task_id, pr_number, pr_url, pr_state, published_head_sha, reused_review_id, needs_republish, issue_number, issue_url, head_repo_url, base_branch, created_at, updated_at
			 FROM task_pull_requests WHERE issue_number = ? AND `+taskResourcePredicate(ctx, "task_pull_requests.task_id", false)+` ORDER BY updated_at DESC, created_at DESC LIMIT 1`, issueNumber)
}

func (r *TaskPullRequestRepo) ListOpenByProjectID(ctx context.Context, projectID string) ([]models.TaskPullRequest, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT pr.id, pr.task_id, pr.pr_number, pr.pr_url, pr.pr_state, pr.published_head_sha, pr.reused_review_id, pr.needs_republish, pr.issue_number, pr.issue_url, pr.head_repo_url, pr.base_branch, pr.created_at, pr.updated_at
			 FROM task_pull_requests pr
			 JOIN tasks t ON t.id = pr.task_id
			 WHERE t.project_id = ? AND lower(pr.pr_state) = 'open' AND `+workspaceChatPredicate(ctx, "t.project_id", "t.chat_owner_user_id")+`
			 ORDER BY pr.updated_at DESC, pr.created_at DESC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing task pull requests by project: %w", err)
	}
	defer rows.Close()

	var prs []models.TaskPullRequest
	for rows.Next() {
		var pr models.TaskPullRequest
		if err := rows.Scan(&pr.ID, &pr.TaskID, &pr.PRNumber, &pr.PRURL, &pr.PRState, &pr.PublishedHeadSHA, &pr.ReusedReviewID, &pr.NeedsRepublish, &pr.IssueNumber, &pr.IssueURL, &pr.HeadRepoURL, &pr.BaseBranch, &pr.CreatedAt, &pr.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scanning task pull request: %w", err)
		}
		prs = append(prs, pr)
	}
	return prs, rows.Err()
}

func (r *TaskPullRequestRepo) getOne(ctx context.Context, query string, args ...any) (*models.TaskPullRequest, error) {
	var pr models.TaskPullRequest
	err := r.db.QueryRowContext(ctx, query, args...).
		Scan(&pr.ID, &pr.TaskID, &pr.PRNumber, &pr.PRURL, &pr.PRState, &pr.PublishedHeadSHA, &pr.ReusedReviewID, &pr.NeedsRepublish, &pr.IssueNumber, &pr.IssueURL, &pr.HeadRepoURL, &pr.BaseBranch, &pr.CreatedAt, &pr.UpdatedAt)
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
		`INSERT INTO task_pull_requests (id, task_id, pr_number, pr_url, pr_state, published_head_sha, reused_review_id, needs_republish, issue_number, issue_url, head_repo_url, base_branch)
				 SELECT lower(hex(randomblob(16))), t.id, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
				 FROM tasks t WHERE t.id=? AND `+scopedChatTaskPredicate(ctx, "t.project_id", "t.chat_owner_user_id", true)+`
				 ON CONFLICT(task_id) DO UPDATE SET
					pr_number = excluded.pr_number,
					pr_url = excluded.pr_url,
					pr_state = excluded.pr_state,
					published_head_sha = excluded.published_head_sha,
					reused_review_id = excluded.reused_review_id,
					issue_number = excluded.issue_number,
					issue_url = excluded.issue_url,
 head_repo_url = CASE WHEN excluded.head_repo_url != '' THEN excluded.head_repo_url ELSE task_pull_requests.head_repo_url END,
 base_branch = CASE WHEN excluded.base_branch != '' THEN excluded.base_branch ELSE task_pull_requests.base_branch END,
					updated_at = datetime('now')
				 RETURNING id, created_at, updated_at, needs_republish`,
		pr.PRNumber, pr.PRURL, pr.PRState, pr.PublishedHeadSHA, pr.ReusedReviewID, pr.NeedsRepublish, pr.IssueNumber, pr.IssueURL, pr.HeadRepoURL, pr.BaseBranch, pr.TaskID).Scan(&pr.ID, &pr.CreatedAt, &pr.UpdatedAt, &pr.NeedsRepublish)
	if err == sql.ErrNoRows {
		return persistence.ErrProjectDenied
	}
	if err != nil {
		return err
	}
	r.notifyBoard(ctx, pr.TaskID)
	return nil
}

// A reopened PR has the same URL and number, but a new review key. Guard both
// the cached state and the refresh cursor in the write that updates them.
const currentPullRequestReviewSQL = ` AND EXISTS (SELECT 1 ` + automationPullRequestFromSQL + `
	WHERE pr.task_id = task_pull_requests.task_id AND workflow.resource_id = ? AND COALESCE(review.event_key, '') = ?)`

func (r *TaskPullRequestRepo) RefreshStateIfCurrent(ctx context.Context, automationID string, pull models.AutomationPullRequest, state, liveURL string) (bool, error) {
	result, err := execBoundSQLite(ctx, r.db, `UPDATE task_pull_requests
		SET pr_state = ?, pr_url = COALESCE(NULLIF(?, ''), pr_url), updated_at = datetime('now')
		WHERE task_id = ? AND pr_number = ? AND pr_url = ? AND `+taskResourcePredicate(ctx, "task_pull_requests.task_id", true)+currentPullRequestReviewSQL,
		state, liveURL, pull.TaskID, pull.PRNumber, pull.PRURL, automationID, pull.ResourceID, pull.ReviewKey)
	if err != nil {
		return false, fmt.Errorf("refreshing task pull request: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil || updated == 0 {
		return false, err
	}
	r.notifyBoard(ctx, pull.TaskID)
	return true, nil
}

func (r *TaskPullRequestRepo) notifyBoard(ctx context.Context, taskID string) {
	if r.broadcaster != nil {
		event := events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskBoardUpdated, TaskID: taskID}
		if err := r.db.QueryRowContext(ctx, `SELECT project_id, title, status, category FROM tasks WHERE id = ?`, taskID).Scan(&event.ProjectID, &event.TaskName, &event.Status, &event.Category); err == nil {
			r.broadcaster.Publish(event)
		}
	}
}

// Advance the refresh cursor without overwriting a different PR in View PR.
func (r *TaskPullRequestRepo) MarkAutomationRefreshed(ctx context.Context, automationID string, pull models.AutomationPullRequest) error {
	_, err := execBoundSQLite(ctx, r.db,
		`UPDATE task_pull_requests SET updated_at = datetime('now') WHERE task_id = ? AND `+taskResourcePredicate(ctx, "task_pull_requests.task_id", true)+currentPullRequestReviewSQL,
		pull.TaskID, automationID, pull.ResourceID, pull.ReviewKey)
	return err
}

func (r *TaskPullRequestRepo) SetNeedsRepublish(ctx context.Context, taskID string, needsRepublish bool) error {
	result, err := execBoundSQLite(ctx, r.db,
		`UPDATE task_pull_requests SET needs_republish = ? WHERE task_id = ? AND `+taskResourcePredicate(ctx, "task_pull_requests.task_id", true),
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

func (r *TaskPullRequestRepo) GetPendingHead(ctx context.Context, taskID, repoURL, branch string) (string, error) {
	var sha string
	err := r.db.QueryRowContext(ctx, `SELECT head_sha FROM pending_pr_heads WHERE task_id=? AND repo_url=? AND branch=? AND `+taskResourcePredicate(ctx, "pending_pr_heads.task_id", false), taskID, repoURL, branch).Scan(&sha)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return sha, err
}

func (r *TaskPullRequestRepo) SavePendingHead(ctx context.Context, taskID, repoURL, branch, sha string) error {
	result, err := execBoundSQLite(ctx, r.db, `INSERT INTO pending_pr_heads(task_id,repo_url,branch,head_sha)
 SELECT t.id,?,?,? FROM tasks t WHERE t.id=? AND `+scopedChatTaskPredicate(ctx, "t.project_id", "t.chat_owner_user_id", true)+`
 ON CONFLICT(task_id,repo_url,branch) DO UPDATE SET head_sha=excluded.head_sha`, repoURL, branch, sha, taskID)
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err == nil && updated == 0 {
		return persistence.ErrProjectDenied
	}
	return err
}
