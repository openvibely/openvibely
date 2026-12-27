package sqlite

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestListRecentExecutionsPreview(t *testing.T) {
	db, repo, owner := conversationTestRepo(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	check := func() {
		t.Helper()
		full, err := repo.GetDisplayExecution(ctx, owner.ExecutionID)
		require.NoError(t, err)
		rows, err := NewUpcomingRepo(db).ListRecentExecutions(ctx, "default", time.Unix(0, 0))
		require.NoError(t, err)
		require.Len(t, rows, 1)
		want := []rune(full.Output)
		require.Equal(t, string(want[:min(len(want), historyOutputPreviewLen)]), rows[0].Execution.Output)
	}
	check()
	require.NoError(t, repo.AppendOutput(ctx, owner.ExecutionID, "stream only"))
	check()
	require.NoError(t, repo.FinalizeOutput(ctx, owner.ExecutionID, "intro é\n"))
	tool := conversationChange("tool", "tool", `{"type":"tool_result","name":"bash","prefix":"[Tool bash done]\n","text":"x[&","suffix":"[/Tool]\n"}`)
	tool.Position = 1
	saved, err := repo.AppendConversationChanges(ctx, owner, []models.ConversationChange{tool})
	require.NoError(t, err)
	delta := conversationChange("delta", "tool", `{"text":"[y&世"}`)
	delta.Position, delta.Operation, delta.PreviousRevision = 1, models.ConversationAppend, saved[0].Sequence
	_, err = repo.AppendConversationChanges(ctx, owner, []models.ConversationChange{delta})
	require.NoError(t, err)
	require.NoError(t, repo.AppendOutput(ctx, owner.ExecutionID, "stream 世界"))
	check()
	for i, text := range []string{strings.Repeat("世", 135), "short", "fifth", strings.Repeat("🙂", 500)} {
		id := fmt.Sprintf("msg-%d", i)
		change := conversationChange(id, id, `{"type":"text","text":"`+text+`"}`)
		change.Position = int64(2 + i)
		_, err := repo.AppendConversationChanges(ctx, owner, []models.ConversationChange{change})
		require.NoError(t, err)
		check()
	}
	// A large early item covers the preview even with a pending stream suffix.
	early := conversationChange("early", "a", `{"type":"thinking","text":"`+strings.Repeat("💡", 500)+`"}`)
	_, err = repo.AppendConversationChanges(ctx, owner, []models.ConversationChange{early})
	require.NoError(t, err)
	check()

	// A disconnected reader must not prevent the next request from succeeding.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = NewUpcomingRepo(db).ListRecentExecutions(canceled, "default", time.Unix(0, 0))
	require.ErrorIs(t, err, context.Canceled)
	check()
}

// Each history page has 100 previews. The larger fixtures alternate short
// tool calls and 2 KiB results, as in a long agent session.
func BenchmarkHistoryPreview(b *testing.B) {
	for _, items := range []int{1, 128, 512} {
		b.Run(fmt.Sprintf("items%d", items), func(b *testing.B) {
			db := testutil.NewTestDB(b)
			_, err := db.Exec(`
INSERT INTO tasks(id,project_id,title,status) VALUES ('hist','default','History','completed');
WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<100)
INSERT INTO executions(id,task_id,status,started_at,completed_at,history_order)
SELECT 'hist'||x,'hist','completed','2026-09-01 10:00:00','2026-09-01 11:00:00',x FROM n;`)
			require.NoError(b, err)
			_, err = db.Exec(`
WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<?)
INSERT INTO conversation_items(execution_id,generation,lane,item_id,position,operation,payload,mutation_id)
SELECT id,0,'display','display:'||x,x,'put',
 CASE WHEN ?=1 THEN json_object('type','text','text',hex(zeroblob(1024)))
 WHEN x%2=1 THEN json_object('type','using','name','bash','prefix','[Using tool: bash]')
 ELSE json_object('type','tool_result','name','bash','prefix','[Tool bash done]','text',hex(zeroblob(1024)),'suffix','[/Tool]') END,
 'fixture'||x FROM executions CROSS JOIN n WHERE task_id='hist'`, items, items)
			require.NoError(b, err)
			_, err = db.Exec(`UPDATE conversation_items SET snapshot_sequence=sequence WHERE mutation_id LIKE 'fixture%'`)
			require.NoError(b, err)
			repo := NewUpcomingRepo(db)
			ctx := persistence.WithMaintenanceOrg(b.Context(), models.DefaultOrgID)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rows, err := repo.ListRecentExecutions(ctx, "default", time.Unix(0, 0))
				if err != nil || len(rows) != 100 || len(rows[0].Execution.Output) != historyOutputPreviewLen {
					b.Fatalf("unexpected previews: rows=%d err=%v", len(rows), err)
				}
			}
		})
	}
}
