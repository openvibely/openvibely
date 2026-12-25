-- +goose Up
DROP TRIGGER x_mention_retire;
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

-- +goose Down
DROP TRIGGER x_mention_retire;
-- +goose StatementBegin
CREATE TRIGGER x_mention_retire AFTER UPDATE OF revision ON channel_connections
WHEN NEW.provider='x' AND OLD.revision<>NEW.revision
BEGIN
 DELETE FROM x_mention_inbox WHERE connection_id=NEW.id;
END;
-- +goose StatementEnd
