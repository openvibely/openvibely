-- +goose Up
CREATE TABLE IF NOT EXISTS channel_inbound_events (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE DEFAULT (lower(hex(randomblob(16)))),
 connection_id TEXT NOT NULL, event_id TEXT NOT NULL, project_id TEXT NOT NULL,
 origin TEXT NOT NULL, conversation TEXT NOT NULL, thread TEXT NOT NULL, payload BLOB,
 status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','processing','accepted','failed','dismissed')),
 reason TEXT NOT NULL DEFAULT '', attempts INTEGER NOT NULL DEFAULT 0,
 received INTEGER NOT NULL DEFAULT (unixepoch()), updated INTEGER NOT NULL DEFAULT (unixepoch()),
 due INTEGER NOT NULL DEFAULT (unixepoch()), claim TEXT NOT NULL DEFAULT '', lease TEXT NOT NULL DEFAULT '',
 version INTEGER NOT NULL DEFAULT 1, retryable INTEGER NOT NULL DEFAULT 1,
 -- Slack root messages use their own timestamp as the reply target.
 slack_root INTEGER GENERATED ALWAYS AS (
 CASE WHEN json_valid(origin) THEN
   origin->>'Provider' = 'slack' AND thread <> '' AND
   event_id = (origin->>'Scope') || '|' || conversation || '|' || thread || '|' || (origin->>'Sender')
 ELSE 0 END
) VIRTUAL,
 UNIQUE(connection_id,event_id,project_id),
 FOREIGN KEY(connection_id,event_id) REFERENCES channel_bot_events(connection_id,event_id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,connection_id) REFERENCES channel_assignments(project_id,connection_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS inbound_due ON channel_inbound_events(connection_id,status,due);
CREATE INDEX IF NOT EXISTS inbound_order ON channel_inbound_events(connection_id,project_id,conversation,thread,seq) WHERE status IN ('pending','processing');
CREATE INDEX IF NOT EXISTS inbound_project ON channel_inbound_events(project_id,status,updated);

-- A downgrade can only run the old Telegram retries. Recover the other
-- records on re-upgrade if the original admission and assignment still exist.
CREATE TABLE IF NOT EXISTS inbound_280_backup AS SELECT * FROM channel_inbound_events WHERE 0;
-- SQLite computes slack_root on restore. Copy only writable columns.
INSERT OR IGNORE INTO channel_inbound_events
 SELECT b.seq,b.id,b.connection_id,b.event_id,b.project_id,b.origin,b.conversation,b.thread,b.payload,
        b.status,b.reason,b.attempts,b.received,b.updated,b.due,b.claim,b.lease,b.version,b.retryable
 FROM inbound_280_backup b
 JOIN channel_bot_events USING(connection_id,event_id) JOIN channel_assignments USING(connection_id,project_id);
DROP TABLE inbound_280_backup;

-- 279 had no intake timestamp. Start the age window at upgrade, keeping the
-- original due time. Never infer a principal or grant from today's settings.
WITH candidates AS (
 SELECT t.*, (SELECT CASE WHEN count(*)=1 THEN j.value END
   FROM json_each(CASE WHEN json_valid(CAST(b.origins AS TEXT)) THEN CAST(b.origins AS TEXT) ELSE '[]' END) j
   WHERE CASE WHEN j.type='object' THEN j.value->>'Project'=t.project_id END) AS o,
   EXISTS(SELECT 1 FROM channel_receipts r WHERE r.connection_id=t.connection_id AND r.event_id=t.event_id AND r.project_id=t.project_id AND r.kind='message') AS done
 FROM telegram_retries t JOIN channel_bot_events b USING(connection_id,event_id)
), checked AS (
 SELECT *, coalesce(o->>'ConnectionID'=connection_id AND o->>'Provider'='telegram' AND o->>'Assignment'>0
 AND o->>'Principal'<>'' AND o->>'Sender'<>'' AND o->>'Conversation'<>'' AND json_valid(CAST(payload AS TEXT)),0) AS valid FROM candidates
)
INSERT INTO channel_inbound_events(connection_id,event_id,project_id,origin,conversation,thread,payload,status,reason,attempts,due,retryable)
 SELECT connection_id,event_id,project_id,coalesce(o,'{}'),coalesce(o->>'Conversation',''),coalesce(o->>'Parent',''),
 CASE WHEN NOT done THEN payload END, CASE WHEN done THEN 'accepted' WHEN valid THEN 'pending' ELSE 'failed' END,
 CASE WHEN valid THEN reason ELSE 'invalid original admission' END,attempts,due,valid FROM checked
 WHERE true ORDER BY connection_id,CAST(event_id AS INTEGER),project_id
 ON CONFLICT(connection_id,event_id,project_id) DO NOTHING;
DELETE FROM telegram_retries;
UPDATE channel_inbound_events AS i SET status='accepted',payload=NULL,claim='',lease=''
 WHERE EXISTS(SELECT 1 FROM channel_receipts r WHERE r.connection_id=i.connection_id AND r.event_id=i.event_id AND r.project_id=i.project_id AND r.kind='message');

-- +goose Down
-- A downgrade cannot represent the other providers. Preserve the queue for
-- re-upgrade, and restore only unfinished, unclaimed Telegram work.
INSERT OR IGNORE INTO telegram_retries(connection_id,event_id,project_id,payload,reason,attempts,due)
 SELECT connection_id,event_id,project_id,payload,reason,attempts,due FROM channel_inbound_events
 WHERE origin->>'Provider'='telegram' AND status='pending';
CREATE TABLE inbound_280_backup AS SELECT * FROM channel_inbound_events;
DROP TABLE channel_inbound_events;
