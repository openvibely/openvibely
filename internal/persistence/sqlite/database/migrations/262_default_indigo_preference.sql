-- +goose Up
-- Move existing users of the former default to Indigo once. Later Carbon
-- selections retain the same openvibely-dark ID and are not rewritten.
UPDATE app_settings SET value = 'openvibely-indigo'
WHERE key = 'ui.theme' AND trim(value) IN ('openvibely-dark', 'dark', 'openvibely-layered');

-- +goose Down
-- User preferences cannot be safely reversed: Indigo may be an explicit choice.
SELECT 1;
