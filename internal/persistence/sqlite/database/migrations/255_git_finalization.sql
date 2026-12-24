-- +goose Up
DROP TRIGGER task_pr_completion;
-- +goose StatementBegin
CREATE TRIGGER task_pr_completion AFTER UPDATE OF status ON tasks
WHEN NEW.status!='running' OR OLD.status!='running'
BEGIN
 UPDATE tasks SET git_auto_run='',git_auto_error=CASE WHEN NEW.status='failed' THEN NEW.git_auto_error ELSE '' END WHERE id=NEW.id;
END;
-- +goose StatementEnd
UPDATE task_pull_requests SET needs_republish=0 WHERE needs_republish!=0;

-- Existing implementation tasks inherit the current published PR node.
UPDATE tasks SET git_auto_action='create_pr', git_auto_trigger='completion',
 auto_merge=0,auto_merge_on_goal_achieved=0,
 merge_target_branch=trim(coalesce(json_extract(pr.config_json,'$.base'),''))
FROM automation_github_issue_task_provenance AS origin
JOIN automations AS a ON a.id=origin.automation_id AND a.project_id=origin.project_id
JOIN automation_nodes AS impl ON impl.version_id=a.published_version_id AND impl.automation_id=a.id AND impl.node_key=origin.implementation_node_key
JOIN automation_edges AS edge ON edge.version_id=impl.version_id AND edge.source_node_id=impl.id
JOIN automation_nodes AS pr ON pr.version_id=edge.version_id AND pr.id=edge.target_node_id AND pr.role='open_pull_request'
WHERE tasks.id=origin.task_id AND tasks.project_id=origin.project_id;

-- Only replace the built-in publication directives, preserving user instructions.
UPDATE tasks SET prompt=replace(prompt,'so it implements the issue and opens/reuses a PR with `github_open_pull_request` when done.','so it implements and validates the issue.') WHERE created_via LIKE 'automation:%' AND instr(prompt,'github_open_pull_request')>0;
UPDATE tasks SET prompt=replace(prompt,'When implementation work is complete in a task branch, use `github_open_pull_request` for that task and include issue metadata so the task PR record stays linked. Do not use local `git push` or GitHub CLI as a fallback if the tool fails; report the tool error so GitHub token/API publication can be fixed.','OpenVibely automatically publishes implementation changes for human review.') WHERE created_via LIKE 'automation:%' AND instr(prompt,'github_open_pull_request')>0;
UPDATE tasks SET prompt=replace(prompt,'and use github_open_pull_request to open or reuse the reviewable pull request when implementation is complete. Supply pr_body with a concise factual Markdown summary of the changes and validation, followed by Closes #<source issue number>.','and summarize the changes and validation results for automatic publication.') WHERE created_via LIKE 'automation:%' AND instr(prompt,'github_open_pull_request')>0;
-- The generated handoff included a variable base and draft flag. Preserve
-- instructions above it while retiring the old tool call.
UPDATE tasks SET prompt=substr(prompt,1,instr(prompt,'After implementation and validation, call github_open_pull_request for this task and source issue')-1)
 || 'OpenVibely publishes the PR automatically for human review.'
WHERE id IN (SELECT task_id FROM automation_github_issue_task_provenance)
 AND instr(prompt,'After implementation and validation, call github_open_pull_request for this task and source issue')>0
 AND prompt LIKE '%Human review and merge remain authoritative.';
-- Saved custom inbox prompts embed the publication handoff before the approval rules.
UPDATE tasks SET prompt=replace(prompt,
 'After the implementation and validation are complete, call github_open_pull_request exactly once for this task and its source issue. Use base "',
 'After validation, OpenVibely publishes the PR automatically using base "')
WHERE created_via LIKE 'automation:%' AND instr(prompt,'call github_open_pull_request exactly once')>0;
-- +goose Down
DROP TRIGGER task_pr_completion;
-- +goose StatementBegin
CREATE TRIGGER task_pr_completion AFTER UPDATE OF status ON tasks WHEN NEW.status!='completed' AND NEW.git_auto_run!=''
BEGIN
 UPDATE tasks SET git_auto_run='',git_auto_error='' WHERE id=NEW.id;
END;
-- +goose StatementEnd
