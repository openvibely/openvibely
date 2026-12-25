package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
)

// ReadPromptNavigation never selects output for the index. Window reads select
// metadata first, then bounded display tails for at most nine executions.
func (r *ExecutionRepo) ReadPromptNavigation(ctx context.Context, projectID, taskID, anchorID, mode string) (models.PromptNavigationPage, error) {
	page := models.PromptNavigationPage{Items: []models.PromptReference{}}
	if mode != "index" && mode != "reference" && mode != "window" && mode != "preview" && mode != "older" && mode != "newer" {
		return page, fmt.Errorf("invalid navigation mode")
	}
	scope := "e.task_project_id = ? AND e.task_category = 'chat'"
	owner := projectID
	order := "e.history_order"
	if taskID != "" {
		scope = "e.task_id = ?"
		owner = taskID
		order = "e.rowid"
	}
	scope += " AND EXISTS (SELECT 1 FROM tasks ct WHERE ct.id=e.task_id AND " + workspaceChatPredicate(ctx, "ct.project_id", "ct.chat_owner_user_id") + ")"
	// Reruns do not create another copy of the original task prompt.
	show := "1"
	if taskID != "" {
		show = `(e.is_followup = 1 OR NOT EXISTS (SELECT 1 FROM executions prior WHERE prior.task_id=e.task_id AND prior.is_followup=0 AND (prior.started_at,prior.rowid)<(e.started_at,e.rowid)))`
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	if anchorID != "" {
		var count int
		if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM executions e WHERE "+scope+" AND e.id=?", owner, anchorID).Scan(&count); err != nil {
			return page, err
		}
		if count != 1 {
			return page, sql.ErrNoRows
		}
	} else if mode != "index" {
		return page, sql.ErrNoRows
	}
	query := func(direction string, inclusive bool, limit int, promptsOnly bool) ([]models.PromptReference, error) {
		where := scope
		args := []any{owner}
		if promptsOnly {
			where += " AND " + show
		}
		if anchorID != "" {
			op := "<"
			if direction == "ASC" {
				op = ">"
			}
			if inclusive {
				op += "="
			}
			anchorOrder := "history_order"
			if taskID != "" {
				anchorOrder = "rowid"
			}
			where += " AND (e.started_at," + order + ") " + op + " (SELECT started_at," + anchorOrder + " FROM executions WHERE id=?)"
			args = append(args, anchorID)
		}
		label := "e.prompt_sent"
		if taskID != "" {
			label = "CASE WHEN e.is_followup=0 THEN (SELECT prompt FROM tasks WHERE id=e.task_id) ELSE e.prompt_sent END"
		}
		label = "substr(COALESCE(" + label + ",''),1,240)"
		if mode == "index" || mode == "reference" {
			label = "''"
		}
		q := "SELECT e.started_at,CAST(" + order + " AS TEXT),e.id,e.task_id," + label + "," + show + " FROM executions e WHERE " + where + " ORDER BY e.started_at " + direction + "," + order + " " + direction + " LIMIT ?"
		args = append(args, limit)
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		result := []models.PromptReference{}
		for rows.Next() {
			var item models.PromptReference
			if err := rows.Scan(&item.StartedAt, &item.Order, &item.ID, &item.TaskID, &item.Label, &item.ShowPrompt); err != nil {
				return nil, err
			}
			item.Label = strings.TrimSpace(item.Label)
			if item.Label == "" && mode != "index" && mode != "reference" {
				item.Label = "Attachment"
			}
			result = append(result, item)
		}
		return result, rows.Err()
	}
	reverse := func(items []models.PromptReference) {
		for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
			items[i], items[j] = items[j], items[i]
		}
	}
	if mode == "reference" {
		page.Items, err = query("DESC", true, 1, true)
		if err != nil {
			return page, err
		}
		if len(page.Items) > 0 && page.Items[0].ID != anchorID {
			page.Items = []models.PromptReference{}
		}
	} else if mode == "index" {
		page.Items, err = query("DESC", false, 101, true)
		if err != nil {
			return page, err
		}
		page.HasEarlier = len(page.Items) > 100
		if page.HasEarlier {
			page.Items = page.Items[:100]
		}
		reverse(page.Items)
	} else {
		switch mode {
		case "older", "newer":
			direction := "DESC"
			if mode == "newer" {
				direction = "ASC"
			}
			page.Items, err = query(direction, false, 5, false)
			if err != nil {
				return page, err
			}
			if mode == "older" {
				reverse(page.Items)
			}
		case "window", "preview":
			size := 5
			if mode == "preview" {
				size = 1
			}
			older, e := query("DESC", true, size, false)
			if e != nil {
				return page, e
			}
			reverse(older)
			page.Items = older
			if mode != "preview" {
				newer, e := query("ASC", false, 4, false)
				if e != nil {
					return page, e
				}
				page.Items = append(page.Items, newer...)
			}

		}
		if len(page.Items) > 0 && mode != "preview" {
			anchorID = page.Items[0].ID
			older, e := query("DESC", false, 1, false)
			if e != nil {
				return page, e
			}
			page.HasEarlier = len(older) > 0
			anchorID = page.Items[len(page.Items)-1].ID
			newer, e := query("ASC", false, 1, false)
			if e != nil {
				return page, e
			}
			page.HasNewer = len(newer) > 0
		}
		columns := strings.Replace(executionSelectColumnsLight, executionOutputSelect, "''", 1)
		for _, item := range page.Items {
			execution, e := scanExecutionRow(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM executions WHERE id=?", item.ID))
			if e != nil {
				return page, e
			}
			tail, e := readDisplayTail(ctx, tx, item.ID, 0, 96*1024)
			if e != nil {
				return page, e
			}
			execution.Output = tail.Text
			execution.DisplayPlan = tail.Plan
			if tail.Before != 0 {
				execution.DisplayTail = &tail
			}
			page.Executions = append(page.Executions, execution)
		}
	}
	return page, tx.Commit()
}
