-- +goose Up
-- Freeze even an empty admission set. A redelivery may finish previously
-- admitted projects, but cannot gain recipients from a later assignment.
CREATE TABLE channel_bot_events (
 connection_id TEXT NOT NULL REFERENCES channel_connections(id),
 event_id TEXT NOT NULL,
 origins BLOB NOT NULL,
 PRIMARY KEY(connection_id,event_id)
);

CREATE TABLE channel_inbound_events (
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
CREATE INDEX inbound_due ON channel_inbound_events(connection_id,status,due);
CREATE INDEX inbound_order ON channel_inbound_events(connection_id,project_id,conversation,thread,seq) WHERE status IN ('pending','processing');
CREATE INDEX inbound_project ON channel_inbound_events(project_id,status,updated);

-- +goose Down
DROP TABLE channel_inbound_events;
DROP TABLE channel_bot_events;
