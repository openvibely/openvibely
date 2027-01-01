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

CREATE TABLE channel_identities (
    id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    org_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    provider TEXT NOT NULL CHECK(provider IN ('telegram','discord','slack','github','x')),
    scope TEXT NOT NULL DEFAULT '',
    external_id TEXT NOT NULL CHECK(external_id <> ''),
    username TEXT NOT NULL DEFAULT '',
    display_name TEXT NOT NULL DEFAULT '',
    verified_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    verified_by TEXT NOT NULL,
    CHECK ((provider IN ('slack','github')) = (scope <> '')),
    UNIQUE(org_id,provider,scope,external_id)
);
ALTER TABLE channel_assignments ADD COLUMN routes TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(routes));
ALTER TABLE channel_assignments ADD COLUMN webhook_actor TEXT NOT NULL DEFAULT '';
-- The next explicit grant selects the Run as user. Never import endpoint creators.
UPDATE channel_assignments SET active=0, is_default=0, grant_revision=revision+1, revision=revision+1
WHERE provider='webhook' AND active;
-- +goose StatementBegin
DROP TRIGGER webhook_connection_create;
DROP TRIGGER webhook_connection_delete;
DROP TRIGGER webhook_connection_update;
DROP INDEX idx_webhook_endpoints_project_name_id;
DROP INDEX idx_webhook_endpoints_path_token;
ALTER TABLE webhook_endpoints RENAME TO old_hooks;

CREATE TABLE webhook_endpoints (
    id                  TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    project_id          TEXT REFERENCES projects(id) ON DELETE SET NULL,
    name                TEXT NOT NULL,
    enabled             INTEGER NOT NULL DEFAULT 1,
    path_token          TEXT NOT NULL UNIQUE,
    secret              TEXT NOT NULL DEFAULT '',
    system_instructions TEXT NOT NULL DEFAULT '',
    title_template      TEXT NOT NULL DEFAULT '',
    prompt_template     TEXT NOT NULL DEFAULT '',
    default_priority    INTEGER NOT NULL DEFAULT 2,
    created_at          DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at          DATETIME NOT NULL DEFAULT (datetime('now')),
    git_auto_action TEXT NOT NULL DEFAULT 'off' CHECK (git_auto_action IN ('off','merge','create_pr')),
    merge_target_branch TEXT NOT NULL DEFAULT '',
    task_defaults TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(task_defaults)),
    agent_definition_id TEXT REFERENCES agents(id) ON DELETE SET NULL,
    channel_org TEXT NOT NULL DEFAULT ''
);

CREATE INDEX idx_webhook_endpoints_project_name_id ON webhook_endpoints(project_id,name COLLATE NOCASE,name,id);
CREATE UNIQUE INDEX idx_webhook_endpoints_path_token ON webhook_endpoints(path_token);

INSERT INTO webhook_endpoints(id, project_id, name, enabled, path_token, secret, system_instructions, title_template, prompt_template, default_priority, created_at, updated_at, git_auto_action, merge_target_branch, task_defaults, agent_definition_id) SELECT id, project_id, name, enabled, path_token, secret, system_instructions, title_template, prompt_template, default_priority, created_at, updated_at, git_auto_action, merge_target_branch, task_defaults, agent_definition_id FROM old_hooks;
DROP TABLE old_hooks;
CREATE TRIGGER webhook_connection_create AFTER INSERT ON webhook_endpoints WHEN new.project_id IS NOT NULL BEGIN
 INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,org_id)
 VALUES('legacy:webhook:'||new.id,'webhook','endpoint',new.id,new.project_id,new.id,new.name,'webhook_endpoints:'||new.id,new.enabled,(SELECT org_id FROM project_organizations WHERE project_id=new.project_id));
 INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES(new.project_id,'legacy:webhook:'||new.id,'webhook');
 INSERT OR IGNORE INTO channel_permissions(project_id,provider,revision,rules) VALUES(new.project_id,'webhook',1,'{"":{"inbound.endpoint":{"mode":"enabled"}}}');
END;
CREATE TRIGGER webhook_global_create AFTER INSERT ON webhook_endpoints WHEN new.project_id IS NULL BEGIN
 INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,org_id)
 VALUES('legacy:webhook:'||new.id,'webhook','organization',new.channel_org,'global',new.id,new.name,'webhook_endpoints:'||new.id,new.enabled,new.channel_org);
END;
CREATE TRIGGER webhook_connection_update AFTER UPDATE ON webhook_endpoints BEGIN
 SELECT CASE WHEN (new.project_id IS NOT NULL AND new.project_id IS NOT old.project_id) OR new.id<>old.id THEN raise(ABORT,'immutable webhook identity') END;
 UPDATE channel_connections SET enabled=new.enabled,display_name=new.name,revision=revision+1 WHERE id='legacy:webhook:'||old.id;
END;
CREATE TRIGGER webhook_connection_delete AFTER DELETE ON webhook_endpoints BEGIN
 UPDATE channel_connections SET enabled=0,revision=revision+1 WHERE id='legacy:webhook:'||old.id;
 UPDATE channel_assignments SET active=0,revision=revision+1,grant_revision=revision+1 WHERE connection_id='legacy:webhook:'||old.id;
END;

-- +goose StatementEnd

-- +goose Down
DROP TABLE channel_identities;
-- Refuse a destructive downgrade when unowned endpoints exist.
DROP TRIGGER webhook_global_create;
-- +goose StatementBegin
DROP TRIGGER webhook_connection_create;
DROP TRIGGER webhook_connection_delete;
DROP TRIGGER webhook_connection_update;
DROP INDEX idx_webhook_endpoints_project_name_id;
DROP INDEX idx_webhook_endpoints_path_token;
ALTER TABLE webhook_endpoints RENAME TO old_hooks;

CREATE TABLE webhook_endpoints (
    id                  TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    project_id          TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    name                TEXT NOT NULL,
    enabled             INTEGER NOT NULL DEFAULT 1,
    path_token          TEXT NOT NULL UNIQUE,
    secret              TEXT NOT NULL DEFAULT '',
    system_instructions TEXT NOT NULL DEFAULT '',
    title_template      TEXT NOT NULL DEFAULT '',
    prompt_template     TEXT NOT NULL DEFAULT '',
    default_priority    INTEGER NOT NULL DEFAULT 2,
    created_at          DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at          DATETIME NOT NULL DEFAULT (datetime('now')),
    run_as_user_id TEXT NOT NULL DEFAULT '',
    git_auto_action TEXT NOT NULL DEFAULT 'off' CHECK (git_auto_action IN ('off','merge','create_pr')),
    merge_target_branch TEXT NOT NULL DEFAULT '',
    task_defaults TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(task_defaults)),
    agent_definition_id TEXT REFERENCES agents(id) ON DELETE SET NULL
);

CREATE INDEX idx_webhook_endpoints_project_name_id ON webhook_endpoints(project_id,name COLLATE NOCASE,name,id);
CREATE UNIQUE INDEX idx_webhook_endpoints_path_token ON webhook_endpoints(path_token);

INSERT INTO webhook_endpoints(id, project_id, name, enabled, path_token, secret, system_instructions, title_template, prompt_template, default_priority, created_at, updated_at, git_auto_action, merge_target_branch, task_defaults, agent_definition_id) SELECT id, project_id, name, enabled, path_token, secret, system_instructions, title_template, prompt_template, default_priority, created_at, updated_at, git_auto_action, merge_target_branch, task_defaults, agent_definition_id FROM old_hooks;
DROP TABLE old_hooks;
CREATE TRIGGER webhook_connection_create AFTER INSERT ON webhook_endpoints BEGIN
 INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,org_id)
 VALUES('legacy:webhook:'||new.id,'webhook','endpoint',new.id,new.project_id,new.id,new.name,'webhook_endpoints:'||new.id,new.enabled,(SELECT org_id FROM project_organizations WHERE project_id=new.project_id));
 INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES(new.project_id,'legacy:webhook:'||new.id,'webhook');
 INSERT OR IGNORE INTO channel_permissions(project_id,provider,revision,rules) VALUES(new.project_id,'webhook',1,'{"":{"inbound.endpoint":{"mode":"enabled"}}}');
END;
CREATE TRIGGER webhook_connection_update AFTER UPDATE ON webhook_endpoints BEGIN
 SELECT CASE WHEN new.project_id<>old.project_id OR new.id<>old.id THEN raise(ABORT,'immutable webhook identity') END;
 UPDATE channel_connections SET enabled=new.enabled,display_name=new.name,revision=revision+1 WHERE id='legacy:webhook:'||old.id;
END;
CREATE TRIGGER webhook_connection_delete AFTER DELETE ON webhook_endpoints BEGIN
 UPDATE channel_connections SET enabled=0,revision=revision+1 WHERE id='legacy:webhook:'||old.id;
 UPDATE channel_assignments SET active=0,revision=revision+1,grant_revision=revision+1 WHERE connection_id='legacy:webhook:'||old.id;
END;

-- +goose StatementEnd
ALTER TABLE channel_assignments DROP COLUMN routes;
ALTER TABLE channel_assignments DROP COLUMN webhook_actor;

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
