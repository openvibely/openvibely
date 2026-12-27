package components

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	templateui "github.com/openvibely/openvibely/web/templates"
)

// Project exactly the display window. Never serialize execution records, file
// paths, model credentials or the pending input's upload session to a client.
type PaneMessage struct {
	ID           string                 `json:"id"`
	Status       models.ExecutionStatus `json:"status"`
	Started      string                 `json:"started"`
	Order        string                 `json:"order"`
	Revision     string                 `json:"revision"`
	Prompt       *string                `json:"prompt,omitempty"`
	RichPrompt   string                 `json:"richPrompt,omitempty"`
	Output       string                 `json:"output"`
	RawRevision  string                 `json:"rawRevision"`
	Error        string                 `json:"error,omitempty"`
	Window       string                 `json:"window,omitempty"`
	Offset       string                 `json:"offset"`
	Context      string                 `json:"context,omitempty"`
	Offsets      string                 `json:"offsets,omitempty"`
	Plan         string                 `json:"plan,omitempty"`
	PlanRevision string                 `json:"planRevision,omitempty"`
	Cards        string                 `json:"cards,omitempty"`
	Checked      bool                   `json:"checked"`
}

func PaneMessages(ctx context.Context, task *models.Task, rows []models.Execution, earlier bool, files map[string][]models.ChatAttachment, cards map[string]templ.Component) ([]PaneMessage, error) {
	result := make([]PaneMessage, 0, len(rows))
	for i, ex := range rows {
		tail := []*models.DisplayTail{ex.DisplayTail}
		m := PaneMessage{ID: ex.ID, Status: ex.Status,
			Started: ex.StartedAt.Format(time.RFC3339Nano), Order: fmt.Sprint(ex.HistoryOrder), Revision: ChatExecutionRevision(ex),
			Output: ex.Output, RawRevision: chatContentRevision(ex.Output), Error: ex.ErrorMessage,
			Offset: displayTailOffset(ex.Output, tail)}
		if ex.DisplayTail != nil {
			m.Window, m.Context, m.Offsets = displayTailCursor(tail), displayTailContext(tail), displayTailContextOffsets(tail)
			if ex.DisplayPlan != "" && !strings.Contains(ex.Output, strings.TrimSpace(ex.DisplayPlan)) {
				m.Plan, m.PlanRevision = ex.DisplayPlan, chatContentRevision(ex.DisplayPlan)
			}
		}
		if ex.IsFollowup || (!earlier && !hasEarlierNonFollowup(rows, i)) {
			text := chatUserContent(ex, task, rows, i)
			clean := CleanDisplayContent(text)
			// Rich bubbles use the same author, mention, quote and attachment renderers as polling.
			if len(files[ex.ID]) != 0 || templateui.MessageAuthorsEnabled(ctx) || strings.ContainsAny(clean, "@>[") {
				bubble := ChatBubble("User", text, ex.AuthorName)
				if len(files[ex.ID]) != 0 {
					bubble = ChatBubbleWithAttachments("User", text, files[ex.ID], task.ProjectID, ex.AuthorName)
				}
				var out strings.Builder
				if err := bubble.Render(ctx, &out); err != nil {
					return nil, err
				}
				m.RichPrompt = out.String()
			} else {
				m.Prompt = &clean
			}
		}
		card, ok := cards[ex.ID]
		m.Checked = ok
		if card != nil {
			var out strings.Builder
			if err := card.Render(ctx, &out); err != nil {
				return nil, err
			}
			m.Cards = out.String()
		}
		result = append(result, m)
	}
	return result, nil
}

func PaneAction(ctx context.Context, task *models.Task, rows []models.Execution) (string, string) {
	if !TaskThreadHasActiveComposerStopState(task, rows) {
		return "", ""
	}
	turn := taskThreadActiveTurnID(rows)
	return turn, stopEndpointForTurn(threadStopEndpoint(ctx, task), turn)
}
