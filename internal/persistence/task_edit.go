package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
)

var ErrTaskEditConflict = errors.New("This task changed since you opened it. Your edits are still here. Copy them before reloading.")

// TaskSettingsFingerprint covers the values the form can replace. Do not include
// execution state, timestamps or board order. Remote picker IDs are qualified
// on the client but stored unqualified on the task's owning server.
func TaskSettingsFingerprint(t *models.Task, goal *models.TaskGoal) string {
	_, model, _ := remoteid.Split(t.ModelChoice())
	var agent, objective string
	if t.AgentDefinitionID != nil {
		_, agent, _ = remoteid.Split(*t.AgentDefinitionID)
	}
	active := false
	if goal != nil && goal.Status != models.TaskGoalStatusCleared {
		objective, active = goal.Objective, goal.Status == models.TaskGoalStatusActive
	}
	data, _ := json.Marshal([]any{t.Title, t.Prompt, t.Category, t.Location(), t.Priority, t.Tag, model, agent, t.GitAutoAction, t.GitAutoTrigger, t.AutoPRTargetURL, t.MergeTargetBranch, objective, active})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

type taskEditKey struct{ id string }

// WithTaskEditBase carries the browser's original settings hash or prompt from
// the owning server's action to the matching SQLite write only.
func WithTaskEditBase(ctx context.Context, id, base string) context.Context {
	return context.WithValue(ctx, taskEditKey{id}, base)
}

func TaskEditBase(ctx context.Context, id string) (string, bool) {
	base, ok := ctx.Value(taskEditKey{id}).(string)
	return base, ok
}

// LockTaskSettings serializes form saves with the category and goal actions
// that also write those fields. Use a separate key because changing category
// can itself acquire the task lifecycle lock.
func LockTaskSettings(id string) func() {
	return LockTaskLifecycle("settings:" + id)
}
