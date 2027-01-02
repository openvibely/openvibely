-- +goose Up
ALTER TABLE execution_run_identities ADD COLUMN manual_web_followup INTEGER NOT NULL DEFAULT 0;
-- NULL identifies legacy mail with no trustworthy author. An empty string is
-- reserved for messages admitted by an explicit internal maintenance context.
ALTER TABLE task_mailbox ADD COLUMN actor_user_id TEXT;
-- Keep the actor who requested conversion separate from message authorship.
ALTER TABLE thread_inputs ADD COLUMN steering_actor_id TEXT;

-- Keep identities after mail acknowledgement and after provider recovery.
-- User deletion must revoke authority, never erase the evidence of steering.
CREATE TABLE execution_steering_participants (
    execution_id TEXT NOT NULL REFERENCES executions(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL,
    PRIMARY KEY(execution_id,user_id)
);
-- A blank participant marks already delivered legacy input of unknown origin.
INSERT OR IGNORE INTO execution_steering_participants(execution_id,user_id)
SELECT run_execution_id,author_user_id FROM thread_inputs i
WHERE input_mode='steering' AND run_execution_id IS NOT NULL
 AND (input_status='applied' OR EXISTS(SELECT 1 FROM thread_input_provider_steering WHERE thread_input_id=i.id));

-- +goose Down
DROP TABLE execution_steering_participants;
ALTER TABLE thread_inputs DROP COLUMN steering_actor_id;
ALTER TABLE task_mailbox DROP COLUMN actor_user_id;
ALTER TABLE execution_run_identities DROP COLUMN manual_web_followup;
