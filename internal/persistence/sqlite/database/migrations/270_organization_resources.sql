-- +goose NO TRANSACTION
-- +goose Up
-- SQLite cannot add a REFERENCES column with a non-NULL default to a
-- populated table while FK enforcement is enabled. All added references
-- use the original organization, so check it before adding the columns.
PRAGMA foreign_keys=OFF;
BEGIN IMMEDIATE;
CREATE TEMP TABLE ownership_guard (present INTEGER CHECK(present=1));
INSERT OR ROLLBACK INTO ownership_guard SELECT EXISTS(SELECT 1 FROM organizations WHERE id='default');
DROP TABLE ownership_guard;
-- All records predating organization selection belong to the original tenant.
ALTER TABLE project_audit_events ADD COLUMN org_id TEXT REFERENCES organizations(id) ON DELETE RESTRICT;
UPDATE project_audit_events SET org_id='default' WHERE project_id='' AND action GLOB 'usage_reset.*';
ALTER TABLE tasks ADD COLUMN chat_org_id TEXT NOT NULL DEFAULT 'default' REFERENCES organizations(id) ON DELETE RESTRICT;
ALTER TABLE thread_inputs ADD COLUMN chat_org_id TEXT NOT NULL DEFAULT 'default' REFERENCES organizations(id) ON DELETE RESTRICT;
ALTER TABLE agents ADD COLUMN org_id TEXT NOT NULL DEFAULT 'default' REFERENCES organizations(id) ON DELETE RESTRICT;
ALTER TABLE agent_configs ADD COLUMN org_id TEXT NOT NULL DEFAULT 'default' REFERENCES organizations(id) ON DELETE RESTRICT;
ALTER TABLE provider_connections ADD COLUMN org_id TEXT NOT NULL DEFAULT 'default' REFERENCES organizations(id) ON DELETE RESTRICT;
ALTER TABLE oauth_connections ADD COLUMN org_id TEXT NOT NULL DEFAULT 'default' REFERENCES organizations(id) ON DELETE RESTRICT;
ALTER TABLE channel_connections ADD COLUMN org_id TEXT NOT NULL DEFAULT 'default' REFERENCES organizations(id) ON DELETE RESTRICT;
ALTER TABLE insight_reports ADD COLUMN org_id TEXT NOT NULL DEFAULT 'default' REFERENCES organizations(id) ON DELETE RESTRICT;
ALTER TABLE insight_reports ADD COLUMN scope_project_ids TEXT;
ALTER TABLE insights ADD COLUMN org_id TEXT NOT NULL DEFAULT 'default' REFERENCES organizations(id) ON DELETE RESTRICT;
ALTER TABLE insights ADD COLUMN scope_project_ids TEXT;
DROP INDEX idx_thread_inputs_recover_chat_project;
CREATE INDEX idx_thread_inputs_recover_chat_project
ON thread_inputs(scope, input_status, input_mode, project_id, run_execution_id, chat_owner_user_id, chat_org_id)
WHERE scope = 'chat' AND input_status = 'pending' AND input_mode = 'queued';
DROP INDEX idx_agents_key_unique;
CREATE UNIQUE INDEX idx_agents_key_unique ON agents(org_id,key) WHERE key <> '';
CREATE INDEX agents_org ON agents(org_id,project_id);
CREATE INDEX configs_org ON agent_configs(org_id,is_default);
CREATE INDEX project_org_lookup ON project_organizations(org_id,project_id);

CREATE TABLE organization_settings (
 org_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE RESTRICT,
 key TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY(org_id,key)
);
CREATE TABLE organization_github_connections (
 org_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE RESTRICT,
 user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 pat TEXT NOT NULL DEFAULT '', login TEXT NOT NULL DEFAULT '', api_endpoint TEXT NOT NULL DEFAULT '',
 author_name TEXT NOT NULL DEFAULT '', author_email TEXT NOT NULL DEFAULT '', revision INTEGER NOT NULL DEFAULT 1,
 PRIMARY KEY(org_id,user_id)
);
INSERT INTO organization_github_connections SELECT 'default',* FROM user_github_connections;
DROP TABLE user_github_connections;
COMMIT;
PRAGMA foreign_keys=ON;

-- +goose Down
BEGIN IMMEDIATE;
-- Never expose data to an old binary by discarding non-default ownership.
CREATE TEMP TABLE downgrade_guard (org TEXT CHECK(org='default'));
INSERT OR ROLLBACK INTO downgrade_guard SELECT chat_org_id FROM tasks WHERE chat_org_id<>'default'
 UNION SELECT chat_org_id FROM thread_inputs WHERE chat_org_id<>'default'
 UNION SELECT org_id FROM agents UNION SELECT org_id FROM agent_configs
 UNION SELECT org_id FROM provider_connections UNION SELECT org_id FROM oauth_connections
 UNION SELECT org_id FROM channel_connections UNION SELECT org_id FROM organization_settings
 UNION SELECT org_id FROM organization_github_connections
 UNION SELECT org_id FROM insight_reports
 UNION SELECT org_id FROM insights
 UNION SELECT org_id FROM project_audit_events WHERE org_id IS NOT NULL
 -- Non-default workspace preferences are namespaced by preferenceKey.
 UNION SELECT 'workspace' FROM user_preferences WHERE key GLOB 'workspace:*:ui.*';
DROP TABLE downgrade_guard;
CREATE TABLE user_github_connections (
 user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
 pat TEXT NOT NULL DEFAULT '', login TEXT NOT NULL DEFAULT '', api_endpoint TEXT NOT NULL DEFAULT '',
 author_name TEXT NOT NULL DEFAULT '', author_email TEXT NOT NULL DEFAULT '', revision INTEGER NOT NULL DEFAULT 1
);
INSERT INTO user_github_connections SELECT user_id,pat,login,api_endpoint,author_name,author_email,revision FROM organization_github_connections;
DROP TABLE organization_github_connections;
DROP TABLE organization_settings;
DROP INDEX idx_thread_inputs_recover_chat_project;
CREATE INDEX idx_thread_inputs_recover_chat_project
ON thread_inputs(scope, input_status, input_mode, project_id, run_execution_id, chat_owner_user_id)
WHERE scope = 'chat' AND input_status = 'pending' AND input_mode = 'queued';
DROP INDEX project_org_lookup;
DROP INDEX configs_org;
DROP INDEX agents_org;
DROP INDEX idx_agents_key_unique;
CREATE UNIQUE INDEX idx_agents_key_unique ON agents(key) WHERE key <> '';
ALTER TABLE insights DROP COLUMN scope_project_ids;
ALTER TABLE insights DROP COLUMN org_id;
ALTER TABLE insight_reports DROP COLUMN scope_project_ids;
ALTER TABLE insight_reports DROP COLUMN org_id;
ALTER TABLE channel_connections DROP COLUMN org_id;
ALTER TABLE oauth_connections DROP COLUMN org_id;
ALTER TABLE provider_connections DROP COLUMN org_id;
ALTER TABLE agent_configs DROP COLUMN org_id;
ALTER TABLE agents DROP COLUMN org_id;
ALTER TABLE thread_inputs DROP COLUMN chat_org_id;
ALTER TABLE project_audit_events DROP COLUMN org_id;
ALTER TABLE tasks DROP COLUMN chat_org_id;
COMMIT;
