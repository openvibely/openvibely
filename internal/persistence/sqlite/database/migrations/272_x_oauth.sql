-- +goose Up
CREATE TABLE x_apps (
    client TEXT PRIMARY KEY,
    owner TEXT NOT NULL,
    sealed BLOB NOT NULL,
    cap INTEGER NOT NULL
);
CREATE TABLE x_grants (
    connection TEXT PRIMARY KEY REFERENCES channel_connections(id),
    client TEXT NOT NULL REFERENCES x_apps(client),
    sealed BLOB NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    cap INTEGER NOT NULL,
    estimate INTEGER NOT NULL,
    subscription TEXT NOT NULL DEFAULT '',
    last_gap INTEGER NOT NULL DEFAULT 0,
    problem TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX x_active_identity ON channel_connections(account)
    WHERE provider='x' AND credential_ref='x_grants' AND enabled;

CREATE TABLE x_cost (
    client TEXT NOT NULL,
    connection TEXT NOT NULL,
    at INTEGER NOT NULL DEFAULT(unixepoch()),
    amount INTEGER NOT NULL
);
CREATE INDEX x_cost_window ON x_cost(client,at);
CREATE INDEX x_cost_account ON x_cost(connection,at);

CREATE TABLE x_effects (
    key TEXT PRIMARY KEY,
    connection TEXT NOT NULL,
    at INTEGER NOT NULL DEFAULT(unixepoch()),
    outcome TEXT NOT NULL DEFAULT 'unknown',
    fingerprint TEXT,
    reply_key TEXT,
    project_id TEXT,
    operation TEXT,
    attempt TEXT
);
CREATE INDEX x_effects_fingerprint ON x_effects(fingerprint);
CREATE UNIQUE INDEX x_effects_reply ON x_effects(reply_key) WHERE reply_key IS NOT NULL;

-- Empty account denotes an app-level limit for this endpoint. OAuth calls
-- can be throttled before the app or its first grant is committed.
CREATE TABLE x_rate_limits (
    client TEXT NOT NULL,
    account TEXT NOT NULL,
    endpoint TEXT NOT NULL,
    until INTEGER NOT NULL,
    PRIMARY KEY (client, account, endpoint)
);

CREATE TABLE channel_refresh_leases (
    connection TEXT PRIMARY KEY REFERENCES channel_connections(id) ON DELETE CASCADE,
    owner TEXT NOT NULL,
    expires INTEGER NOT NULL
);

CREATE TABLE x_mention_inbox (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 connection_id TEXT NOT NULL,
 event_id TEXT NOT NULL,
 project_id TEXT NOT NULL,
 assignment INTEGER NOT NULL,
 expires INTEGER NOT NULL,
 sealed BLOB NOT NULL,
 UNIQUE(connection_id,event_id),
 FOREIGN KEY(project_id,connection_id) REFERENCES channel_assignments(project_id,connection_id) ON DELETE CASCADE
);
CREATE INDEX x_mention_fifo ON x_mention_inbox(connection_id,seq);

-- Receipt and work commit together, including when fallback polling wins.
-- +goose StatementBegin
CREATE TRIGGER x_mention_delivered AFTER INSERT ON channel_receipts WHEN NEW.kind='mention'
BEGIN
 DELETE FROM x_mention_inbox WHERE connection_id=NEW.connection_id AND event_id=NEW.event_id;
END;
-- +goose StatementEnd

-- Renewing consent fences the listener via its lease. Keep queued work only
-- for the same active identity with mention intake still enabled.
-- +goose StatementBegin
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
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER x_mention_unassign AFTER UPDATE OF grant_revision,active ON channel_assignments
WHEN NEW.provider='x' AND (OLD.grant_revision<>NEW.grant_revision OR NOT NEW.active)
BEGIN
 DELETE FROM x_mention_inbox WHERE connection_id=NEW.connection_id AND project_id=NEW.project_id;
END;
-- +goose StatementEnd

-- One file per media review. Its owner is the alert, not a task or chat.
CREATE TABLE alert_attachments (
 alert_id TEXT PRIMARY KEY REFERENCES alerts(id) ON DELETE CASCADE,
 file_name TEXT NOT NULL, media_type TEXT NOT NULL, file_size INTEGER NOT NULL,
 digest TEXT NOT NULL
);

-- Keep the ID even if the Alert is deleted. Missing approval must fail closed.
ALTER TABLE channel_deliveries ADD COLUMN review_id TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX channel_delivery_review ON channel_deliveries(review_id) WHERE review_id<>'';

-- Keep the original reviewed payload and policy immutable. These revisions
-- advance only when the pending action still requires the same approval.
ALTER TABLE channel_reviews ADD COLUMN x_connection_revision INTEGER;
ALTER TABLE channel_reviews ADD COLUMN x_policy_revision INTEGER;

-- +goose Down
ALTER TABLE channel_reviews DROP COLUMN x_policy_revision;
ALTER TABLE channel_reviews DROP COLUMN x_connection_revision;

UPDATE channel_deliveries SET state='blocked' WHERE review_id<>'' AND state IN ('queued','retry');
DROP INDEX channel_delivery_review;
ALTER TABLE channel_deliveries DROP COLUMN review_id;

DROP TABLE alert_attachments;

DROP TRIGGER x_mention_unassign;
DROP TRIGGER x_mention_retire;
DROP TRIGGER x_mention_delivered;
DROP TABLE x_mention_inbox;

DROP TABLE channel_refresh_leases;
DROP TABLE x_rate_limits;
DROP INDEX x_active_identity;
DROP TABLE x_effects;
DROP TABLE x_cost;
DROP TABLE x_grants;
DROP TABLE x_apps;
