-- +goose Up
-- First publication already clears pending pushes on INSERT. A replacement
-- or follow-up confirms its push by updating the existing PR record.
-- +goose StatementBegin
CREATE TRIGGER confirm_pending_pr_head AFTER UPDATE OF published_head_sha ON task_pull_requests
BEGIN
    DELETE FROM pending_pr_heads
    WHERE task_id = NEW.task_id AND repo_url = NEW.head_repo_url AND head_sha = NEW.published_head_sha;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER confirm_pending_pr_head;
