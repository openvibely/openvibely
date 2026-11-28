-- +goose Up
-- Keep terminal history out of the dequeue walk. The trailing columns let
-- eligibility be checked in the index without fetching each skipped live lease.
-- Retain the existing status index for submitted/terminal recovery queries.
CREATE INDEX idx_automation_dispatch_order ON automation_dispatch_outbox
    (next_attempt_at, created_at, id, status, claim_expires_at)
    WHERE status IN ('pending', 'processing');

-- +goose Down
DROP INDEX idx_automation_dispatch_order;
