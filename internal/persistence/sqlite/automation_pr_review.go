package sqlite

import (
	"context"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// RestorePullRequestReview reverses only the current failure caused by closing
// this task's PR. Check and transition under the same lock as other projections.
func (r *AutomationRepo) RestorePullRequestReview(ctx context.Context, projectID, taskID, resourceID string) error {
	type closure struct {
		binding                   models.AutomationBinding
		transitionID, activityKey string
	}
	var failures []closure
	err := withImmediateTx(ctx, r.db, func(exec sqlExecutor) error {
		rows, err := exec.QueryContext(ctx, `SELECT a.automation_id, a.version_id, a.node_id, a.work_item_id,
   COALESCE(a.invocation_id,''), tr.id, a.activity_key
   FROM automation_activity_resources pr
   JOIN automation_activities a ON a.id = pr.activity_id
   JOIN automation_activity_resources task ON task.activity_id = a.id AND task.resource_type = 'task' AND task.resource_id = ?
   JOIN automation_work_items w ON w.id = a.work_item_id AND w.status = 'failed'
   JOIN automation_work_item_positions p ON p.work_item_id = w.id AND p.node_id = a.node_id AND p.state = 'failed'
   JOIN automation_transitions tr ON tr.rowid = (SELECT MAX(t.rowid) FROM automation_transitions t WHERE t.work_item_id = w.id)
   WHERE a.project_id = ? AND pr.resource_type = 'pull_request' AND pr.resource_id = ? COLLATE NOCASE
    AND a.activity_type = 'pull_request_state' AND a.status = 'failed'
    AND a.activity_key = pr.resource_id || ':state:closed'
    AND tr.activity_id = a.id AND tr.state = 'failed' AND tr.to_node_id = p.node_id
    AND NOT EXISTS (SELECT 1 FROM automation_work_item_positions other WHERE other.work_item_id = w.id
     AND other.node_id <> p.node_id AND other.state IN ('failed','blocked'))`, taskID, projectID, resourceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var f closure
			b := &f.binding
			if err := rows.Scan(&b.AutomationID, &b.VersionID, &b.NodeID, &b.WorkItemID, &b.InvocationID, &f.transitionID, &f.activityKey); err != nil {
				return err
			}
			failures = append(failures, f)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, f := range failures {
			b := f.binding
			// Complete the failed activity so it also disappears from live failure counts.
			_, _, err := recordProjectionEventWithExecutor(ctx, exec, persistence.AutomationProjectionEvent{
				Context: models.AutomationContext{ProjectID: projectID}, Binding: b,
				ActivityKey: f.activityKey, ActivityType: "pull_request_state", ActivityStatus: models.AutomationActivityCompleted,
				EventKey: f.activityKey + ":reopened:" + f.transitionID, FromNodeID: b.NodeID, ToNodeID: b.NodeID, Transition: models.AutomationTransitionWaiting,
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, f := range failures {
		if _, err := r.RecomputeAutomationHealth(ctx, projectID, f.binding.AutomationID, time.Now().UTC()); err != nil {
			return err
		}
		r.PublishInvalidation(events.AutomationTransitionCreated, projectID, f.binding)
	}
	return nil
}
