-- +goose Up
-- Secrets are never stored in the public channel inventory or permission document.
CREATE TABLE github_channel_credentials (
 connection_id TEXT PRIMARY KEY REFERENCES channel_connections(id),
 secret TEXT NOT NULL, author_name TEXT NOT NULL, author_email TEXT NOT NULL,
 app_slug TEXT NOT NULL, original_pat INTEGER NOT NULL DEFAULT 0, original_app INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE github_channel_defaults (
 org_id TEXT NOT NULL REFERENCES organizations(id), user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 connection_id TEXT NOT NULL REFERENCES github_channel_credentials(connection_id), PRIMARY KEY(org_id,user_id)
);
-- Keep the existing personal credential in its owner store. No project is silently reassigned.
WITH old AS (
 SELECT org_id,user_id,login,revision,coalesce(nullif(rtrim(api_endpoint,'/'),''),'https://api.github.com') AS api
 FROM organization_github_connections g WHERE pat<>'' AND NOT EXISTS(
 SELECT 1 FROM channel_connections c WHERE c.org_id=g.org_id AND c.owner_id=g.user_id AND c.credential_ref='native:personal')
), hosts AS (SELECT *,lower(substr(api,9,instr(substr(api,9)||'/','/')-1)) AS host FROM old)
INSERT INTO channel_connections(id,org_id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,config)
SELECT lower(hex(randomblob(16))),org_id,'github','user',user_id,CASE WHEN host='api.github.com' THEN 'github.com' ELSE host END,
 'personal:'||user_id,coalesce(nullif(login,''),'Personal GitHub token'),'native:named',1,json_object('API',api,'Login',login,'Named',1)
FROM hosts WHERE host<>'';
INSERT INTO github_channel_credentials(connection_id,secret,author_name,author_email,app_slug,original_pat)
 SELECT id,'','','','',1 FROM channel_connections WHERE credential_ref='native:named';

-- Surface installed Apps without duplicating their keys. Projects using the
-- previous settings keep reading the same key until explicitly switched.
CREATE TEMP VIEW github_installed AS
WITH settings AS (
 SELECT 'default' org_id,key,value FROM app_settings WHERE key LIKE 'github_%'
 UNION ALL SELECT org_id,key,value FROM organization_settings WHERE key LIKE 'github_%'
), apps AS (
 SELECT org_id,max(CASE key WHEN 'github_app_id' THEN value END) app,
 max(CASE key WHEN 'github_app_slug' THEN value END) slug,
 max(CASE key WHEN 'github_app_installation_id' THEN value END) installation,
 max(CASE key WHEN 'github_app_account_login' THEN value END) login,
 coalesce(nullif(rtrim(max(CASE key WHEN 'github_api_endpoint' THEN value END),'/'),''),'https://api.github.com') api
 FROM settings GROUP BY org_id HAVING max(CASE key WHEN 'github_app_private_key' THEN value END)<>''
) SELECT *,lower(substr(api,9,instr(substr(api,9)||'/','/')-1)) AS host FROM apps
 WHERE app<>'' AND slug<>'' AND installation<>'';
INSERT OR IGNORE INTO channel_connections(id,org_id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,config)
 SELECT lower(hex(randomblob(16))),org_id,'github','organization',org_id,CASE WHEN host='api.github.com' THEN 'github.com' ELSE host END,
 'app:'||installation,coalesce(nullif(login,''),slug)||' · App #'||installation,'native:named',1,
 json_object('API',api,'AppID',app,'Installation',installation,'Login',coalesce(login,''),'Named',1)
 FROM github_installed WHERE host<>'';
INSERT INTO github_channel_credentials(connection_id,secret,author_name,author_email,app_slug,original_app)
 SELECT c.id,'','','',a.slug,1 FROM channel_connections c JOIN github_installed a USING(org_id)
 WHERE c.credential_ref='native:named' AND c.owner_kind='organization';
DROP VIEW github_installed;
-- +goose Down
CREATE TEMP TABLE github_channel_guard(n INTEGER CHECK(n=0));
INSERT INTO github_channel_guard SELECT count(*) FROM github_channel_credentials WHERE original_pat=0 AND original_app=0;
INSERT INTO github_channel_guard SELECT count(*) FROM github_channel_defaults;
DROP TABLE github_channel_guard;
DROP TABLE github_channel_defaults;
DROP TABLE github_channel_credentials;
DELETE FROM channel_connections WHERE credential_ref='native:named';
