package sqlite

import (
	"context"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
)

// Keep attribution as a snapshot: removing a member does not rename old messages.
func resolveExecutionAuthor(ctx context.Context, db sqlExecutor, e *models.Execution) error {
	if e.AuthorUserID != "" {
		return nil
	}
	if !e.IsFollowup {
		if err := db.QueryRowContext(ctx, `SELECT author_user_id, author_name FROM tasks WHERE id=?`, e.TaskID).Scan(&e.AuthorUserID, &e.AuthorName); err != nil {
			return err
		}
		return nil
	}
	if p, ok := models.PrincipalFromContext(ctx); ok {
		e.AuthorUserID, e.AuthorName = p.UserID, messageAuthorName(ctx, db, p)
	}
	return nil
}
func (r *ThreadInputRepo) saveInputAuthor(ctx context.Context, db sqlExecutor, input *models.ThreadInput) error {
	if err := stampWorkspaceChatOwner(ctx, db, "thread_inputs", input.ID, input.ProjectID); err != nil {
		return err
	}
	if p, ok := models.PrincipalFromContext(ctx); ok {
		input.AuthorUserID, input.AuthorName = p.UserID, messageAuthorName(ctx, db, p)
		_, err := db.ExecContext(ctx, `UPDATE thread_inputs SET author_user_id=?, author_name=? WHERE id=?`, input.AuthorUserID, input.AuthorName, input.ID)
		if err != nil {
			return err
		}
		if input.Source != models.TaskOriginSystemAgent {
			return notifyTaskMentions(ctx, r.broadcaster, db, input.TaskID, "input:"+input.ID, input.Content)
		}
	}
	return nil
}

// Snapshot the label at admission. A web reply to a channel-created task must
// not inherit the original sender, so use the incoming identity, not the task.
func messageAuthorName(ctx context.Context, db sqlExecutor, p models.Principal) string {
	var channel, sender string
	if id, ok := models.SlackIngressIdentityFromContext(ctx); ok && id.UserID == p.UserID {
		channel = "Slack"
		_ = db.QueryRowContext(ctx, `SELECT a.display_name FROM slack_authorized_users a JOIN slack_sender_identities s ON s.allowlist_id=a.id WHERE a.slack_user_id=? AND s.team_id=? AND s.application_user_id=? AND s.verified_by<>''`, id.ExternalUserID, id.TeamID, p.UserID).Scan(&sender)
	} else if id, ok := models.DiscordIngressIdentityFromContext(ctx); ok && id.UserID == p.UserID {
		channel = "Discord"
		sender = models.ChannelSenderName(ctx, models.TaskOriginDiscord, p.UserID)
		if strings.TrimSpace(sender) == "" {
			_ = db.QueryRowContext(ctx, `SELECT a.display_name FROM discord_authorized_users a JOIN discord_sender_identities s ON s.allowlist_id=a.id WHERE a.discord_user_id=? AND s.application_user_id=? AND s.verified_by<>''`, id.ExternalUserID, p.UserID).Scan(&sender)
		}
	} else if id, ok := models.TelegramIngressIdentityFromContext(ctx); ok && id.UserID == p.UserID {
		channel = "Telegram"
		sender = models.ChannelSenderName(ctx, models.TaskOriginTelegram, p.UserID)
		var display string
		if strings.TrimSpace(sender) == "" {
			_ = db.QueryRowContext(ctx, `SELECT telegram_username, display_name FROM telegram_authorized_users WHERE telegram_user_id=? AND application_user_id=? AND mapping_review=0`, id.ExternalUserID, p.UserID).Scan(&sender, &display)
		}
		if sender = channelHandle(sender); sender == "" {
			sender = display
		}
	} else if id, ok := models.XIngressIdentityFromContext(ctx); ok && id.UserID == p.UserID {
		channel = "X"
		_ = db.QueryRowContext(ctx, `SELECT a.username, coalesce(nullif(?, ''), u.username)
            FROM x_authorized_users a JOIN users u ON u.id=a.application_user_id
            WHERE a.project_id=? AND a.x_user_id=? AND a.application_user_id=? AND a.verified_by<>''`,
			p.Username, id.ProjectID, id.ExternalUserID, p.UserID).Scan(&sender, &p.Username)
		sender = channelHandle(sender)
	} else {
		return p.Username
	}
	label := channel
	if p.Username != "" {
		label = p.Username + " · " + channel
	}
	if sender = strings.Join(strings.Fields(sender), " "); sender != "" {
		label += " (" + sender + ")"
	}
	return label
}

func channelHandle(name string) string {
	if name = strings.TrimLeft(strings.TrimSpace(name), "@"); name != "" {
		return "@" + name
	}
	return ""
}
