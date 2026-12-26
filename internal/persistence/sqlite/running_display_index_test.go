package sqlite

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/displayindex"
	"github.com/openvibely/openvibely/internal/transcript"
	"github.com/stretchr/testify/require"
)

func TestRunningIndexCheckpointSuffix(t *testing.T) {
	const prefix = "[Using tool: shell | café]\n[Tool shell done]\nresult\n[/Tool]\n"
	tail := runningBenchOutput(3)
	batch := displayindex.StreamBatch{Start: 123, Text: prefix + tail}
	batch.Items = transcript.ParseDisplay(batch.Text)
	text, items, ok := checkpointSuffix(&batch, batch.Start+int64(len(prefix)))
	require.True(t, ok)
	require.Equal(t, tail, text)
	require.Equal(t, transcript.ParseDisplay(tail), items)

	// Even a newline inside a tool body is not a safe place to split it.
	for _, off := range []int{-1, 1, strings.Index(prefix, "result"), len(batch.Text)} {
		_, _, ok := checkpointSuffix(&batch, batch.Start+int64(off))
		require.False(t, ok)
	}
	for _, opener := range []string{"`", "~~~"} {
		lead := strings.Replace(prefix, "result", opener, 1)
		batch.Text = lead + tail
		batch.Items = transcript.ParseDisplay(batch.Text)
		_, _, ok := checkpointSuffix(&batch, batch.Start+int64(len(lead)))
		require.False(t, ok)
	}
}

func TestRunningIndexIncrementalToolBatches(t *testing.T) {
	_, repo, owner := conversationTestRepo(t)
	ctx, id := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), owner.ExecutionID
	source := runningBenchOutput(1000)
	for start := 0; start < len(source); start += 4096 {
		end := min(start+4096, len(source))
		require.NoError(t, repo.AppendOutput(ctx, id, source[start:end]))
		if end%(256<<10) != 0 && end != len(source) {
			continue
		}
		want, err := runningDisplayWindow(source[:end], 0, 1<<20, "")
		require.NoError(t, err)
		got, err := repo.ReadProjectDisplayTailRevision(ctx, "default", id, 0, 1<<20, "")
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func TestIndexedRunningWindowsMatchFullParse(t *testing.T) {
	for _, kind := range []string{"raw", "structured", "hybrid"} {
		t.Run(kind, func(t *testing.T) {
			db, repo, owner := conversationTestRepo(t)
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			id := owner.ExecutionID
			source := "`inline`\r\n```go\n[Using tool: ignored]\n```\n" + runningBenchOutput(300)
			var records []models.ConversationChange
			if kind == "raw" {
				require.NoError(t, repo.AppendOutput(ctx, id, source))
			} else {
				changes, err := transcript.DisplayRecords(transcript.ParseDisplay(source))
				require.NoError(t, err)
				for i := range changes {
					changes[i].MutationID = changes[i].ItemID
				}
				records, err = repo.AppendStructuredOutput(ctx, id, changes)
				require.NoError(t, err)
			}
			check := func(before int64, budget int, revision string) models.DisplayTail {
				want, err := runningDisplayWindow(source, before, budget, revision)
				require.NoError(t, err)
				got, err := repo.ReadProjectDisplayTailRevision(ctx, "default", id, before, budget, revision)
				require.NoError(t, err)
				require.Equal(t, want, got)
				return got
			}
			probe := &runningReadProbe{sqlExecutor: db, total: len(source)}
			_, err := readDisplayTailRevision(ctx, probe, id, 0, 1<<20, "")
			require.NoError(t, err)
			require.Zero(t, probe.full)
			require.Positive(t, probe.payload)
			require.Less(t, probe.payload, 100<<10)
			seed := check(0, 1<<20, "")
			check(0, 1750, "")
			delta := "\n[/Tool]\n[Compaction started]\n[Using tool: Read | late]\n" + runningWindowFixture(110)
			if kind == "structured" {
				changes, err := transcript.DisplayRecords(transcript.ParseDisplay(source + delta))
				require.NoError(t, err)
				first := len(records) - 1
				changes[first].PreviousRevision = records[first].Sequence
				for i := first; i < len(changes); i++ {
					changes[i].MutationID = "delta-" + changes[i].ItemID
				}
				_, err = repo.AppendStructuredOutput(ctx, id, changes[first:])
				require.NoError(t, err)
			} else {
				require.NoError(t, repo.AppendOutput(ctx, id, delta))
			}
			source += delta
			replay, err := repo.ReadOutputAfter(ctx, id, int(seed.EndOffset))
			require.NoError(t, err)
			require.Equal(t, delta, replay.Output)
			current := check(0, 1<<20, "")
			require.Contains(t, current.Context, "Compaction started")
			require.Contains(t, current.Context, "Read | late")
			check(0, 1<<20, seed.Revision)
			for page := seed; page.Before != 0; {
				page = check(page.Before, 1<<20, seed.Revision)
			}
			for _, bad := range []string{"live-1-invalid", seed.Revision + "0", "live-9999999999-00"} {
				_, err = repo.ReadProjectDisplayTailRevision(ctx, "default", id, seed.Before, 1<<20, bad)
				require.ErrorIs(t, err, sql.ErrNoRows)
			}
			require.NoError(t, repo.Complete(ctx, id, models.ExecCompleted, source, "", 0, 0))
			check(seed.Before, 1<<20, seed.Revision)
			check(current.Before, 4096, current.Revision)
			exported, err := repo.GetByID(ctx, id)
			require.NoError(t, err)
			require.Equal(t, source, exported.Output)
		})
	}
}

func TestRunningIndexInvalidatesRewrittenPrefix(t *testing.T) {
	_, repo, owner := conversationTestRepo(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	id := owner.ExecutionID
	source := runningBenchOutput(180)
	changes, err := transcript.DisplayRecords(transcript.ParseDisplay(source))
	require.NoError(t, err)
	for i := range changes {
		changes[i].MutationID = changes[i].ItemID
	}
	records, err := repo.AppendStructuredOutput(ctx, id, changes)
	require.NoError(t, err)
	old, err := repo.ReadProjectDisplayTailRevision(ctx, "default", id, 0, 1<<20, "")
	require.NoError(t, err)
	edit := changes[0]
	edit.PreviousRevision = records[0].Sequence
	edit.MutationID = "rewrite"
	edit.Payload = []byte(strings.ReplaceAll(string(edit.Payload), "echo 0", "echo X"))
	_, err = repo.AppendStructuredOutput(ctx, id, []models.ConversationChange{edit})
	require.NoError(t, err)
	_, err = repo.ReadProjectDisplayTailRevision(ctx, "default", id, old.Before, 1<<20, old.Revision)
	require.ErrorIs(t, err, sql.ErrNoRows)
	fresh, err := repo.ReadProjectDisplayTailRevision(ctx, "default", id, 0, 1<<20, "")
	require.NoError(t, err)
	want, err := runningDisplayWindow(strings.Replace(source, "echo 0", "echo X", 1), 0, 1<<20, "")
	require.NoError(t, err)
	require.Equal(t, want, fresh)
}

func TestRunningIndexRechecksTrailingTextAfterAppend(t *testing.T) {
	for _, tc := range []struct {
		name, continuation string
		canSeal            bool
	}{
		{"plain", " ordinary text\n", true},
		{"reference", ": https://example.com\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, repo, owner := conversationTestRepo(t)
			ctx, id := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), owner.ExecutionID
			text := strings.Repeat("x", checkpointBatch) + "\n[ref]"
			require.NoError(t, repo.AppendOutput(ctx, id, text))
			delta := tc.continuation + runningBenchOutput(150)
			require.NoError(t, repo.AppendOutput(ctx, id, delta))

			var sealed bool
			require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM execution_display_checkpoints WHERE execution_id=? AND byte_offset>0)`, id).Scan(&sealed))
			require.Equal(t, tc.canSeal, sealed)
			want, err := runningDisplayWindow(text+delta, 0, 1<<20, "")
			require.NoError(t, err)
			got, err := repo.ReadProjectDisplayTailRevision(ctx, "default", id, 0, 1<<20, "")
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

func TestRunningIndexAmbiguousPrefixFallback(t *testing.T) {
	db, repo, owner := conversationTestRepo(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	id := owner.ExecutionID
	for _, prefix := range []string{"[ref]: https://example.com\n", "[Compaction started]\n", "[Using tool: Grep | open]\n", "[Tool shell done: old]\n", "[Tool shell done]\n`open\n[/Tool]\n", "~~~go\n"} {
		source := prefix + runningBenchOutput(150)
		require.NoError(t, repo.FinalizeOutput(ctx, id, source))
		p := &runningReadProbe{sqlExecutor: db, total: len(source)}
		got, err := readDisplayTailRevision(ctx, p, id, 0, 1<<20, "")
		require.NoError(t, err)
		require.Equal(t, 1, p.full)
		want, err := runningDisplayWindow(source, 0, 1<<20, "")
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func TestIndexedRunningSharedBudget(t *testing.T) {
	_, repo, owner := conversationTestRepo(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	first, err := repo.GetByID(ctx, owner.ExecutionID)
	require.NoError(t, err)
	second := &models.Execution{TaskID: first.TaskID, Status: models.ExecRunning, PromptSent: "second prompt"}
	require.NoError(t, repo.Create(ctx, second))
	source := strings.ReplaceAll(runningBenchOutput(100), strings.Repeat("0123456789abcdef", 75), strings.Repeat("é", 9000))
	for _, id := range []string{first.ID, second.ID} {
		// Fragments end inside tool bodies, with a partial final tool at the end.
		for rest := source; len(rest) > 0; {
			n := min(len(rest), 38007)
			for n < len(rest) && rest[n]&0xc0 == 0x80 {
				n--
			}
			require.NoError(t, repo.AppendOutput(ctx, id, rest[:n]))
			rest = rest[n:]
		}
	}
	remaining := 1 << 20
	page, _, err := repo.ListDisplayExecutions(ctx, "", first.TaskID, "", 2, remaining)
	require.NoError(t, err)
	require.Len(t, page, 2)
	for i := len(page) - 1; i >= 0; i-- {
		want, err := runningDisplayWindow(source, 0, remaining, "")
		require.NoError(t, err)
		require.Equal(t, want.Text, page[i].Output)
		require.Equal(t, &want, page[i].DisplayTail)
		remaining -= len(want.Text) + len(page[i].PromptSent)
	}
	require.GreaterOrEqual(t, remaining, 0)
}
