-- +goose Up
-- A connection belongs to one organization. Project assignments determine the
-- audience at read time, never the existence or identity of the incident.
CREATE TABLE organization_alerts (
 id TEXT PRIMARY KEY DEFAULT ('org-' || lower(hex(randomblob(16)))),
 connection_id TEXT NOT NULL UNIQUE REFERENCES channel_connections(id) ON DELETE CASCADE,
 source TEXT NOT NULL,
 title TEXT NOT NULL,
 message TEXT NOT NULL,
 created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE organization_alert_reads (
 alert_id TEXT NOT NULL REFERENCES organization_alerts(id) ON DELETE CASCADE,
 user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 PRIMARY KEY(alert_id,user_id)
);
-- Native channels retain a tombstone for references from past work.
-- +goose StatementBegin
CREATE TRIGGER clear_removed_connection_alert AFTER UPDATE OF credential_ref,enabled ON channel_connections
WHEN NEW.credential_ref='native:deleted' OR NEW.enabled=0 BEGIN
 DELETE FROM organization_alerts WHERE connection_id=NEW.id;
END;
-- +goose StatementEnd

-- Keep a single copy of each existing operational incident and its read receipts.
INSERT OR IGNORE INTO organization_alerts(connection_id,source,title,message,created_at)
 SELECT c.id,a.source,a.title,a.message,a.created_at FROM alerts a
 JOIN channel_connections c ON a.idempotency_key=a.source||':'||c.id
 JOIN project_organizations po ON po.project_id=a.project_id AND po.org_id=c.org_id
 WHERE a.source IN ('channel_auth','x_reauthorize') AND a.decision_state='not_required'
 AND c.owner_kind='organization' AND c.enabled AND c.credential_ref<>'native:deleted'
 AND (a.source<>'x_reauthorize' OR EXISTS(SELECT 1 FROM x_grants WHERE connection=c.id AND problem='reauthorize'))
 ORDER BY a.created_at DESC;
-- An X grant can require reconnection before any project has been assigned.
INSERT OR IGNORE INTO organization_alerts(connection_id,source,title,message)
 SELECT c.id,'x_reauthorize','X account '||c.account||' requires reconnection.',
 'X rejected this account’s authorization. An organization owner or admin needs to reconnect it to resume posting and scheduled sends.'
 FROM channel_connections c JOIN x_grants g ON g.connection=c.id
 WHERE c.provider='x' AND c.enabled AND c.owner_kind='organization' AND c.credential_ref='x_grants' AND g.problem='reauthorize';
INSERT OR IGNORE INTO organization_alert_reads(alert_id,user_id)
 SELECT o.id,r.user_id FROM organization_alerts o JOIN alerts a ON a.idempotency_key=o.source||':'||o.connection_id
 JOIN alert_reads r ON r.alert_id=a.id WHERE a.source=o.source AND a.decision_state='not_required';
DELETE FROM alerts WHERE source IN ('channel_auth','x_reauthorize') AND decision_state='not_required'
 AND substr(idempotency_key,1,length(source)+1)=source||':';

-- Labels are observations only. Provider IDs and verification revisions remain authoritative.
ALTER TABLE channel_connections ADD COLUMN bot_username TEXT NOT NULL DEFAULT '';
ALTER TABLE channel_verified_members ADD COLUMN destination_name TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE channel_verified_members DROP COLUMN destination_name;
ALTER TABLE channel_connections DROP COLUMN bot_username;

-- Restore the old project representation for connections still assigned.
INSERT OR IGNORE INTO alerts(project_id,source,idempotency_key,title,message,body,severity,created_at)
 SELECT ca.project_id,o.source,o.source||':'||o.connection_id,o.title,o.message,o.message,'warning',o.created_at
 FROM organization_alerts o JOIN channel_assignments ca ON ca.connection_id=o.connection_id AND ca.active;
INSERT OR IGNORE INTO alert_reads(alert_id,user_id)
 SELECT a.id,r.user_id FROM organization_alerts o JOIN organization_alert_reads r ON r.alert_id=o.id
 JOIN alerts a ON a.source=o.source AND a.idempotency_key=o.source||':'||o.connection_id;
DROP TRIGGER clear_removed_connection_alert;
DROP TABLE organization_alert_reads;
DROP TABLE organization_alerts;
