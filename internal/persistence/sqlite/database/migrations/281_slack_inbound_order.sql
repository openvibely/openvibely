-- +goose Up
-- Slack stores team|channel|message_ts|sender as the event ID. A root's
-- reply target is its own timestamp. Derive this for existing retries too,
-- without changing the thread used for replies and root-to-reply ordering.
ALTER TABLE channel_inbound_events ADD COLUMN slack_root INTEGER GENERATED ALWAYS AS (
 CASE WHEN json_valid(origin) THEN
   origin->>'Provider' = 'slack' AND thread <> '' AND
   event_id = (origin->>'Scope') || '|' || conversation || '|' || thread || '|' || (origin->>'Sender')
 ELSE 0 END
) VIRTUAL;

-- +goose Down
ALTER TABLE channel_inbound_events DROP COLUMN slack_root;
