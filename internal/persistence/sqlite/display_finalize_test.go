package sqlite

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/transcript"
	"github.com/stretchr/testify/require"
)

func TestCompleteThinkingParagraphWithLoneBacktick(t *testing.T) {
	_, repo, owner := conversationTestRepo(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	const raw = "[Thinking]\nCheck the ` character.\n\n[/Thinking]\nRun `go test`."
	require.NoError(t, repo.Complete(ctx, owner.ExecutionID, models.ExecCompleted, raw, "", 0, 0))

	execution, err := repo.GetByID(ctx, owner.ExecutionID)
	require.NoError(t, err)
	require.Equal(t, raw, execution.Output)
	page, err := repo.ReadConversationPage(ctx, owner, models.ConversationDisplay, 0, -1, "", 10)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	want := []transcript.DisplayItem{
		{Type: "thinking", Prefix: "[Thinking]\n", Text: "Check the ` character.\n\n", Suffix: "[/Thinking]\n", Complete: true},
		{Type: "text", Text: "Run `go test`.", Complete: true},
	}
	for i, record := range page.Items {
		var got transcript.DisplayItem
		require.NoError(t, json.Unmarshal(record.Payload, &got))
		require.Equal(t, want[i], got)
	}
}

func TestFinalizeOutputThinkingCodeClosers(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n"} {
		for _, fence := range []string{"~~~", "```"} {
			for _, complete := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%q/complete=%t", fence, newline, complete), func(t *testing.T) {
					_, repo, owner := conversationTestRepo(t)
					ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
					prefix := "[Thinking]" + newline
					body := strings.Join([]string{fence + "text", "[/Thinking]", fence, "More notes"}, newline)
					want := []transcript.DisplayItem{{Type: "thinking", Prefix: prefix, Text: body, Complete: complete}}
					raw := prefix + body
					if complete {
						want[0].Text += newline
						want[0].Suffix = "[/Thinking]" + newline
						raw += newline + want[0].Suffix + "Final answer"
						want = append(want, transcript.DisplayItem{Type: "text", Text: "Final answer", Complete: true})
					}
					require.NoError(t, repo.AppendOutput(ctx, owner.ExecutionID, raw))
					require.NoError(t, repo.FinalizeOutput(ctx, owner.ExecutionID, raw))
					page, err := repo.ReadConversationPage(ctx, owner, models.ConversationDisplay, 0, -1, "", 10)
					require.NoError(t, err)
					require.Len(t, page.Items, len(want))
					var got []transcript.DisplayItem
					for _, record := range page.Items {
						var item transcript.DisplayItem
						require.NoError(t, json.Unmarshal(record.Payload, &item))
						got = append(got, item)
					}
					require.Equal(t, want, got)
					require.Equal(t, raw, transcript.DisplayText(got))
					execution, err := repo.GetByID(ctx, owner.ExecutionID)
					require.NoError(t, err)
					require.Equal(t, raw, execution.Output)
				})
			}
		}
	}
}
