-- +goose Up
-- Installation inventory stores references only. Mailbox credentials are sealed
-- by the local server. GitHub grants stay in their original owner stores.
CREATE TABLE channel_mailboxes (
 connection_id TEXT PRIMARY KEY REFERENCES channel_connections(id), sealed BLOB NOT NULL
);
-- Reuse the inventory key from 263. Endpoint settings remain authoritative.
UPDATE channel_connections SET enabled=0 WHERE provider='webhook' AND legacy=1;
INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,org_id)
SELECT 'legacy:webhook:'||w.id,'webhook','endpoint',w.id,w.project_id,w.id,w.name,'webhook_endpoints:'||w.id,w.enabled,p.org_id
FROM webhook_endpoints w JOIN project_organizations p ON p.project_id=w.project_id WHERE true
ON CONFLICT(id) DO UPDATE SET legacy=0,enabled=excluded.enabled,display_name=excluded.display_name,org_id=excluded.org_id,revision=revision+1;
INSERT OR IGNORE INTO channel_assignments(project_id,connection_id,provider)
SELECT project_id,'legacy:webhook:'||id,'webhook' FROM webhook_endpoints;
INSERT OR IGNORE INTO channel_permissions(project_id,provider,revision,rules)
SELECT DISTINCT project_id,'webhook',1,'{"":{"inbound.endpoint":{"mode":"enabled"}}}' FROM webhook_endpoints;
-- +goose StatementBegin
CREATE TRIGGER webhook_connection_create AFTER INSERT ON webhook_endpoints BEGIN
 INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,org_id)
 VALUES('legacy:webhook:'||new.id,'webhook','endpoint',new.id,new.project_id,new.id,new.name,'webhook_endpoints:'||new.id,new.enabled,(SELECT org_id FROM project_organizations WHERE project_id=new.project_id));
 INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES(new.project_id,'legacy:webhook:'||new.id,'webhook');
 INSERT OR IGNORE INTO channel_permissions(project_id,provider,revision,rules) VALUES(new.project_id,'webhook',1,'{"":{"inbound.endpoint":{"mode":"enabled"}}}');
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER webhook_connection_update AFTER UPDATE ON webhook_endpoints BEGIN
 SELECT CASE WHEN new.project_id<>old.project_id OR new.id<>old.id THEN raise(ABORT,'immutable webhook identity') END;
 UPDATE channel_connections SET enabled=new.enabled,display_name=new.name,revision=revision+1 WHERE id='legacy:webhook:'||old.id;
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER webhook_connection_delete AFTER DELETE ON webhook_endpoints BEGIN
 UPDATE channel_connections SET enabled=0,revision=revision+1 WHERE id='legacy:webhook:'||old.id;
 UPDATE channel_assignments SET active=0,revision=revision+1,grant_revision=revision+1 WHERE connection_id='legacy:webhook:'||old.id;
END;
-- +goose StatementEnd
-- +goose Down
CREATE TEMP TABLE native_guard (n INTEGER CHECK(n=0));
INSERT INTO native_guard SELECT count(*) FROM channel_mailboxes;
INSERT INTO native_guard SELECT count(*) FROM channel_connections WHERE provider='github' AND credential_ref LIKE 'native:%';
INSERT INTO native_guard SELECT count(*) FROM channel_permissions WHERE provider='webhook' AND revision>1;
DROP TABLE native_guard;
DROP TRIGGER webhook_connection_delete;
DROP TRIGGER webhook_connection_update;
DROP TRIGGER webhook_connection_create;
DELETE FROM channel_permissions WHERE provider='webhook' AND revision=1 AND rules='{"":{"inbound.endpoint":{"mode":"enabled"}}}';
UPDATE channel_connections SET legacy=1 WHERE owner_kind='endpoint' AND provider='webhook';
DROP TABLE channel_mailboxes;
