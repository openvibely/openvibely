package migrations

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/pressly/goose/v3"
)

func init() {
	goose.AddNamedMigrationContext("276_native_channels.go", upNativeChannels276, downNativeChannels276)
}

func upNativeChannels276(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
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

-- Personal GitHub tokens belong to an organization and user. Shared installations
-- and polling identities still require installation-wide uniqueness.
DROP INDEX channel_installation;
CREATE UNIQUE INDEX channel_installation ON channel_connections(
    provider, scope, account,
    CASE WHEN provider='github' AND owner_kind='user' THEN org_id ELSE '' END
) WHERE account<>'' AND enabled=1;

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
DROP VIEW github_installed;`); err != nil {
		return err
	}
	if err := upgradeEmailSenders(ctx, tx); err != nil {
		return err
	}
	return rebuildChannelReceipts276(ctx, tx, true)
}

func downNativeChannels276(ctx context.Context, tx *sql.Tx) error {
	// Keep the conservative sender lists on downgrade rather than reinstating Allow all.
	if err := rebuildChannelReceipts276(ctx, tx, false); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
CREATE TEMP TABLE github_channel_guard(n INTEGER CHECK(n=0));
INSERT INTO github_channel_guard SELECT count(*) FROM github_channel_credentials WHERE original_pat=0 AND original_app=0;
INSERT INTO github_channel_guard SELECT count(*) FROM github_channel_defaults;
DROP TABLE github_channel_guard;
DROP TABLE github_channel_defaults;
DROP TABLE github_channel_credentials;
DELETE FROM channel_connections WHERE credential_ref='native:named';

-- A conflict aborts the transaction without disabling either organization's account.
DROP INDEX channel_installation;
CREATE UNIQUE INDEX channel_installation ON channel_connections(provider,scope,account)
WHERE account<>'' AND enabled=1;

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
DROP TABLE channel_mailboxes;`)
	return err
}

func rebuildChannelReceipts276(ctx context.Context, tx *sql.Tx, perProject bool) error {
	projectKey, projectFilter := "", ""
	if perProject {
		projectKey, projectFilter = ",project_id", " AND project_id=NEW.project_id"
	}
	_, err := tx.ExecContext(ctx, `
-- Rebuild atomically. A downgrade with multiple deliveries of one event
-- must fail its unique constraint rather than discard receipts or pending work.
DROP TRIGGER x_mention_delivered;
DROP TRIGGER x_mention_retire;
DROP TRIGGER x_mention_unassign;
DROP INDEX x_mention_fifo;
ALTER TABLE channel_receipts RENAME TO previous_receipts;
ALTER TABLE x_mention_inbox RENAME TO previous_mentions;
CREATE TABLE channel_receipts (
 connection_id TEXT NOT NULL REFERENCES channel_connections(id), kind TEXT NOT NULL, event_id TEXT NOT NULL,
 project_id TEXT NOT NULL, work_id TEXT NOT NULL, PRIMARY KEY(connection_id,kind,event_id`+projectKey+`)
);
CREATE TABLE x_mention_inbox (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 connection_id TEXT NOT NULL,
 event_id TEXT NOT NULL,
 project_id TEXT NOT NULL,
 assignment INTEGER NOT NULL,
 expires INTEGER NOT NULL,
 sealed BLOB NOT NULL,
 UNIQUE(connection_id,event_id`+projectKey+`),
 FOREIGN KEY(project_id,connection_id) REFERENCES channel_assignments(project_id,connection_id) ON DELETE CASCADE
);
CREATE INDEX x_mention_fifo ON x_mention_inbox(connection_id,seq);

INSERT INTO channel_receipts SELECT * FROM previous_receipts;
INSERT INTO x_mention_inbox SELECT * FROM previous_mentions;
DROP TABLE previous_receipts;
DROP TABLE previous_mentions;
CREATE TRIGGER x_mention_delivered AFTER INSERT ON channel_receipts WHEN NEW.kind='mention'
BEGIN
 DELETE FROM x_mention_inbox WHERE connection_id=NEW.connection_id AND event_id=NEW.event_id`+projectFilter+`;
END;

-- Renewing consent fences the listener via its lease. Keep queued work only
-- for the same active identity with mention intake still enabled.
CREATE TRIGGER x_mention_retire AFTER UPDATE OF revision ON channel_connections
WHEN OLD.provider='x' AND OLD.revision<>NEW.revision AND (
 NOT OLD.enabled OR NOT NEW.enabled OR OLD.provider<>NEW.provider
 OR OLD.account<>NEW.account OR OLD.scope<>NEW.scope
 OR OLD.owner_kind<>NEW.owner_kind OR OLD.owner_id<>NEW.owner_id
 OR OLD.credential_ref<>NEW.credential_ref
 OR CASE WHEN json_valid(NEW.config) THEN json_extract(NEW.config,'$.Intake') END IS NOT 1
)
BEGIN
 DELETE FROM x_mention_inbox WHERE connection_id=NEW.id;
END;

CREATE TRIGGER x_mention_unassign AFTER UPDATE OF grant_revision,active ON channel_assignments
WHEN NEW.provider='x' AND (OLD.grant_revision<>NEW.grant_revision OR NOT NEW.active)
BEGIN
 DELETE FROM x_mention_inbox WHERE connection_id=NEW.connection_id AND project_id=NEW.project_id;
END;`)
	return err
}

// Before 276, even Allow all required a global entry. Freeze that effective
// access in existing managed policies. No mailbox or legacy settings are created.
func upgradeEmailSenders(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT lower(email_address) FROM email_authorized_senders ORDER BY 1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	allowed := map[string]bool{}
	senders := []channel.Member{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if channel.ValidAddress(id) {
			allowed[id] = true
			senders = append(senders, channel.Member{ID: id})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = tx.QueryContext(ctx, `SELECT project_id,rules FROM channel_permissions WHERE provider='email'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	updates := map[string]string{}
	const key = "inbound.sender"
	for rows.Next() {
		var project, raw string
		if err := rows.Scan(&project, &raw); err != nil {
			return err
		}
		var doc channel.Document
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return err
		}
		base := doc[""][key]
		filter := func(list []channel.Member) []channel.Member {
			return slices.DeleteFunc(slices.Clone(list), func(m channel.Member) bool { return m.RunAs != "" || !allowed[m.ID] })
		}
		changed := false
		for id, rules := range doc {
			r, ok := rules[key]
			if !ok {
				continue
			}
			old := r
			switch {
			case r.Mode == "all" || r.Mode == "" && base.Mode == "all":
				if r.Mode == "all" {
					r.Mode = "list"
				}
				if id == "" || base.Mode != "all" || r.Members != nil {
					r.Members = senders
				}
			case id != "" && base.Mode == "all" && r.Mode == "list" && r.Members == nil:
				// This override used the dormant default list, not all global senders.
				r.Members = append([]channel.Member{}, filter(base.Members)...)
			default:
				r.Members = filter(r.Members)
			}
			if old.Mode != r.Mode || (old.Members == nil) != (r.Members == nil) || !slices.Equal(old.Members, r.Members) {
				rules[key] = r
				changed = true
			}
		}
		if changed {
			b, err := json.Marshal(doc)
			if err != nil {
				return err
			}
			updates[project] = string(b)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for project, raw := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE channel_permissions SET rules=?, revision=revision+1 WHERE project_id=? AND provider='email'`, raw, project); err != nil {
			return err
		}
	}
	return nil
}
