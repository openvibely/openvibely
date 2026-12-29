package sqlite

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// ImportBot migrates a verified singleton once. No legacy rows are deleted.
// A global sender receives at most one project, even when the user is an owner.
func (s *ChannelStore) ImportBot(ctx context.Context, c channel.Connection, sealed []byte, offset string) (int, error) {
	org, ok := persistence.MaintenanceOrg(ctx)
	if !ok || org != models.DefaultOrgID || !channel.IsBot(c.Provider) || c.ID != "imported-"+c.Provider || len(sealed) == 0 {
		return 0, channel.ErrUnavailable
	}
	unresolved := 0
	err := withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		var exists bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_connections WHERE id=?)`, c.ID).Scan(&exists); err != nil || exists {
			return err
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO channel_connections(id,provider,owner_kind,owner_id,org_id,scope,account,display_name,credential_ref,enabled) VALUES(?,?,'organization',?,?,?,?,?,'channel_bots',1)`, c.ID, c.Provider, org, org, c.Scope, c.Account, c.DisplayName); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO channel_mailboxes VALUES(?,?)`, c.ID, sealed); err != nil {
			return err
		}
		legacy := "legacy:" + c.Provider
		// A pre-upgrade receipt closes admission across all future projects.
		if _, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO channel_bot_events SELECT ?,event_id,x'5b5d' FROM channel_receipts WHERE connection_id=?`, c.ID, legacy); err != nil {
			return err
		}
		if c.Provider == "slack" {
			if _, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO channel_bot_events SELECT ?,event_key,x'5b5d' FROM slack_inbound_receipts WHERE substr(event_key,1,length(?)+1)=?||'|'`, c.ID, c.Scope, c.Scope); err != nil {
				return err
			}
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO channel_runtime(connection_id,checkpoint,pagination) SELECT ?,coalesce(nullif(checkpoint,''),?),pagination FROM channel_runtime WHERE connection_id=?`, c.ID, offset, legacy); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO channel_runtime(connection_id,checkpoint) VALUES(?,?)`, c.ID, offset); err != nil {
			return err
		}
		rows, err := q.QueryContext(ctx, `SELECT project_id FROM project_organizations WHERE org_id=?`, org)
		if err != nil {
			return err
		}
		var projects []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			if !models.IsAggregateProject(id) {
				projects = append(projects, id)
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		query := map[string]string{
			"telegram": `SELECT CAST(a.telegram_user_id AS TEXT),a.application_user_id,a.mapping_review,coalesce(p.project_id,'') FROM telegram_authorized_users a LEFT JOIN telegram_user_projects p ON p.telegram_user_id=CAST(a.telegram_user_id AS TEXT)`,
			"discord":  `SELECT a.discord_user_id,coalesce(i.application_user_id,''),a.mapping_review,coalesce(p.project_id,'') FROM discord_authorized_users a LEFT JOIN discord_user_projects p USING(discord_user_id) LEFT JOIN discord_sender_identities i ON i.allowlist_id=a.id AND i.verified_by<>''`,
			"slack":    `SELECT a.slack_user_id,coalesce(i.application_user_id,''),a.mapping_review,coalesce(p.project_id,'') FROM slack_authorized_users a LEFT JOIN slack_user_projects p ON p.slack_user_id=a.slack_user_id AND p.slack_team_id=?1 LEFT JOIN slack_sender_identities i ON i.allowlist_id=a.id AND i.team_id=?1 AND i.verified_by<>'' WHERE a.team_id='' OR a.team_id=?1`,
		}[c.Provider]
		var args []any
		if c.Provider == "slack" {
			args = append(args, c.Scope)
		}
		rows, err = q.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		type sender struct {
			id, actor, project string
			review             bool
		}
		var users []sender
		for rows.Next() {
			var u sender
			if err := rows.Scan(&u.id, &u.actor, &u.review, &u.project); err != nil {
				rows.Close()
				return err
			}
			users = append(users, u)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		byProject := map[string][]channel.Member{}
		for _, u := range users {
			if c.Provider != "slack" {
				n, err := strconv.ParseUint(u.id, 10, 64)
				if err != nil || n == 0 || strconv.FormatUint(n, 10) != u.id {
					unresolved++
					continue
				}
			} else if !strings.HasPrefix(u.id, "U") {
				unresolved++
				continue
			}
			// Disabling login does not approve a pending legacy mapping.
			if u.review || !s.emailAuthOff && u.actor == "" {
				unresolved++
				continue
			}
			actor := u.actor
			if s.emailAuthOff {
				actor = models.BootstrapUserID
				u.actor = ""
			}
			var candidates []string
			for _, pid := range projects {
				if (u.project == "" || u.project == pid) && canChannelAct(ctx, q, pid, actor, false) {
					candidates = append(candidates, pid)
				}
			}
			if len(candidates) != 1 {
				unresolved++
				continue
			}
			pid := candidates[0]
			byProject[pid] = append(byProject[pid], channel.Member{ID: u.id, RunAs: u.actor})
		}
		for _, project := range projects {
			var other bool
			if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id WHERE a.project_id=? AND a.provider=? AND c.legacy=0)`, project, c.Provider).Scan(&other); err != nil {
				return err
			}
			if other {
				unresolved += len(byProject[project])
				continue
			}
			rules := channel.Rules{"inbound.sender": {Mode: "list", Members: append([]channel.Member{}, byProject[project]...)}, "inbound.user": {Mode: "all"}, "actions.send": {Mode: "allow"}, "actions.reply": {Mode: "allow"}}
			group, dm := "channel", "user"
			if c.Provider == "telegram" {
				group, dm = "chat", "chat"
			} else {
				rules["actions.dm"] = channel.Rule{Mode: "allow"}
			}
			rules["inbound."+group] = channel.Rule{Mode: "all"}
			var explicit bool
			if err := q.QueryRowContext(ctx, `SELECT lower(coalesce(nullif(trim((SELECT value FROM app_settings WHERE key='send_message_allow_explicit_targets:'||?)),''),(SELECT value FROM app_settings WHERE key='send_message_allow_explicit_targets'),''))='true'`, project).Scan(&explicit); err != nil {
				return err
			}
			mode := "list"
			if explicit {
				mode = "all"
			}
			for _, key := range []string{group, dm} {
				rules["outbound."+key] = channel.Rule{Mode: mode, Members: []channel.Member{}}
			}
			add := func(kind, id string) {
				key := "outbound." + kind
				v, ok := rules[key]
				if !ok {
					return
				}
				for _, m := range v.Members {
					if m.ID == id {
						return
					}
				}
				v.Members = append(v.Members, channel.Member{ID: id})
				rules[key] = v
			}
			// These were explicit legacy direct-recipient exceptions, independent of new intake.
			for _, user := range byProject[project] {
				add(dm, user.ID)
			}
			rows, err := q.QueryContext(ctx, `SELECT target_kind,target_id,thread_id FROM channel_targets WHERE project_id=? AND platform=? AND connection_id IN ('',?)`, project, c.Provider, legacy)
			if err != nil {
				return err
			}
			targets := 0
			for rows.Next() {
				var kind, id, thread string
				if err := rows.Scan(&kind, &id, &thread); err != nil {
					rows.Close()
					return err
				}
				targets++
				if thread != "" && c.Provider != "telegram" && !explicit {
					unresolved++
					continue
				}
				if c.Provider == "telegram" && thread != "" {
					id += ":" + thread
				}
				if c.Provider == "slack" && strings.HasPrefix(id, "D") {
					kind = "user"
				}
				add(kind, id)
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if targets == 0 && len(byProject[project]) == 0 {
				continue
			}
			doc, rev, err := readRules(ctx, q, project, c.Provider)
			if err != nil {
				return err
			}
			if rev != 0 {
				unresolved++
				continue
			}
			if _, err := q.ExecContext(ctx, `INSERT INTO channel_assignments(project_id,connection_id,provider,is_default) VALUES(?,?,?,1)`, project, c.ID, c.Provider); err != nil {
				return err
			}
			if _, err := q.ExecContext(ctx, `UPDATE channel_targets SET connection_id=? WHERE project_id=? AND platform=? AND connection_id IN ('',?)`, c.ID, project, c.Provider, legacy); err != nil {
				return err
			}
			n, err := importBotOrigins(ctx, q, c, project, byProject[project])
			if err != nil {
				return err
			}
			unresolved += n
			doc[c.ID] = rules
			raw, err := json.Marshal(doc)
			if err != nil {
				return err
			}
			if _, err := q.ExecContext(ctx, `INSERT INTO channel_permissions VALUES(?,?,1,?)`, project, c.Provider, string(raw)); err != nil {
				return err
			}
			for field, rule := range rules {
				for _, m := range rule.Members {
					if _, err := q.ExecContext(ctx, `INSERT INTO channel_verified_members VALUES(?,?,?,?,?,1,1)`, project, c.ID, field, m.ID, m.RunAs); err != nil {
						return err
					}
				}
			}
		}
		if unresolved > 0 {
			_, err = q.ExecContext(ctx, `UPDATE channel_connections SET config=json_object('review',?) WHERE id=?`, unresolved, c.ID)
		}
		return err
	})
	return unresolved, err
}

// importBotOrigins binds only records with matching native sender, account,
// project and author evidence. Preserve old context rows for recovery.
func importBotOrigins(ctx context.Context, q sqlExecutor, c channel.Connection, project string, users []channel.Member) (int, error) {
	actors := map[string]string{}
	for _, m := range users {
		actor := m.RunAs
		if actor == "" {
			actor = models.BootstrapUserID
		}
		actors[m.ID] = actor
	}
	// Project, workspace and sender are checked independently. Old Discord
	// context lacks a DM flag, so a live lookup must still confirm channel type.
	// Reassignment must not transfer historical work. Where recorded, both
	// the task author and verified provenance must agree with today's binding.
	tasks := map[string]string{
		"slack": `SELECT t.id,s.slack_user_id,s.slack_channel_id,s.slack_thread_ts,'',s.slack_team_id,
			coalesce(t.author_user_id,''),coalesce(p.user_id,''),
			p.task_id IS NULL OR (p.project_id=t.project_id AND p.team_id=s.slack_team_id AND p.external_user_id=s.slack_user_id)
			FROM tasks t JOIN slack_task_context s ON s.task_id=t.id LEFT JOIN slack_task_provenance p ON p.task_id=t.id`,
		"discord": `SELECT t.id,s.discord_user_id,s.discord_channel_id,s.discord_message_id,s.discord_thread_id,'',
			coalesce(t.author_user_id,''),coalesce(p.user_id,''),
			p.task_id IS NULL OR (p.project_id=t.project_id AND p.external_user_id=s.discord_user_id)
			FROM tasks t JOIN discord_task_context s ON s.task_id=t.id LEFT JOIN discord_task_provenance p ON p.task_id=t.id`,
		"telegram": `SELECT t.id,CAST(coalesce(s.external_user_id,CASE WHEN t.telegram_chat_id>0 THEN t.telegram_chat_id ELSE 0 END) AS TEXT),
			CAST(t.telegram_chat_id AS TEXT),'','','',coalesce(t.author_user_id,''),coalesce(s.user_id,''),
			s.task_id IS NULL OR t.telegram_chat_id<0 OR s.external_user_id=t.telegram_chat_id
			FROM tasks t LEFT JOIN telegram_task_provenance s ON s.task_id=t.id`,
	}[c.Provider] + ` WHERE t.project_id=? AND t.created_via=? AND NOT EXISTS(SELECT 1 FROM channel_origins WHERE kind='task' AND resource_id=t.id)`
	inputs := `SELECT id,` + map[string]string{"slack": `slack_user_id,slack_channel_id,slack_thread_ts,'',slack_team_id`, "discord": `discord_user_id,discord_channel_id,discord_message_id,discord_thread_id,''`, "telegram": `CAST(CASE WHEN telegram_user_id>0 THEN telegram_user_id ELSE telegram_chat_id END AS TEXT),CAST(telegram_chat_id AS TEXT),'','',''`}[c.Provider] + `,author_user_id,'',1 FROM thread_inputs i WHERE project_id=? AND source=? AND channel_connection_id IN ('','legacy:'||source) AND NOT EXISTS(SELECT 1 FROM channel_origins WHERE kind='input' AND resource_id=i.id)`
	unresolved := 0
	for _, kind := range []string{"task", "input"} {
		query := tasks
		if kind == "input" {
			query = inputs
		}
		rows, err := q.QueryContext(ctx, query, project, c.Provider)
		if err != nil {
			return 0, err
		}
		pending := map[string]channel.Origin{}
		for rows.Next() {
			var id, sender, conversation, parent, thread, team, author, verified string
			var consistent bool
			if err := rows.Scan(&id, &sender, &conversation, &parent, &thread, &team, &author, &verified, &consistent); err != nil {
				rows.Close()
				return 0, err
			}
			actor := actors[sender]
			identityMismatch := !consistent || author != "" && author != actor || verified != "" && verified != actor
			if actor == "" || identityMismatch || conversation == "" || conversation == "0" || c.Provider == "slack" && (team != c.Scope || parent == "") || c.Provider == "discord" && parent == "" {
				unresolved++
				continue
			}
			o := channel.Origin{Provider: c.Provider, Project: project, ConnectionID: c.ID, Account: c.Account, Scope: c.Scope, Revision: 1, Assignment: 1, Principal: actor, Sender: sender, Conversation: conversation, Parent: parent, AdmissionTarget: conversation, TargetKind: "channel"}
			switch c.Provider {
			case "telegram":
				o.TargetKind = "chat"
			case "slack":
				if strings.HasPrefix(conversation, "D") {
					o.TargetKind = "user"
					o.AdmissionTarget = sender
				}
			case "discord":
				if thread != "" {
					if thread == conversation {
						unresolved++
						continue
					}
					o.Conversation = thread
				}
			}
			pending[id] = o
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return 0, err
		}
		rows.Close()
		for id, o := range pending {
			if err := rememberChannel(ctx, q, kind, id, o); err != nil {
				return 0, err
			}
			if kind == "input" {
				if _, err := q.ExecContext(ctx, `UPDATE thread_inputs SET channel_connection_id=? WHERE id=?`, c.ID, id); err != nil {
					return 0, err
				}
				continue
			}
			raw, err := json.Marshal(o)
			if err != nil {
				return 0, err
			}
			if _, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO channel_origins(kind,resource_id,project_id,connection_id,origin) SELECT 'execution',id,?,?,? FROM executions WHERE task_id=? AND is_followup=0 AND coalesce(author_user_id,'') IN ('',?)`, project, c.ID, string(raw), id, o.Principal); err != nil {
				return 0, err
			}
		}
	}
	return unresolved, nil
}
