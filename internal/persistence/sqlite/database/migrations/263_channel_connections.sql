-- +goose Up
-- Legacy rows are inventory only until a provider explicitly takes ownership.
CREATE TABLE channel_connections (
 id TEXT PRIMARY KEY CHECK(length(trim(id))>0), provider TEXT NOT NULL,
 owner_kind TEXT NOT NULL CHECK(owner_kind IN ('organization','user','endpoint')), owner_id TEXT NOT NULL,
 scope TEXT NOT NULL, account TEXT NOT NULL, display_name TEXT NOT NULL,
 credential_ref TEXT NOT NULL, config TEXT NOT NULL DEFAULT '{}', enabled INTEGER NOT NULL,
 revision INTEGER NOT NULL DEFAULT 1, legacy INTEGER NOT NULL DEFAULT 0,
 UNIQUE(id,provider), CHECK(legacy OR (account<>'' AND owner_id<>'' AND scope<>''))
);
CREATE UNIQUE INDEX channel_installation ON channel_connections(provider,scope,account) WHERE account<>'' AND enabled=1;
CREATE TABLE channel_assignments (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE, connection_id TEXT NOT NULL,
 provider TEXT NOT NULL, is_default INTEGER NOT NULL DEFAULT 0, revision INTEGER NOT NULL DEFAULT 1,
 active INTEGER NOT NULL DEFAULT 1, PRIMARY KEY(project_id,connection_id),
 FOREIGN KEY(connection_id,provider) REFERENCES channel_connections(id,provider)
);
CREATE UNIQUE INDEX channel_project_default ON channel_assignments(project_id,provider) WHERE is_default=1 AND active=1;
CREATE INDEX channel_by_connection ON channel_assignments(connection_id,active);
CREATE TABLE channel_routes (
 connection_id TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('conversation','route')), native_id TEXT NOT NULL,
 project_id TEXT NOT NULL, PRIMARY KEY(connection_id,kind,native_id),
 FOREIGN KEY(project_id,connection_id) REFERENCES channel_assignments(project_id,connection_id) ON DELETE CASCADE
);
CREATE TABLE channel_runtime (
 connection_id TEXT PRIMARY KEY REFERENCES channel_connections(id), checkpoint TEXT NOT NULL DEFAULT '', pagination TEXT NOT NULL DEFAULT '',
 lease TEXT NOT NULL DEFAULT '', expires INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE channel_receipts (
 connection_id TEXT NOT NULL REFERENCES channel_connections(id), kind TEXT NOT NULL, event_id TEXT NOT NULL,
 project_id TEXT NOT NULL, work_id TEXT NOT NULL, PRIMARY KEY(connection_id,kind,event_id)
);
-- Immutable snapshots keyed by the resource, including schedules and delayed writes.
CREATE TABLE channel_origins (
 kind TEXT NOT NULL, resource_id TEXT NOT NULL, connection_id TEXT NOT NULL REFERENCES channel_connections(id),
 project_id TEXT NOT NULL, origin TEXT NOT NULL, PRIMARY KEY(kind,resource_id)
);
CREATE INDEX channel_origin_project ON channel_origins(project_id,connection_id);
CREATE TABLE channel_deliveries (
 id TEXT PRIMARY KEY, project_id TEXT NOT NULL, connection_id TEXT NOT NULL REFERENCES channel_connections(id),
 action TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('queued','sending','retry','sent','unknown','blocked')),
 attempts INTEGER NOT NULL DEFAULT 0, due INTEGER NOT NULL, claim TEXT NOT NULL DEFAULT '', expires INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX channel_due ON channel_deliveries(state,due);
CREATE INDEX channel_claim_expiry ON channel_deliveries(state,expires);

WITH installs(provider,identity_key,secret_key,scope_key) AS (VALUES
 ('x','x_account_id','x_access_token',NULL),('discord','discord_bot_user_id','discord_bot_token',NULL),
 -- Match SlackService.resolveBotToken without copying either token.
 ('slack','slack_bot_user_id',CASE
    WHEN (SELECT lower(trim(value)) FROM app_settings WHERE key='slack_bot_token_source')='manual'
     AND EXISTS(SELECT 1 FROM app_settings WHERE key='slack_bot_token_override' AND trim(value)<>'')
    THEN 'slack_bot_token_override' ELSE 'slack_bot_token' END,'slack_team_id'),
 ('github','github_app_installation_id','github_app_private_key','github_api_endpoint'),
 ('telegram',NULL,'telegram_bot_token',NULL),('email',NULL,'email_password',NULL))
INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,legacy)
SELECT 'legacy:'||provider,provider,'organization','default',coalesce(nullif(trim(s.value),''),provider),
 CASE WHEN provider='slack' AND coalesce(trim(s.value),'')='' THEN '' ELSE coalesce(trim(i.value),'') END,
 provider,CASE WHEN coalesce(trim(k.value),'')<>'' THEN 'settings:'||provider ELSE '' END,0,1
FROM installs LEFT JOIN app_settings i ON i.key=identity_key LEFT JOIN app_settings k ON k.key=secret_key LEFT JOIN app_settings s ON s.key=scope_key
WHERE i.key IS NOT NULL OR k.key IS NOT NULL OR EXISTS(SELECT 1 FROM app_settings WHERE substr(key,1,length(provider)+1)=provider||'_');
INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,legacy)
SELECT 'legacy:pat:'||user_id,'github','user',user_id,api_endpoint,'',login,CASE WHEN pat<>'' THEN 'user_github_connections:'||user_id ELSE '' END,0,1 FROM user_github_connections;
INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,legacy)
SELECT 'legacy:webhook:'||id,'webhook','endpoint',id,project_id,id,name,'webhook_endpoints:'||id,enabled,1 FROM webhook_endpoints;
INSERT INTO channel_assignments(project_id,connection_id,provider) SELECT project_id,'legacy:webhook:'||id,'webhook' FROM webhook_endpoints;
INSERT INTO channel_runtime(connection_id,checkpoint,pagination)
SELECT id,coalesce((SELECT value FROM app_settings WHERE key='x_mentions_since_id'),''),coalesce((SELECT value FROM app_settings WHERE key='x_mentions_pagination_state'),'') FROM channel_connections WHERE provider='x' AND account<>'';
ALTER TABLE thread_inputs ADD COLUMN channel_connection_id TEXT NOT NULL DEFAULT '';
ALTER TABLE x_task_context ADD COLUMN connection_id TEXT NOT NULL DEFAULT '';
UPDATE thread_inputs SET channel_connection_id='legacy:x' WHERE x_account_id<>'' AND x_account_id=(SELECT account FROM channel_connections WHERE id='legacy:x');
UPDATE x_task_context SET connection_id='legacy:x' WHERE account_id<>'' AND account_id=(SELECT account FROM channel_connections WHERE id='legacy:x');
INSERT INTO channel_receipts SELECT c.connection_id,'mention',r.tweet_id,r.project_id,r.task_id FROM x_inbound_receipts r JOIN x_task_context c ON c.task_id=r.task_id AND c.project_id=r.project_id WHERE c.connection_id<>'' AND r.status='completed' AND c.reply_to_tweet_id=r.tweet_id;
ALTER TABLE channel_message_sends ADD COLUMN connection_id TEXT NOT NULL DEFAULT '';
CREATE TABLE IF NOT EXISTS channel_targets_new (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    platform TEXT NOT NULL,
    target_kind TEXT NOT NULL DEFAULT 'channel',
    name TEXT NOT NULL DEFAULT '',
    target_id TEXT NOT NULL,
    thread_id TEXT NOT NULL DEFAULT '',
    is_home BOOLEAN NOT NULL DEFAULT FALSE,
    default_subject TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    connection_id TEXT NOT NULL DEFAULT '',
    UNIQUE(project_id, platform, connection_id, target_kind, target_id, thread_id),
    FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE
);
INSERT INTO channel_targets_new SELECT t.*,coalesce(c.id,'') FROM channel_targets t LEFT JOIN channel_connections c ON c.id='legacy:'||t.platform AND c.account<>'';
-- Preserve evidence separately from operational assignments. Legacy rows
-- cannot become project grants by changing the enabled switch.
INSERT OR IGNORE INTO channel_assignments(project_id,connection_id,provider,active)
SELECT project_id,connection_id,platform,0 FROM channel_targets_new WHERE connection_id<>'';
INSERT OR IGNORE INTO channel_assignments(project_id,connection_id,provider,active)
SELECT DISTINCT a.project_id,c.id,c.provider,0 FROM x_authorized_users a JOIN channel_connections c ON c.id='legacy:x' AND c.account<>'';
DROP TABLE channel_targets;
ALTER TABLE channel_targets_new RENAME TO channel_targets;
CREATE INDEX idx_channel_targets_project_platform ON channel_targets(project_id,platform);
CREATE UNIQUE INDEX idx_channel_targets_project_platform_name_nonempty ON channel_targets(project_id,platform,name) WHERE name<>'';
CREATE INDEX IF NOT EXISTS idx_channel_targets_project_platform_home_updated
ON channel_targets(project_id, platform, is_home, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_channel_targets_project_platform_name
ON channel_targets(project_id, platform, name);

CREATE INDEX IF NOT EXISTS idx_channel_targets_project_platform_target_thread
ON channel_targets(project_id, platform, target_id, thread_id);

CREATE INDEX IF NOT EXISTS idx_channel_targets_project_list_order
ON channel_targets(project_id, platform ASC, is_home DESC, name ASC, target_id ASC, target_kind, thread_id, default_subject, connection_id);

-- +goose Down
-- Refuse to lose managed history. Restore a backup after cutover instead.
CREATE TEMP TABLE channel_rollback_guard (managed_count INTEGER CHECK(managed_count=0));
INSERT INTO channel_rollback_guard SELECT count(*) FROM channel_connections WHERE legacy=0;
DROP TABLE channel_rollback_guard;
DROP TABLE channel_deliveries;
DROP TABLE channel_origins;
DROP TABLE channel_receipts;
DROP TABLE channel_runtime;
DROP TABLE channel_routes;
DROP TABLE channel_assignments;
DROP TABLE channel_connections;
ALTER TABLE thread_inputs DROP COLUMN channel_connection_id;
ALTER TABLE x_task_context DROP COLUMN connection_id;
ALTER TABLE channel_message_sends DROP COLUMN connection_id;
CREATE TABLE IF NOT EXISTS channel_targets_new (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    platform TEXT NOT NULL,
    target_kind TEXT NOT NULL DEFAULT 'channel',
    name TEXT NOT NULL DEFAULT '',
    target_id TEXT NOT NULL,
    thread_id TEXT NOT NULL DEFAULT '',
    is_home BOOLEAN NOT NULL DEFAULT FALSE,
    default_subject TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(project_id, platform, target_kind, target_id, thread_id),
    FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE
);
INSERT INTO channel_targets_new SELECT id,project_id,platform,target_kind,name,target_id,thread_id,is_home,default_subject,created_at,updated_at FROM channel_targets;
DROP TABLE channel_targets;
ALTER TABLE channel_targets_new RENAME TO channel_targets;
CREATE INDEX idx_channel_targets_project_platform ON channel_targets(project_id,platform);
CREATE UNIQUE INDEX idx_channel_targets_project_platform_name_nonempty ON channel_targets(project_id,platform,name) WHERE name<>'';
CREATE INDEX IF NOT EXISTS idx_channel_targets_project_platform_home_updated
ON channel_targets(project_id, platform, is_home, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_channel_targets_project_platform_name
ON channel_targets(project_id, platform, name);

CREATE INDEX IF NOT EXISTS idx_channel_targets_project_platform_target_thread
ON channel_targets(project_id, platform, target_id, thread_id);

CREATE INDEX IF NOT EXISTS idx_channel_targets_project_list_order
ON channel_targets(project_id, platform ASC, is_home DESC, name ASC, target_id ASC, target_kind, thread_id, default_subject);
