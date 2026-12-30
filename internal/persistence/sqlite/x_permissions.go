package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
)

var xPermissionID = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)

func applyXList(ctx context.Context, q sqlExecutor, project string, s channel.Snapshot, targets []channel.AccountPolicy, d channel.Document, id string, e channel.Edit) error {
	e.Members = slices.Clone(e.Members)
	for i, m := range e.Members {
		if (e.Field != "inbound.sender" || e.Op == "remove") && m.RunAs != "" {
			return channel.ErrInvalidPolicy
		}
		if e.Op == "remove" {
			continue
		}
		if e.Field != "outbound.account" && !xPermissionID.MatchString(m.ID) {
			return channel.ErrInvalidPolicy
		}
		switch e.Field {
		case "inbound.account":
			if !slices.ContainsFunc(s.Accounts, func(a channel.AccountPolicy) bool { return (id == "" || a.ID == id) && a.XAccount == m.ID }) {
				return channel.ErrInvalidPolicy
			}
		case "outbound.account":
			if m.ID != "me" {
				return channel.ErrInvalidPolicy
			}
		case "inbound.sender":
			if !s.RequireRunAs {
				if m.RunAs != "" && m.RunAs != models.BootstrapUserID {
					return channel.ErrInvalidPolicy
				}
				m.RunAs = models.BootstrapUserID
			} else if m.RunAs == "" {
				// Previously verified API clients may still submit just the numeric ID.
				if err := q.QueryRowContext(ctx, `SELECT application_user_id FROM x_authorized_users WHERE project_id=? AND x_user_id=? AND verified_by<>''`, project, m.ID).Scan(&m.RunAs); err != nil {
					return channel.ErrInvalidPolicy
				}
			}
			if !canChannelAct(ctx, q, project, m.RunAs, false) {
				return channel.ErrInvalidPolicy
			}
			if e.Op == "add" && slices.ContainsFunc(d.Resolve(id, e.Field, s.Fields[e.Field]).Members, func(old channel.Member) bool { return old.ID == m.ID && old.RunAs != m.RunAs }) {
				return channel.ErrInvalidPolicy
			}
			e.Members[i] = m
		}
		if e.Field == "inbound.account" || e.Field == "outbound.account" {
			continue
		}
		if len(targets) == 0 {
			// A proof with no connection validates only the project default.
			if id == "" && channel.HasBotProof(ctx, channel.BotProof{Field: e.Field, ID: m.ID, Revision: s.Revision}) {
				continue
			}
			return fmt.Errorf("%w. Select an X account to verify this list.", channel.ErrInvalidPolicy)
		}
		for _, a := range targets {
			if channel.HasBotProof(ctx, channel.BotProof{Connection: a.ID, Field: e.Field, ID: m.ID, Revision: a.Revision}) {
				continue
			}
			if _, err := verifiedMember(ctx, q, project, a.ID, e.Field, m); err != nil {
				return err
			}
		}
	}
	return d.Apply(id, e, s.Fields[e.Field])
}

// A project identity can receive mentions on several accounts. Check the final
// selection together so a bulk reassignment is an atomic change.
func syncXLists(ctx context.Context, q sqlExecutor, project string, accounts []channel.AccountPolicy, before, after channel.Document, audit map[string][]string, edits []channel.Edit, bindings string) error {
	var verified [][3]string
	if err := json.Unmarshal([]byte(bindings), &verified); err != nil {
		return err
	}
	touched := map[string]bool{}
	fields := channel.Fields("x")
	for _, a := range accounts {
		for key, f := range fields {
			if !f.List {
				continue
			}
			prior := before.Resolve(a.ID, key, f)
			old := prior.Members
			current := after.Resolve(a.ID, key, f).Members
			// Allow all still requires a current verified sender. Remove that proof
			// when the user removes the sender, including replacement and resets.
			if key == "inbound.sender" {
				// Older Allow all accounts could have verified senders without list
				// entries. Only revoke those identities on explicit remove or replace.
				previous := slices.Clip(old)
				for _, e := range edits {
					if prior.Mode != "all" || e.Field != key || !slices.Contains(e.IDs, a.ID) || (e.Op != "remove" && e.Op != "replace") {
						continue
					}
					for _, row := range verified {
						if row[0] != a.ID || slices.ContainsFunc(previous, func(m channel.Member) bool { return m.ID == row[1] }) {
							continue
						}
						if e.Op == "replace" || slices.Contains(e.Members, channel.Member{ID: row[1]}) {
							previous = append(previous, channel.Member{ID: row[1], RunAs: row[2]})
							audit[a.ID] = append(audit[a.ID], key)
						}
					}
				}
				for _, m := range previous {
					if slices.Contains(current, m) {
						continue
					}
					if _, err := q.ExecContext(ctx, `DELETE FROM channel_verified_members WHERE project_id=? AND connection_id=? AND field=? AND native_id=?`, project, a.ID, key, m.ID); err != nil {
						return err
					}
					if _, ok := touched[m.ID]; !ok {
						touched[m.ID] = false
					}
				}
			}
			if !a.Enabled {
				continue
			}
			for _, m := range current {
				// The OAuth grant already establishes the only valid receiving and
				// posting identities. Defaults may name multiple receiving accounts.
				own := key == "inbound.account" || key == "outbound.account"
				if key == "inbound.account" && a.XAccount != m.ID {
					continue
				}
				changed := !slices.Contains(old, m)
				proof := channel.HasBotProof(ctx, channel.BotProof{Connection: a.ID, Field: key, ID: m.ID, Revision: a.Revision})
				if !changed && !proof {
					continue
				}
				if key == "inbound.sender" && (!canChannelAct(ctx, q, project, m.RunAs, false) || m.ID == a.XAccount) {
					return channel.ErrInvalidPolicy
				}
				if !own && !proof {
					// Direct store callers can only reuse a proof from the existing adapter.
					if _, err := verifiedMember(ctx, q, project, a.ID, key, m); err != nil {
						return err
					}
					continue
				}
				if !changed {
					_, err := verifiedMember(ctx, q, project, a.ID, key, m)
					origin := channel.Origin{ConnectionID: a.ID, Project: project}
					if err == nil && (key != "inbound.sender" || validXSender(ctx, q, origin, m.ID, m.RunAs)) {
						continue
					}
					audit[a.ID] = append(audit[a.ID], key)
				}
				if err := recordPermissionMember(ctx, q, project, a, key, m); err != nil {
					return err
				}
				if key == "inbound.sender" {
					touched[m.ID] = true
				}
			}
		}
	}
	for sender, bound := range touched {
		if err := syncXAuthor(ctx, q, project, sender, bound); err != nil {
			return err
		}
	}
	return nil
}

func syncXAuthor(ctx context.Context, q sqlExecutor, project, sender string, bound bool) error {
	actor, _ := models.PrincipalFromContext(ctx)
	var count int
	var user string
	err := q.QueryRowContext(ctx, `SELECT count(DISTINCT v.run_as),coalesce(min(v.run_as),'') FROM channel_verified_members v
 JOIN channel_connections c ON c.id=v.connection_id AND c.revision=v.revision
 JOIN channel_assignments a USING(project_id,connection_id,grant_revision)
 WHERE v.project_id=? AND a.active AND a.provider='x' AND v.field='inbound.sender' AND v.native_id=?`, project, sender).Scan(&count, &user)
	if err != nil {
		return err
	}
	if count > 0 && !bound {
		return nil
	}
	if count > 1 {
		return fmt.Errorf("%w. X user %s must run as the same user across this project's accounts. Update them together.", channel.ErrInvalidPolicy, sender)
	}
	var id, existing string
	err = q.QueryRowContext(ctx, `SELECT id,CASE WHEN verified_by<>'' THEN application_user_id ELSE '' END FROM x_authorized_users WHERE project_id=? AND x_user_id=?`, project, sender).Scan(&id, &existing)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if count == 0 {
		if id == "" {
			return nil
		}
		if _, err := q.ExecContext(ctx, `DELETE FROM x_authorized_users WHERE id=?`, id); err != nil {
			return err
		}
		return projectAudit(ctx, q, project, actor.UserID, "x.sender_removed", id, "{}")
	}
	if id == "" {
		return createXAuthor(ctx, q, &models.XAuthorizedUser{ProjectID: project, XUserID: sender, ApplicationUserID: user})
	}
	if user == existing {
		return nil
	}
	if _, err := q.ExecContext(ctx, `UPDATE x_authorized_users SET application_user_id=?,verified_by=? WHERE id=?`, user, actor.UserID, id); err != nil {
		return err
	}
	return projectAudit(ctx, q, project, actor.UserID, "x.sender_bound", id, "{}")
}
