package sqlite

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/taskmention"
)

func notificationUser(ctx context.Context) string {
	p, ok := models.PrincipalFromContext(ctx)
	if !ok || p.UserID == "" {
		return ""
	}
	return "CAST(X'" + hex.EncodeToString([]byte(p.UserID)) + "' AS TEXT)"
}

// The same audience predicate applies to individual reads, pagination, counts,
// and mutations. A receipt never grants access after project membership is revoked.
func alertAudience(ctx context.Context) string {
	user := notificationUser(ctx)
	if user == "" {
		return accessibleProjectPredicate(ctx, "alerts.project_id", false)
	}
	return accessibleProjectPredicate(ctx, "alerts.project_id", false) + ` AND (alerts.personal=0 OR EXISTS(SELECT 1 FROM alert_recipients ar WHERE ar.alert_id=alerts.id AND ar.user_id=` + user + `))`
}
func personalAlertQuery(ctx context.Context, query string) string {
	user := notificationUser(ctx)
	receipt := ""
	if user != "" {
		query = strings.ReplaceAll(query, "is_read", "user_is_read")
		receipt = `, EXISTS(SELECT 1 FROM alert_reads rd WHERE rd.alert_id=alerts.id AND rd.user_id=` + user + `) AS user_is_read`
	} else if alertAudience(ctx) == "1=1" {
		return query
	}
	cte := `WITH alerts AS (SELECT alerts.*` + receipt + ` FROM main.alerts WHERE ` + alertAudience(ctx) + `) `
	if strings.HasPrefix(query, "WITH ") {
		return strings.TrimSpace(cte) + ", " + strings.TrimPrefix(query, "WITH ")
	}
	return cte + query
}

// Match task_notification_access even when composing a new task that has no ID yet.
func mentionAudience(ctx context.Context) string {
	return mentionAudienceFor(ctx, "?1")
}

func mentionAudienceFor(ctx context.Context, projectExpr string) string {
	return ` FROM project_organizations po JOIN org_memberships om ON om.org_id=po.org_id
 JOIN users u ON u.id=om.user_id AND u.disabled=0
 LEFT JOIN project_members pm ON pm.project_id=po.project_id AND pm.user_id=u.id
 WHERE po.project_id=` + projectExpr + ` AND ` + accessibleProjectPredicate(ctx, "po.project_id", false) + `
 AND (om.role IN ('owner','admin') OR po.owner_user_id=u.id OR pm.role IN ('viewer','editor','maintainer'))`
}

// Validate the entire message in one lookup, independent of picker pagination.
func (r *AlertRepo) FirstUnavailableMention(ctx context.Context, projectID string, people []models.MentionPerson) (string, error) {
	actor, ok := models.PrincipalFromContext(ctx)
	if !ok || actor.UserID == "" {
		return "", persistence.ErrProjectDenied
	}
	refs, err := json.Marshal(people)
	if err != nil {
		return "", err
	}
	var name string
	err = r.db.QueryRowContext(ctx, `SELECT json_extract(ref.value,'$.Username') FROM json_each(?2) ref
 WHERE NOT EXISTS (SELECT 1`+mentionAudience(ctx)+`
 AND u.id=json_extract(ref.value,'$.UserID') AND u.username=json_extract(ref.value,'$.Username') COLLATE BINARY)
 ORDER BY ref.key LIMIT 1`, projectID, string(refs)).Scan(&name)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return name, err
}

func (r *AlertRepo) ListMentionPeople(ctx context.Context, projectID, search string) ([]models.MentionPerson, error) {
	actor, ok := models.PrincipalFromContext(ctx)
	if !ok || actor.UserID == "" {
		return nil, persistence.ErrProjectDenied
	}
	rows, err := r.db.QueryContext(ctx, `SELECT u.id, u.username, COALESCE(NULLIF(u.display_name,''),u.username)
`+mentionAudience(ctx)+` AND u.id<>?2
 AND (instr(lower(u.username),lower(?3)) OR instr(lower(u.display_name),lower(?3)))
 ORDER BY u.username=?3 DESC, u.username LIMIT 10`, projectID, actor.UserID, strings.TrimPrefix(search, "@"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var people []models.MentionPerson
	for rows.Next() {
		var person models.MentionPerson
		if err := rows.Scan(&person.UserID, &person.Username, &person.DisplayName); err != nil {
			return nil, err
		}
		people = append(people, person)
	}
	return people, rows.Err()
}

func (r *AlertRepo) TaskSubscribed(ctx context.Context, taskID string) (bool, error) {
	user := notificationUser(ctx)
	if user == "" {
		return false, persistence.ErrProjectDenied
	}
	var allowed, subscribed bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_notification_access WHERE `+accessibleProjectPredicate(ctx, "project_id", false)+` AND task_id=? AND user_id=`+user+`), EXISTS(SELECT 1 FROM task_subscriptions WHERE task_id=? AND user_id=`+user+`)`, taskID, taskID).Scan(&allowed, &subscribed)
	if err != nil {
		return false, err
	}
	if !allowed {
		return false, persistence.ErrProjectDenied
	}
	return subscribed, nil
}
func (r *AlertRepo) SetTaskSubscribed(ctx context.Context, taskID string, subscribed bool) error {
	user := notificationUser(ctx)
	if user == "" {
		return persistence.ErrProjectDenied
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var allowed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_notification_access WHERE `+accessibleProjectPredicate(ctx, "project_id", false)+` AND task_id=? AND user_id=`+user+`)`, taskID).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return persistence.ErrProjectDenied
		}
		var err error
		if subscribed {
			_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO task_subscriptions(task_id,user_id) VALUES(?,`+user+`)`, taskID)
		} else {
			_, err = tx.ExecContext(ctx, `DELETE FROM task_subscriptions WHERE task_id=? AND user_id=`+user, taskID)
		}
		return err
	})
}

func (r *AlertRepo) markPersonalAlertsRead(ctx context.Context, projectID string, ids []string, all bool) error {
	user := notificationUser(ctx)
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		predicate := analyticsProjectPredicate(ctx, "project_id", projectID) + ` AND ` + alertAudience(ctx)
		args := []any{projectID}
		org := organizationAlertAudience(ctx, projectID)
		if !all {
			if len(ids) == 0 {
				return fmt.Errorf("at least one alert is required")
			}
			selected := ` AND id IN (` + strings.TrimRight(strings.Repeat("?,", len(ids)), ",") + `)`
			predicate += selected
			org += selected
			for _, id := range ids {
				args = append(args, id)
			}
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM alerts WHERE `+predicate+`)+(SELECT COUNT(*) FROM organization_alerts oa WHERE `+org+`)`, append(args, args[1:]...)...).Scan(&count); err != nil {
				return err
			}
			if count != len(ids) {
				return persistence.ErrAlertNotFound
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO organization_alert_reads(alert_id,user_id) SELECT id,`+user+` FROM organization_alerts oa WHERE `+org, args[1:]...); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO alert_reads(alert_id,user_id) SELECT id,`+user+` FROM alerts WHERE `+predicate, args...)
		return err
	})
}

func notifyTaskMentions(ctx context.Context, b *events.Broadcaster, db sqlExecutor, taskID, key, text string, previous ...string) error {
	if taskID == "" {
		return nil
	}
	actor, ok := models.PrincipalFromContext(ctx)
	if !ok || actor.UserID == "" {
		return nil
	}
	seen := make(map[taskmention.Part]bool)
	for _, old := range previous {
		parts, _ := taskmention.Parse(old)
		for _, p := range parts {
			if p.UserID != "" {
				seen[p] = true
			}
		}
	}
	parts, _ := taskmention.Parse(text)
	for _, p := range parts {
		if p.UserID == "" || seen[p] {
			continue
		}
		seen[p] = true
		user := p.UserID
		var project, title, pageID string
		// Only a bound, enabled Custom Page can receive page chat mentions. Keep
		// page chats out of task subscriptions and normal task status alerts.
		err := db.QueryRowContext(ctx, `SELECT t.project_id,COALESCE(i.title,t.title),COALESCE(i.id,'')
 FROM tasks t LEFT JOIN page_conversations c ON c.task_id=t.id AND c.project_id=t.project_id AND c.kind='plugin'
 LEFT JOIN page_plugin_instances i ON i.id=c.instance_id AND i.project_id=t.project_id AND i.enabled=1
 WHERE t.id=?1 AND t.category!='chat' AND (t.category!='page_chat' OR i.id IS NOT NULL)
 AND EXISTS(SELECT 1`+mentionAudienceFor(ctx, "t.project_id")+` AND u.id=?2 AND u.username=?3 COLLATE BINARY)`, taskID, p.UserID, p.Text).Scan(&project, &title, &pageID)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return err
		}
		// Use the event/user pair for retries; no notification is sent on rejected writes.
		idKey := "task-mention:" + key + ":" + user
		message := "Open the task to read the message."
		if pageID != "" {
			message = "Open the Custom Page chat to read the message."
		}
		result, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO alerts(id,project_id,task_id,type,severity,title,message,source,idempotency_key,personal)
 VALUES(lower(hex(randomblob(16))),?,?,'custom','info',?,?,'task_mention',?,1)`, project, taskID, actor.Username+" mentioned you in "+title, message, idKey)
		if err != nil {
			return err
		}
		created, err := result.RowsAffected()
		if err != nil {
			return err
		}
		// Re-edits must not restore a notification the recipient already deleted.
		if created == 0 {
			continue
		}
		var alertID string
		err = db.QueryRowContext(ctx, `INSERT INTO alert_recipients(alert_id,user_id) SELECT id,? FROM alerts WHERE project_id=? AND idempotency_key=? RETURNING alert_id`, user, project, idKey).Scan(&alertID)
		if err != nil {
			return err
		}
		// A later failure in the enclosing task or input write must not send a toast.
		if tx, ok := db.(*manualTx); ok && b != nil {
			event := events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.MentionToast, ProjectID: project, TaskID: taskID, AlertID: alertID, MentionRecipient: user, PageInstanceID: pageID}
			tx.afterCommit = append(tx.afterCommit, func() { b.Publish(event) })
		}
	}
	return nil
}
