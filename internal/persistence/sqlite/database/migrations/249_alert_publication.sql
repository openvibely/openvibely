-- +goose Up
-- NULL preserves the original implementation approval contract.
ALTER TABLE alerts ADD COLUMN publication_json TEXT CHECK(publication_json IS NULL OR json_valid(publication_json));
CREATE INDEX alerts_publication_ready ON alerts(project_id,decision_state,processing_state) WHERE publication_json IS NOT NULL;

-- +goose StatementBegin
CREATE TRIGGER invalidate_removed_publication BEFORE DELETE ON automation_versions
BEGIN
    UPDATE alerts SET processing_state='failed', decision_state='dismissed',
        processing_error='Source automation removed or replaced. Review a new proposal.',
        decided_at=CURRENT_TIMESTAMP, updated_at=CURRENT_TIMESTAMP
    WHERE project_id=OLD.project_id AND publication_json IS NOT NULL
        AND json_extract(publication_json,'$.version_id')=OLD.id
        AND decision_state IN ('pending','approved') AND processing_state='unclaimed';
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER invalidate_removed_publication;
DROP INDEX alerts_publication_ready;
ALTER TABLE alerts DROP COLUMN publication_json;
