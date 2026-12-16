-- +goose Up
-- Snapshot the model regular tasks would use on upgrade. Tasks with no
-- configured models can still be created and assigned a model later.
UPDATE tasks SET agent_id = COALESCE(
    (SELECT default_agent_config_id FROM projects WHERE id = tasks.project_id),
    (SELECT id FROM agent_configs WHERE is_default=1 OR (discovery_visible=1 AND model!='pending-discovery') ORDER BY is_default DESC, name, id LIMIT 1)
)
WHERE model_selection = 'default' AND agent_id IS NULL
  AND COALESCE(swarm_role, '') = '' AND category NOT IN ('chat', 'page_chat');

-- +goose Down
-- Pinned IDs remain valid explicit selections on the previous schema.
SELECT 1;
