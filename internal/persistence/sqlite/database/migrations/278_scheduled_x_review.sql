-- +goose Up
-- Keep the ID even if the Alert is deleted. Missing approval must fail closed.
ALTER TABLE channel_deliveries ADD COLUMN review_id TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX channel_delivery_review ON channel_deliveries(review_id) WHERE review_id<>'';

-- +goose Down
UPDATE channel_deliveries SET state='blocked' WHERE review_id<>'' AND state IN ('queued','retry');
DROP INDEX channel_delivery_review;
ALTER TABLE channel_deliveries DROP COLUMN review_id;
