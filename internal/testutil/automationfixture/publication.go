package automationfixture

import "github.com/openvibely/openvibely/internal/models"

// Publication returns a minimal custom graph with an unconfigured target.
func Publication() models.AutomationDraftCandidate {
	schedule := func() map[string]any {
		return map[string]any{"prompt": "Test dispatch", "category": "scheduled", "priority": 2, "run_at": "12:00", "repeat_type": "daily", "repeat_interval": 1, "enabled": true, "clear_context_on_start": true}
	}
	c := models.AutomationDraftCandidate{SchemaVersion: 1, Name: "Publication test", AutomationType: "custom", AdapterKey: "custom", Nodes: []models.AutomationDraftNode{
		{Key: "schedule", Name: "Trigger", Type: "trigger", Role: "fixed_schedule", Config: schedule()},
		{Key: "draft", Name: "Test task", Type: "agent_task", Role: "task", Config: map[string]any{"category": "active", "priority": 2, "prompt": "Prepare a test notice."}},
		{Key: "proposal", Name: "Notice", Type: "action", Role: "create_notification", Config: map[string]any{"notification_type": "publication", "instructions": "Request review."}},
		{Key: "review", Name: "Decision", Type: "human_gate", Role: "native_approval", Config: map[string]any{"approval_method": "native_alert"}},
		{Key: "inbox", Name: "Inbox", Type: "trigger", Role: "native_inbox", Config: schedule()},
		{Key: "publish", Name: "Send", Type: "action", Role: "publish_to_channel", Config: map[string]any{"destination": ""}},
		{Key: "done", Name: "Done", Type: "outcome", Role: "completed", Config: map[string]any{}},
	}}
	c.Nodes[0].Config["handoff_only"] = true
	for i, node := range c.Nodes[1:] {
		from := c.Nodes[i].Key
		edge := models.AutomationDraftEdge{Key: from + "_to_" + node.Key, From: from, To: node.Key, FromPort: "right", ToPort: "left", Condition: map[string]any{}}
		if from == "review" {
			edge.Condition["state"] = "approved"
		}
		c.Edges = append(c.Edges, edge)
	}
	return c
}
