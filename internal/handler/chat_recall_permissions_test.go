package handler

import (
	"context"
	"encoding/json"
	"testing"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

// Permission-read failures previously appeared only incidentally when chat
// cancellation raced with SQLite reads in the broad route test.
func TestChatRecallPermissionReadCancellationFailsClosed(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	project.RepoPath = t.TempDir()
	project.SkillMemoryPermissions = &models.SkillMemoryPermissions{ReadSkills: true, ReadMemories: true}
	require.NoError(t, tc.stores.Projects.Update(targetOwnerContext(t), project))
	worker := service.NewWorkerService(nil, 0, tc.stores.Projects)
	task := models.Task{ProjectID: project.ID}

	turn := worker.PrepareRecallOnlyLifecycleTurn(targetOwnerContext(t), task)
	tools := llmcontracts.RuntimeToolsFromContext(turn.Ctx)
	allowed, handled := tools.Filter("memory_view")
	require.True(t, handled)
	require.True(t, allowed, "available permissions should allow memory_view")

	cancelled, cancel := context.WithCancel(targetOwnerContext(t))
	cancel()
	turn = worker.PrepareRecallOnlyLifecycleTurn(cancelled, task)
	tools = llmcontracts.RuntimeToolsFromContext(turn.Ctx)
	for _, name := range []string{"skill_view", "memory_view"} {
		allowed, handled := tools.Filter(name)
		require.True(t, handled)
		require.False(t, allowed, "failed permission reads must hide %s", name)
		_, handled, denied, err := tools.Executor(cancelled, name, json.RawMessage(`{}`))
		require.True(t, handled)
		require.True(t, denied)
		require.ErrorIs(t, err, context.Canceled)
	}
}
