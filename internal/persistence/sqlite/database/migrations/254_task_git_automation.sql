-- +goose Up
ALTER TABLE tasks ADD COLUMN git_auto_action TEXT NOT NULL DEFAULT 'off' CHECK(git_auto_action IN ('off','merge','create_pr'));
ALTER TABLE tasks ADD COLUMN git_auto_trigger TEXT NOT NULL DEFAULT 'completion' CHECK(git_auto_trigger IN ('completion','goal_achieved'));
ALTER TABLE tasks ADD COLUMN git_auto_run TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN git_auto_error TEXT NOT NULL DEFAULT '';
UPDATE tasks SET git_auto_action='merge', git_auto_trigger=CASE WHEN auto_merge THEN 'completion' ELSE 'goal_achieved' END,
 auto_merge_on_goal_achieved=CASE WHEN auto_merge THEN 0 ELSE auto_merge_on_goal_achieved END WHERE auto_merge OR auto_merge_on_goal_achieved;

-- Legacy single-property writes still update the canonical selection.
-- +goose StatementBegin
CREATE TRIGGER legacy_merge_selection AFTER UPDATE OF auto_merge,auto_merge_on_goal_achieved ON tasks
WHEN (NEW.auto_merge != OLD.auto_merge OR NEW.auto_merge_on_goal_achieved != OLD.auto_merge_on_goal_achieved)
 AND NEW.git_auto_action=OLD.git_auto_action AND NEW.git_auto_trigger=OLD.git_auto_trigger
BEGIN
 UPDATE tasks SET git_auto_action=CASE WHEN NEW.auto_merge OR NEW.auto_merge_on_goal_achieved THEN 'merge' ELSE 'off' END,
 git_auto_trigger=CASE WHEN NEW.auto_merge OR NOT NEW.auto_merge_on_goal_achieved THEN 'completion' ELSE 'goal_achieved' END WHERE id=NEW.id;
END;
-- +goose StatementEnd

-- An execution is queued only by successful finalization. Ordinary status
-- edits may invalidate an intent, but can never create one.
-- +goose StatementBegin
CREATE TRIGGER task_pr_completion AFTER UPDATE OF status ON tasks WHEN NEW.status!='completed' AND NEW.git_auto_run!=''
BEGIN
 UPDATE tasks SET git_auto_run='',git_auto_error='' WHERE id=NEW.id;
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER task_pr_goal_reset AFTER UPDATE OF goal_id,status ON task_goals WHEN OLD.goal_id!=NEW.goal_id OR NEW.status='cleared'
BEGIN
 UPDATE tasks SET git_auto_run='',git_auto_error='' WHERE id=NEW.task_id AND git_auto_trigger='goal_achieved';
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER task_pr_invalidate AFTER UPDATE OF git_auto_action,git_auto_trigger,merge_target_branch,worktree_branch,worktree_path,project_id ON tasks
WHEN NEW.git_auto_action!=OLD.git_auto_action OR NEW.git_auto_trigger!=OLD.git_auto_trigger OR NEW.merge_target_branch!=OLD.merge_target_branch
 OR NEW.worktree_branch!=OLD.worktree_branch OR NEW.worktree_path!=OLD.worktree_path OR NEW.project_id!=OLD.project_id
BEGIN
 UPDATE tasks SET git_auto_run='',git_auto_error='' WHERE id=NEW.id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER task_pr_invalidate;
DROP TRIGGER task_pr_goal_reset;
DROP TRIGGER task_pr_completion;
DROP TRIGGER legacy_merge_selection;
ALTER TABLE tasks DROP COLUMN git_auto_error;
ALTER TABLE tasks DROP COLUMN git_auto_run;
ALTER TABLE tasks DROP COLUMN git_auto_trigger;
ALTER TABLE tasks DROP COLUMN git_auto_action;
