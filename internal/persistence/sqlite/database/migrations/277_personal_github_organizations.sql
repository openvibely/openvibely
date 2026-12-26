-- +goose Up
-- Personal GitHub tokens belong to an organization and user. Shared installations
-- and polling identities still require installation-wide uniqueness.
DROP INDEX channel_installation;
CREATE UNIQUE INDEX channel_installation ON channel_connections(
    provider, scope, account,
    CASE WHEN provider='github' AND owner_kind='user' THEN org_id ELSE '' END
) WHERE account<>'' AND enabled=1;

-- +goose Down
-- A conflict aborts the transaction without disabling either organization's account.
DROP INDEX channel_installation;
CREATE UNIQUE INDEX channel_installation ON channel_connections(provider,scope,account)
WHERE account<>'' AND enabled=1;
