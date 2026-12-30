package sqlite

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

const githubSenderField = "inbound.sender"

// Projects inherit the old installation list until the first sender edit. Copy
// only this project's attested identities. Merely opening Permissions, cancelling
// or saving an unrelated action must not change the source of authority.
func legacyGitHubSenders(ctx context.Context, q sqlExecutor, project string) (channel.Rule, error) {
	rows, err := q.QueryContext(ctx, `SELECT lower(a.github_login),coalesce(b.host,''),coalesce(b.external_user_id,0),coalesce(b.application_user_id,'')
 FROM github_authorized_actors a LEFT JOIN github_reviewer_identities b ON b.actor_id=a.id AND b.project_id=? AND b.verified_by<>'' ORDER BY lower(a.github_login)`, project)
	if err != nil {
		return channel.Rule{}, err
	}
	defer rows.Close()
	rule := channel.Rule{Mode: "off"}
	for rows.Next() {
		var m channel.Member
		if err := rows.Scan(&m.ID, &m.GitHubScope, &m.GitHubID, &m.RunAs); err != nil {
			return channel.Rule{}, err
		}
		m.ID = "@" + m.ID
		rule.Mode = "list"
		rule.Members = append(rule.Members, m)
	}
	return rule, rows.Err()
}

// An explicit Off is significant even with an empty list. Never resurrect
// installation-wide access after removing the final sender.
func setGitHubDefault(d channel.Document, rule channel.Rule) {
	if d[""] == nil {
		d[""] = channel.Rules{}
	}
	if rule.Mode == "" {
		rule.Mode = "off"
	}
	d[""][githubSenderField] = rule
}

// Resolve the project's selected account at the point of use, including
// when rechecking queued input inside an existing write transaction.
func githubSenderPolicy(ctx context.Context, q sqlExecutor, project string) (channel.Rule, bool, error) {
	d, _, err := readRules(ctx, q, project, "github")
	if err != nil {
		return channel.Rule{}, false, err
	}
	if _, ok := d[""][githubSenderField]; !ok {
		return channel.Rule{}, false, nil
	}
	var id, scope string
	var enabled, def bool
	var count int
	err = q.QueryRowContext(ctx, `SELECT c.id,c.scope,c.enabled,a.is_default,count(*) OVER () FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id WHERE a.project_id=? AND a.provider='github' AND a.active AND c.legacy=0 ORDER BY a.is_default DESC LIMIT 1`, project).Scan(&id, &scope, &enabled, &def, &count)
	if err == sql.ErrNoRows || err == nil && (!enabled || count > 1 && !def) {
		return channel.Rule{Mode: "off"}, true, nil
	}
	if err != nil {
		return channel.Rule{}, false, err
	}
	rule := d.Resolve(id, githubSenderField, channel.Fields("github")[githubSenderField]).Rule
	rule.Members = slices.DeleteFunc(rule.Members, func(m channel.Member) bool { return m.GitHubScope != "" && m.GitHubScope != scope })
	return rule, true, nil
}

func githubSender(ctx context.Context, q sqlExecutor, project, login string) (channel.Member, bool, error) {
	login = persistence.NormalizeGitHubLogin(login)
	if login == "" {
		return channel.Member{}, false, nil
	}
	rule, scoped, err := githubSenderPolicy(ctx, q, project)
	if err != nil {
		return channel.Member{}, false, err
	}
	if !scoped {
		var allowed bool
		err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM github_authorized_actors WHERE lower(github_login)=?)`, login).Scan(&allowed)
		return channel.Member{}, allowed, err
	}
	m, allowed := matchGitHubSender(rule, login)
	return m, allowed, nil
}

// Only senders with a pinned account require more than a login match.
func matchesGitHubAccount(sender channel.Member, host string, userID int64) bool {
	return sender.GitHubID == 0 || sender.GitHubID == userID && strings.EqualFold(sender.GitHubScope, host)
}

func matchGitHubSender(rule channel.Rule, login string) (channel.Member, bool) {
	if rule.Mode == "list" || rule.Mode == "all" {
		for _, m := range rule.Members {
			if m.ID == "@"+login {
				return m, true
			}
		}
	}
	return channel.Member{}, rule.Mode == "all"
}

// ResolveInboxAssignee reads authorization and the saved identity from the same
// effective rule. A zero ID is valid for legacy logins and unlisted Allow all queries.
func (r *GitHubAuthRepo) ResolveInboxAssignee(ctx context.Context, projectID, githubLogin string) (userID int64, host string, allowed bool, err error) {
	login := persistence.NormalizeGitHubLogin(githubLogin)
	if login == "" {
		return 0, "", false, nil
	}
	rule, scoped, err := githubSenderPolicy(ctx, r.db, projectID)
	if err != nil {
		return 0, "", false, err
	}
	if scoped {
		m, ok := matchGitHubSender(rule, login)
		if !ok || m.ID == "" || m.GitHubID != 0 {
			return m.GitHubID, m.GitHubScope, ok, nil
		}
		// Copied legacy logins can still have an ID in the original actor
		// record, just as in ListAuthorizedInboxAssignees.
		err = r.db.QueryRowContext(ctx, `SELECT coalesce(max(github_user_id),0) FROM github_authorized_actors WHERE lower(github_login)=?`, login).Scan(&userID)
		return userID, "", err == nil, err
	}
	err = r.db.QueryRowContext(ctx, `SELECT coalesce(b.external_user_id,a.github_user_id,0),coalesce(b.host,'')
 FROM github_authorized_actors a LEFT JOIN github_reviewer_identities b ON b.actor_id=a.id AND b.project_id=? AND b.verified_by<>''
 WHERE lower(a.github_login)=?`, projectID, login).Scan(&userID, &host)
	if err == sql.ErrNoRows {
		return 0, "", false, nil
	}
	return userID, host, err == nil, err
}

func (r *GitHubAuthRepo) IsProjectActorAuthorized(ctx context.Context, projectID, githubLogin string) (bool, error) {
	_, ok, err := githubSender(ctx, r.db, projectID, githubLogin)
	return ok, err
}

// Allow all permits an explicitly requested login. Scheduled inbox discovery
// still enumerates only configured assignees, never the entire GitHub directory.
func (r *GitHubAuthRepo) ListAuthorizedInboxAssignees(ctx context.Context, projectID string) ([]models.GitHubAuthorizedActor, error) {
	rule, scoped, err := githubSenderPolicy(ctx, r.db, projectID)
	if err != nil {
		return nil, err
	}
	if scoped && rule.Mode != "list" && rule.Mode != "all" {
		return nil, nil
	}
	legacy, err := r.listAuthorizedActors(ctx, `SELECT id,github_user_id,github_login,display_name,permission,added_at,added_by FROM github_authorized_actors ORDER BY lower(github_login)`)
	if err != nil || !scoped {
		return legacy, err
	}
	names := map[string]models.GitHubAuthorizedActor{}
	for _, a := range legacy {
		names[strings.ToLower(a.GitHubLogin)] = a
	}
	var actors []models.GitHubAuthorizedActor
	for _, m := range rule.Members {
		login := persistence.NormalizeGitHubLogin(m.ID)
		a, ok := names[login]
		if !ok {
			a = models.GitHubAuthorizedActor{GitHubLogin: login, DisplayName: login, Permission: "triage"}
		}
		if m.GitHubID > 0 {
			a.GitHubUserID = &m.GitHubID
		}
		actors = append(actors, a)
	}
	return actors, nil
}

// An account override can enable a dormant Run as mapping without naming a
// user in the edit. Members may retain active grants and inherit active defaults.
func checkPersonalGitHubSenders(actor string, before, defaults, after channel.Effective) error {
	if after.Mode == "off" {
		return nil
	}
	granted := map[channel.Member]bool{}
	for _, rule := range []channel.Effective{before, defaults} {
		if rule.Mode != "off" {
			for _, m := range rule.Members {
				granted[m] = true
			}
		}
	}
	for _, m := range after.Members {
		if m.RunAs != "" && m.RunAs != actor && !granted[m] {
			return persistence.ErrProjectDenied
		}
	}
	return nil
}

// The client may echo a previewed ID as a precondition. Only the adapter's
// current lookup, tied to a server-owned connection revision, can attest it.
func applyGitHubSender(ctx context.Context, q sqlExecutor, project string, s channel.Snapshot, d channel.Document, id string, e channel.Edit) error {
	if e.RunAs != "" {
		return channel.ErrInvalidPolicy
	}
	field := s.Fields[githubSenderField]
	if len(field.Modes) == 0 {
		return persistence.ErrProjectDenied
	}
	e.Members = slices.Clone(e.Members)
	for i, m := range e.Members {
		login := persistence.NormalizeGitHubLogin(m.ID)
		if login == "" || m.RunAs != "" && (e.Op == "remove" || !s.RequireRunAs || !canChannelAct(ctx, q, project, m.RunAs, false)) {
			return channel.ErrInvalidPolicy
		}
		member := channel.Member{ID: "@" + login, RunAs: m.RunAs}
		if e.Op != "remove" {
			for _, a := range s.Accounts {
				if id != "" && a.ID != id {
					continue
				}
				uid := channel.GitHubLookupID(ctx, channel.GitHubLookup{Connection: a.ID, Revision: a.Revision, Login: login})
				if uid <= 0 {
					return channel.ErrInvalidPolicy
				}
				scope := a.Scope
				if !a.Enabled || scope == "" {
					return channel.ErrInvalidPolicy
				}
				if member.GitHubID != 0 && (member.GitHubID != uid || member.GitHubScope != scope) {
					return channel.ErrInvalidPolicy
				}
				if (m.GitHubID != 0 && m.GitHubID != uid) || (m.GitHubScope != "" && m.GitHubScope != scope) {
					return channel.ErrConflict
				}
				member.GitHubID, member.GitHubScope = uid, scope
			}
			if member.GitHubID == 0 {
				return channel.ErrInvalidPolicy
			}
		}
		e.Members[i] = member
	}
	if err := d.Apply(id, e, field); err != nil {
		return err
	}
	setGitHubDefault(d, d[""][githubSenderField])
	return nil
}
