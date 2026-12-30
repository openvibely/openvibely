-- +goose Up
-- NULL marks feedback queued before the original GitHub identity was recorded.
-- Never infer an old author's identity from today's sender list.
ALTER TABLE github_reviewer_input_provenance ADD COLUMN host TEXT NOT NULL DEFAULT '';
ALTER TABLE github_reviewer_input_provenance ADD COLUMN external_user_id INTEGER;

-- One execution can receive multiple instructions under the same login.
ALTER TABLE github_reviewer_execution_provenance RENAME TO old_github_reviewer_execution_provenance;
CREATE TABLE github_reviewer_execution_provenance (
 execution_id TEXT NOT NULL REFERENCES executions(id) ON DELETE CASCADE,
 reviewer_login TEXT NOT NULL CHECK(reviewer_login <> ''),
 host TEXT NOT NULL DEFAULT '',
 external_user_id INTEGER
);
CREATE UNIQUE INDEX github_execution_reviewers ON github_reviewer_execution_provenance(
 execution_id, reviewer_login, host, coalesce(external_user_id, -1)
);
INSERT INTO github_reviewer_execution_provenance(execution_id,reviewer_login)
 SELECT execution_id,reviewer_login FROM old_github_reviewer_execution_provenance;
DROP TABLE old_github_reviewer_execution_provenance;

-- +goose Down
ALTER TABLE github_reviewer_execution_provenance RENAME TO old_github_reviewer_execution_provenance;
CREATE TABLE github_reviewer_execution_provenance (
 execution_id TEXT NOT NULL REFERENCES executions(id) ON DELETE CASCADE,
 reviewer_login TEXT NOT NULL CHECK(reviewer_login <> ''),
 PRIMARY KEY(execution_id, reviewer_login)
);
INSERT INTO github_reviewer_execution_provenance(execution_id,reviewer_login)
 SELECT DISTINCT execution_id,reviewer_login FROM old_github_reviewer_execution_provenance;
DROP TABLE old_github_reviewer_execution_provenance;
ALTER TABLE github_reviewer_input_provenance DROP COLUMN external_user_id;
ALTER TABLE github_reviewer_input_provenance DROP COLUMN host;
