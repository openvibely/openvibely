package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/internal/transcript"
	"github.com/stretchr/testify/require"
)

func TestExecutionReplaySuffix(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewExecutionRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "replay", Category: models.CategoryBacklog, Status: models.StatusPending}
	require.NoError(t, NewTaskRepo(db, nil).Create(ctx, task))
	ex := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, repo.Create(ctx, ex))
	require.NoError(t, repo.FinalizeOutput(ctx, ex.ID, "hé"))
	for _, chunk := range []string{"llo", "世界", "!"} {
		require.NoError(t, repo.AppendOutput(ctx, ex.ID, chunk))
	}
	full := "héllo世界!"
	for offset := 0; offset <= len(full); offset++ {
		got, err := repo.ReadOutputAfter(ctx, ex.ID, offset)
		require.NoError(t, err)
		require.Equal(t, len(full), got.Total)
		require.Equal(t, full[got.Start:], got.Output)
		expectedStart := offset
		for expectedStart > 0 && expectedStart < len(full) && !utf8.RuneStart(full[expectedStart]) {
			expectedStart--
		}
		require.Equal(t, expectedStart, got.Start)
	}
	got, err := repo.ReadOutputAfter(ctx, ex.ID, len(full)+20)
	require.NoError(t, err)
	require.Empty(t, got.Output)
	require.NoError(t, repo.Complete(ctx, ex.ID, models.ExecCompleted, "short", "", 0, 0))
	got, err = repo.ReadOutputAfter(ctx, ex.ID, len(full))
	require.NoError(t, err)
	require.Equal(t, 0, got.Start)
	require.Equal(t, "short", got.Output)
	require.Equal(t, 5, got.Total)
	got, err = repo.ReadOutputAfter(ctx, "missing", 0)
	require.NoError(t, err)
	require.Nil(t, got)
}

func BenchmarkExecutionReplayTail(b *testing.B) {
	db := testutil.NewTestDB(b)
	repo := NewExecutionRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "replay benchmark", Category: models.CategoryBacklog, Status: models.StatusPending}
	require.NoError(b, NewTaskRepo(db, nil).Create(ctx, task))
	ex := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(b, repo.Create(ctx, ex))
	chunk := strings.Repeat("x", 8192)
	for i := 0; i < 128; i++ {
		require.NoError(b, repo.AppendOutput(ctx, ex.ID, chunk))
	}
	require.NoError(b, repo.AppendOutput(ctx, ex.ID, strings.Repeat("y", 100)))
	b.Run("full_read", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, err := repo.GetByID(ctx, ex.ID)
			if err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("missing_100_bytes", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			got, err := repo.ReadOutputAfter(ctx, ex.ID, 1024*1024)
			if err != nil {
				b.Fatal(err)
			}
			if len(got.Output) != 100 {
				b.Fatal(len(got.Output))
			}
		}
	})
}

func TestExecutionReplayTailMatchesProjection(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewExecutionRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "replay projection", Category: models.CategoryBacklog, Status: models.StatusPending}
	require.NoError(t, NewTaskRepo(db, nil).Create(ctx, task))
	ex := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, repo.Create(ctx, ex))
	owner := models.ConversationOwner{ExecutionID: ex.ID}
	check := func() {
		t.Helper()
		got, err := repo.GetByID(ctx, ex.ID)
		require.NoError(t, err)
		full := got.Output
		for offset := 0; offset <= len(full); offset++ {
			tail, err := repo.ReadOutputAfter(ctx, ex.ID, offset)
			require.NoError(t, err)
			require.Equal(t, len(full), tail.Total)
			require.Equal(t, full[tail.Start:], tail.Output, "offset %d", offset)
			require.LessOrEqual(t, tail.Start, offset)
		}
	}
	require.NoError(t, repo.FinalizeOutput(ctx, ex.ID, "intro é\n[Thinking]\nponder\n[/Thinking]\n[Tool bash done]\na &#91;b]\n[/Tool]\n"))
	check()
	// A raw tool result is escaped on projection and its appends are escaped too.
	raw := `{"type":"tool_result","name":"bash","status":"done","text":"x[&","complete":false,"prefix":"[Tool bash done]\n"}`
	saved, err := repo.AppendConversationChanges(ctx, models.ConversationOwner{ExecutionID: ex.ID}, []models.ConversationChange{{ItemID: "display:000000000100", Position: 100, Lane: models.ConversationDisplay, Operation: models.ConversationPut, Payload: json.RawMessage(raw), MutationID: "tool"}})
	require.NoError(t, err)
	_, err = repo.AppendConversationChanges(ctx, models.ConversationOwner{ExecutionID: ex.ID}, []models.ConversationChange{{ItemID: "display:000000000100", Position: 100, Lane: models.ConversationDisplay, Operation: models.ConversationAppend, Payload: json.RawMessage(`{"text":"[y&世"}`), PreviousRevision: saved[0].Sequence, MutationID: "tool-delta"}})
	require.NoError(t, err)
	check()
	for _, chunk := range []string{"stream ", "世界", "", "!"} {
		require.NoError(t, repo.AppendOutput(ctx, ex.ID, chunk))
	}
	check()
	page, err := repo.ReadConversationPage(ctx, owner, models.ConversationDisplay, 0, -1, "", 100)
	require.NoError(t, err)
	require.Contains(t, string(page.Items[len(page.Items)-1].Payload), `"stream 世界!"`)
	require.NoError(t, repo.Complete(ctx, ex.ID, models.ExecCompleted, "done [Thinking]\nnot a marker", "", 0, 0))
	check()
}

// Superseded revisions are deleted when a put/remove replaces an item; only the
// current snapshot chain remains, so repeated rewrites do not grow storage.
func TestConversationJournalRetentionIsBounded(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewExecutionRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "retention", Category: models.CategoryBacklog, Status: models.StatusPending}
	require.NoError(t, NewTaskRepo(db, nil).Create(ctx, task))
	ex := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, repo.Create(ctx, ex))
	count := func(where string, args ...any) int {
		var n int
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM conversation_items WHERE `+where, args...).Scan(&n))
		return n
	}
	var output strings.Builder
	for round := 0; round < 20; round++ {
		for i := 0; i < 10; i++ {
			chunk := fmt.Sprintf("chunk %d.%d ", round, i)
			output.WriteString(chunk)
			require.NoError(t, repo.AppendOutput(ctx, ex.ID, chunk))
		}
		output.WriteString(fmt.Sprintf("\n[Using tool: bash | step %d]\n", round))
		require.NoError(t, repo.FinalizeOutput(ctx, ex.ID, output.String()))
	}
	require.NoError(t, repo.FinalizeOutput(ctx, ex.ID, output.String()))
	heads := count(`execution_id=? AND lane='display' AND is_current=1 AND operation!='remove'`, ex.ID)
	require.Equal(t, heads, count(`execution_id=? AND lane='display'`, ex.ID), "display journal retains superseded rows")
	got, err := repo.GetByID(ctx, ex.ID)
	require.NoError(t, err)
	require.Equal(t, output.String(), got.Output)

	var history []any
	for i := 0; i < 30; i++ {
		history = append(history, map[string]any{"role": "user", "content": fmt.Sprintf("message %d", i)})
		if i%3 == 0 && i > 0 {
			history[i-1] = map[string]any{"role": "assistant", "content": fmt.Sprintf("edited %d", i)}
		}
		err := transcript.NewRecorder(repo, models.ConversationOwner{ExecutionID: ex.ID}).Save(ctx, transcript.ReplayHeader{Format: "envelope", ItemsKey: "responses_input"}, history)
		require.NoError(t, err)
	}
	replayHeads := count(`execution_id=? AND lane!='display' AND is_current=1`, ex.ID)
	require.Equal(t, replayHeads, count(`execution_id=? AND lane!='display'`, ex.ID), "replay journal retains superseded rows")

	scope := models.ChatCompactionCheckpoint{ScopeType: "task_thread", ScopeID: task.ID}
	for i := 0; i < 10; i++ {
		scope.Summary = fmt.Sprintf("summary %d", i)
		scope.History = []models.Execution{{ID: ex.ID, Output: fmt.Sprintf("output %d", i)}}
		require.NoError(t, repo.UpsertChatCompactionCheckpoint(ctx, scope))
	}
	checkpointHeads := count(`checkpoint_scope_id=? AND is_current=1`, task.ID)
	require.Equal(t, checkpointHeads, count(`checkpoint_scope_id=?`, task.ID), "checkpoint journal retains superseded rows")
	restored, err := repo.GetChatCompactionCheckpoint(ctx, scope.ScopeType, scope.ScopeID)
	require.NoError(t, err)
	require.Equal(t, "output 9", restored.History[0].Output)
}

// BenchmarkExecutionReconnect measures the persistence read made on WebSocket
// subscription, excluding socket setup, fixture creation and message delivery.
func BenchmarkExecutionReconnect(b *testing.B) {
	for _, n := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			t := newTranscriptBench(b)
			id := t.execution(b)
			source := runningBenchOutput(n)
			records, err := transcript.DisplayRecords(transcript.ParseDisplay(source))
			require.NoError(b, err)
			for i := range records {
				records[i].MutationID = records[i].ItemID
			}
			_, err = t.repo.AppendStructuredOutput(t.ctx, id, records)
			require.NoError(b, err)
			bench := func(name string, missing int) {
				offset := len(source) - missing
				b.Run(name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						got, err := t.repo.ReadOutputAfter(t.ctx, id, offset)
						if err != nil || got.Start != offset || got.Total != len(source) || got.Output != source[offset:] {
							b.Fatal("replay mismatch", err)
						}
					}
				})
			}
			bench("caught_up", 0)
			bench("structured_100B", 100)
			bench("structured_48KiB", 48<<10)
			raw := strings.Repeat("x", 1024)
			require.NoError(b, t.repo.AppendOutput(t.ctx, id, raw))
			source += raw
			bench("raw_100B", 100)
		})
	}
}

func TestExecutionReplayIndexedGroupBoundaries(t *testing.T) {
	_, repo, owner := conversationTestRepo(t)
	ctx, id := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), owner.ExecutionID
	prefix := runningWindowFixture(120)
	// Both calls share a group until the last outstanding result closes it.
	group := "[Using tool: shell | a]\n[Using tool: read_file | b]\n[Tool read_file done]\n世🌍\n[/Tool]\n[Tool shell done]\ncafé\n[/Tool]\n"
	structured := prefix + group + "final 🌍"
	raw := "追加🌍"
	require.NoError(t, repo.FinalizeOutput(ctx, id, structured))
	require.NoError(t, repo.AppendOutput(ctx, id, raw))
	full := structured + raw
	check := func(status models.ExecutionStatus) {
		t.Helper()
		for offset := len(prefix) - 4; offset <= len(full); offset++ {
			got, err := repo.ReadOutputAfter(ctx, id, offset)
			require.NoError(t, err)
			start := offset
			for start < len(full) && !utf8.RuneStart(full[start]) {
				start--
			}
			require.Equal(t, start, got.Start, "cursor %d", offset)
			require.Equal(t, full[start:], got.Output, "cursor %d", offset)
			require.Equal(t, len(full), got.Total)
			require.Equal(t, status, got.Status)
		}
	}
	check(models.ExecRunning)
	require.NoError(t, repo.Complete(ctx, id, models.ExecCompleted, full, "", 0, 0))
	check(models.ExecCompleted)
}
