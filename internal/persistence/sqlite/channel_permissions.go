package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func readRules(ctx context.Context, q sqlExecutor, project, provider string) (channel.Document, int64, error) {
	d := channel.Document{}
	var rev int64
	var raw string
	err := q.QueryRowContext(ctx, `SELECT revision,rules FROM channel_permissions WHERE project_id=? AND provider=?`, project, provider).Scan(&rev, &raw)
	if err == sql.ErrNoRows {
		return d, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	err = json.Unmarshal([]byte(raw), &d)
	return d, rev, err
}

func validXSender(ctx context.Context, q sqlExecutor, o channel.Origin, sender, principal string) bool {
	valid, err := lookupXSender(ctx, q, o, sender, principal)
	return err == nil && valid
}

func lookupXSender(ctx context.Context, q sqlExecutor, o channel.Origin, sender, principal string) (bool, error) {
	var valid bool
	err := q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM x_grants WHERE connection=?) OR EXISTS(SELECT 1 FROM x_authorized_users WHERE project_id=? AND x_user_id=? AND verified_by<>'' AND application_user_id=?)`, o.ConnectionID, o.Project, sender, principal).Scan(&valid)
	return valid, err
}

// RecordMember is internal to trusted adapters. Never pass browser data here.
// A changed binding must first be explicitly revoked by the identity service.
func (s *ChannelStore) RecordMember(ctx context.Context, o channel.Origin, key string, m channel.Member, revoke bool) error {
	if !channel.Fields(o.Provider)[key].List || m.ID == "" || (key == "inbound.sender") != (m.RunAs != "") {
		return channel.ErrInvalidPolicy
	}
	return s.withReviewTx(ctx, func(q sqlExecutor, files *staleFiles) error {
		live, err := resolveChannel(ctx, q, o.Project, o.Provider, o.ConnectionID)
		if err != nil || o.Assignment == 0 || !live.Matches(o) {
			return channel.ErrUnavailable
		}
		if revoke {
			if err := channelChange(q.ExecContext(ctx, `DELETE FROM channel_verified_members WHERE project_id=? AND connection_id=? AND field=? AND native_id=? AND run_as=?`, o.Project, o.ConnectionID, key, m.ID, m.RunAs)); err != nil {
				return err
			}
			if o.Provider == "x" {
				return files.recheckX(ctx, q, o.Project, o.ConnectionID, 0, 0)
			}
			return nil
		}
		// A sender lookup can finish after the project binding was revoked or replaced.
		if o.Provider == "x" && key == "inbound.sender" && !validXSender(ctx, q, o, m.ID, m.RunAs) {
			return channel.ErrUnavailable
		}
		return channelChange(q.ExecContext(ctx, `INSERT INTO channel_verified_members(project_id,connection_id,field,native_id,run_as,revision,grant_revision) VALUES(?,?,?,?,?,?,?) ON CONFLICT DO UPDATE SET revision=excluded.revision,grant_revision=excluded.grant_revision WHERE run_as=excluded.run_as`, o.Project, o.ConnectionID, key, m.ID, m.RunAs, o.Revision, o.Assignment))
	})
}
func verifiedMember(ctx context.Context, q sqlExecutor, project, id, key string, m channel.Member) (channel.Member, error) {
	if key == "outbound.email" || key == "inbound.sender" || key == "outbound.repository" {
		var ref, scope string
		if err := q.QueryRowContext(ctx, `SELECT credential_ref,scope FROM channel_connections WHERE id=?`, id).Scan(&ref, &scope); err != nil {
			if err != sql.ErrNoRows {
				return m, err
			}
			return m, channel.ErrInvalidPolicy
		}
		if ref == "channel_mailboxes" {
			if !channel.ValidAddress(m.ID) || m.RunAs != "" && key != "inbound.sender" {
				return m, channel.ErrInvalidPolicy
			}
			return m, verifyMemberRole(ctx, q, project, m.RunAs)
		}
		if ref == "native:named" || ref == "native:personal" || ref == "native:app" {
			if key != "outbound.repository" || m.RunAs != "" || !channel.ValidRepository(scope, m.ID) {
				return m, channel.ErrInvalidPolicy
			}
			return m, nil
		}
	}
	var run string
	err := q.QueryRowContext(ctx, `SELECT v.run_as FROM channel_verified_members v JOIN channel_connections c ON c.id=v.connection_id JOIN channel_assignments a USING(project_id,connection_id) WHERE v.project_id=? AND v.connection_id=? AND v.field=? AND v.native_id=? AND v.revision=c.revision AND v.grant_revision=a.grant_revision AND a.active=1`, project, id, key, m.ID).Scan(&run)
	if err != nil && err != sql.ErrNoRows {
		return m, err
	}
	if err == sql.ErrNoRows || m.RunAs != "" && run != m.RunAs {
		return m, channel.ErrInvalidPolicy
	}
	m.RunAs = run
	return m, verifyMemberRole(ctx, q, project, run)
}

func verifyMemberRole(ctx context.Context, q sqlExecutor, project, user string) error {
	if user == "" {
		return nil
	}
	allowed, err := channelRoleAllows(ctx, q, project, user, false)
	if err != nil {
		return err
	}
	if !allowed {
		return channel.ErrInvalidPolicy
	}
	return nil
}

func canChannelAct(ctx context.Context, q sqlExecutor, project, user string, manage bool) bool {
	allowed, err := channelRoleAllows(ctx, q, project, user, manage)
	return err == nil && allowed
}

func channelRoleAllows(ctx context.Context, q sqlExecutor, project, user string, manage bool) (bool, error) {
	role, err := projectRole(ctx, q, user, project)
	return role == "owner" || role == "maintainer" || !manage && role == "editor", err
}

func policyAccounts(ctx context.Context, q sqlExecutor, project, provider string) ([]channel.AccountPolicy, map[string]bool, error) {
	// Keep paused assignments in the version and ownership checks. Only live
	// accounts participate in edits and provider lookups.
	rows, err := q.QueryContext(ctx, `SELECT c.id,c.display_name,c.bot_username,c.enabled,c.revision,a.revision,c.owner_kind,c.owner_id,c.scope,CASE WHEN c.provider='x' AND c.credential_ref='x_grants' THEN c.account ELSE '' END
		FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id
		WHERE a.project_id=? AND a.provider=? AND a.active=1 AND c.legacy=0
		AND (c.credential_ref<>'channel_bots' OR coalesce(json_extract(nullif(c.config,''),'$.disconnected'),0)=0)
		AND (a.provider<>'x' OR NOT EXISTS (SELECT 1 FROM x_grants g WHERE g.connection=c.id AND length(g.sealed)=0))
		ORDER BY c.id`, project, provider)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var accounts []channel.AccountPolicy
	owners := map[[2]string][]string{}
	for rows.Next() {
		var a channel.AccountPolicy
		var owner [2]string
		var username string
		if err := rows.Scan(&a.ID, &a.Name, &username, &a.Enabled, &a.Revision, &a.Assignment, &owner[0], &owner[1], &a.Scope, &a.XAccount); err != nil {
			return nil, nil, err
		}
		a.Name = channel.BotLabel(a.Name, username)
		accounts = append(accounts, a)
		owners[owner] = append(owners[owner], a.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	denied := map[string]bool{}
	for owner, ids := range owners {
		if err := authorizeChannelOwner(ctx, q, owner[0], owner[1], project); err == persistence.ErrProjectDenied {
			for _, id := range ids {
				denied[id] = true
			}
		} else if err != nil {
			return nil, nil, err
		}
	}
	if len(accounts) == 0 {
		return nil, nil, channel.ErrUnavailable
	}
	if len(denied) == len(accounts) {
		return nil, nil, persistence.ErrProjectDenied
	}
	return accounts, denied, nil
}
func policyVersion(project string, s channel.Snapshot, all []channel.AccountPolicy, bindings string) string {
	dependencies := []any{project, s.Provider, s.Revision, bindings, s.RequireRunAs}
	for _, a := range all {
		dependencies = append(dependencies, a.ID, a.Revision, a.Assignment)
	}
	b, _ := json.Marshal(dependencies)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// Annotate the effective lists only. Revocation does not remove a policy entry
// or change its stored Run as assignment.
func markUnverifiedSenders(ctx context.Context, q sqlExecutor, project string, snap channel.Snapshot, bindings string) error {
	const key = "inbound.sender"
	github := snap.Provider == "github"
	managedX := snap.Provider == "x" && snap.DirectMembers
	if snap.Provider == "email" || (channel.IsBot(snap.Provider) && snap.DirectMembers && !snap.RequireRunAs) {
		return nil
	}
	defaults, ok := snap.Defaults[key]
	if !ok {
		return nil
	}
	var rows [][3]string
	if !github {
		if err := json.Unmarshal([]byte(bindings), &rows); err != nil {
			return err
		}
	}
	verified := make(map[[3]string]bool, len(rows))
	xActors := map[string]string{}
	for _, row := range rows {
		verified[row] = true
		if managedX {
			xActors[row[1]] = row[2]
		}
	}
	actor, _ := models.PrincipalFromContext(ctx)
	eligible := map[string]bool{}
	staleDefaults := map[string]bool{}
	inherited := false
	for _, a := range snap.Accounts {
		v := a.Values[key]
		// Prior X verification was independent of the configured access list.
		// Show active Allow all identities so they can be removed in Permissions.
		if managedX && v.Mode == "all" {
			v.Members = slices.Clip(v.Members)
			for _, row := range rows {
				if row[0] == a.ID && !slices.ContainsFunc(v.Members, func(m channel.Member) bool { return m.ID == row[1] }) {
					v.Members = append(v.Members, channel.Member{ID: row[1], RunAs: row[2]})
				}
			}
			v.Count = len(v.Members)
		}
		inherited = inherited || v.InheritsList
		for _, m := range v.Members {
			verifiedHere := verified[[3]string{a.ID, m.ID, m.RunAs}]
			if github {
				// Historical GitHub logins need no Run as mapping for scanning.
				verifiedHere = m.GitHubScope == "" || m.GitHubScope == a.Scope
				if verifiedHere && (m.RunAs == "" || !snap.RequireRunAs) {
					continue
				}
			}
			if _, checked := eligible[m.RunAs]; !checked {
				eligible[m.RunAs] = canChannelAct(ctx, q, project, m.RunAs, false)
				// Personal GitHub owners can only select themselves. Supply labels
				// for existing assignments on visible accounts outside that picker.
				if snap.OwnSendersOnly && snap.RequireRunAs && eligible[m.RunAs] && m.RunAs != actor.UserID {
					var username, name string
					if err := q.QueryRowContext(ctx, `SELECT username,display_name FROM users WHERE id=?`, m.RunAs).Scan(&username, &name); err != nil {
						return err
					}
					if name == "" {
						name = username
					} else {
						name += " (" + username + ")"
					}
					snap.ReadOnlyRunAs[m.RunAs] = name
				}
			}
			if verifiedHere && eligible[m.RunAs] {
				continue
			}
			// Keep these entries inactive during automatic verification. X also
			// requires a single Run as user across the project's accounts.
			if !eligible[m.RunAs] || managedX && (m.ID == a.XAccount || xActors[m.ID] != "" && xActors[m.ID] != m.RunAs) {
				v.IneligibleSenderIDs = append(v.IneligibleSenderIDs, m.ID)
			}
			v.UnverifiedIDs = append(v.UnverifiedIDs, m.ID)
			if v.InheritsList {
				staleDefaults[m.ID] = true
			}
		}
		a.Values[key] = v
	}
	// Defaults require verification on every account inheriting the list.
	for _, m := range defaults.Members {
		if (!inherited && !github && !managedX) || staleDefaults[m.ID] {
			defaults.UnverifiedIDs = append(defaults.UnverifiedIDs, m.ID)
		}
	}
	snap.Defaults[key] = defaults
	return nil
}

// A reconnected account can inherit a list it can only partially verify. Show
// the same missing proofs that runtime authorization treats as inactive.
func markUnverifiedAccountLists(ctx context.Context, q sqlExecutor, project string, snap channel.Snapshot) error {
	rows, err := q.QueryContext(ctx, `SELECT v.connection_id,v.field,v.native_id,v.destination_name FROM channel_verified_members v
        JOIN channel_connections c ON c.id=v.connection_id AND c.revision=v.revision
        JOIN channel_assignments a USING(project_id,connection_id,grant_revision)
        WHERE v.project_id=? AND a.provider=? AND a.active=1 AND v.run_as=''`, project, snap.Provider)
	if err != nil {
		return err
	}
	defer rows.Close()
	verified := map[[3]string]string{}
	for rows.Next() {
		var k [3]string
		var name string
		if err := rows.Scan(&k[0], &k[1], &k[2], &name); err != nil {
			return err
		}
		verified[k] = name
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range snap.Accounts {
		for key, v := range a.Values {
			if key == "inbound.sender" && (snap.RequireRunAs || snap.Provider == "x") {
				continue
			}
			for _, m := range v.Members {
				if snap.Provider == "x" && key == "inbound.account" && a.XAccount != m.ID {
					continue
				}
				if name, ok := verified[[3]string{a.ID, key, m.ID}]; !ok {
					v.UnverifiedIDs = append(v.UnverifiedIDs, m.ID)
				} else if name != "" {
					if v.DestinationNames == nil {
						v.DestinationNames = map[string]string{}
					}
					v.DestinationNames[m.ID] = name
				}
			}
			a.Values[key] = v
		}
	}
	return nil
}

func applyEdit(ctx context.Context, q sqlExecutor, project string, s channel.Snapshot, d channel.Document, e channel.Edit) error {
	f := s.Fields[e.Field]
	githubSender := s.Provider == "github" && e.Field == githubSenderField
	managedX := s.Provider == "x" && s.DirectMembers
	emailSender := !githubSender && !managedX && s.RequireRunAs && e.Field == "inbound.sender"
	if !githubSender {
		for _, m := range e.Members {
			if m.GitHubID != 0 || m.GitHubScope != "" {
				return channel.ErrInvalidPolicy
			}
		}
	}
	validActor := func(id string, required bool) bool {
		if !required {
			return id == ""
		}
		return id != "" && canChannelAct(ctx, q, project, id, false)
	}
	if !validActor(e.RunAs, emailSender && e.Op == "mode" && e.Mode == "all") {
		return channel.ErrInvalidPolicy
	}
	if len(e.IDs) == 0 || len(f.Modes) == 0 {
		return channel.ErrInvalidPolicy
	}
	seen := map[string]bool{}
	for _, id := range e.IDs {
		if seen[id] || id == "" && len(e.IDs) != 1 {
			return channel.ErrInvalidPolicy
		}
		seen[id] = true
		targets := s.Accounts
		if id != "" {
			i := slices.IndexFunc(targets, func(a channel.AccountPolicy) bool { return a.ID == id })
			if i < 0 {
				return channel.ErrInvalidPolicy
			}
			targets = targets[i : i+1]
			// Rejoining the default list can introduce members never verified here.
			if !githubSender && !managedX && (e.Op == "reset_list" || e.Op == "defaults") && d[id][e.Field].Members != nil {
				for _, m := range d[""][e.Field].Members {
					if err := bindBotProof(ctx, q, project, targets[0], e.Field, m); err != nil {
						return err
					}
					if _, err := verifiedMember(ctx, q, project, id, e.Field, m); err != nil {
						return err
					}
				}
			}
		} else if len(e.Members) > 0 && e.Op != "remove" {
			targets = nil
			for _, a := range s.Accounts {
				if d[a.ID][e.Field].Members == nil {
					targets = append(targets, a)
				}
			}
		}
		if managedX && f.List {
			if err := applyXList(ctx, q, project, s, targets, d, id, e); err != nil {
				return err
			}
			continue
		}
		if githubSender {
			if err := applyGitHubSender(ctx, q, project, s, d, id, e); err != nil {
				return err
			}
			continue
		}
		var existing map[string]string
		if e.Op == "add" {
			existing = make(map[string]string)
			for _, member := range d.Resolve(id, e.Field, f).Members {
				existing[member.ID] = member.RunAs
			}
		}
		edit := e
		edit.Members = slices.Clone(e.Members)
		for i, m := range edit.Members {
			if s.Provider == "email" && e.Field == "inbound.sender" {
				if strings.ContainsAny(m.ID, "\r\n\x00") {
					return channel.ErrInvalidPolicy
				}
				m.ID = strings.ToLower(strings.TrimSpace(m.ID))
				if !channel.ValidAddress(m.ID) || !validActor(m.RunAs, emailSender && e.Op != "remove") {
					return channel.ErrInvalidPolicy
				}
				edit.Members[i] = m
				// Mailbox addresses need no verified account directory. Defaults
				// can be prepared even when every mailbox overrides the list.
				continue
			}
			if e.Op == "remove" {
				if m.RunAs != "" {
					return channel.ErrInvalidPolicy
				}
				continue
			}
			runAs, found := existing[m.ID]
			if found {
				if m.RunAs != "" && m.RunAs != runAs {
					return channel.ErrInvalidPolicy
				}
				// A fresh bot check can restore a saved entry on a new grant.
				// Keep the stored mapping even for ID-only requests.
				m.RunAs = runAs
			}
			// New entries require a receiving installation to verify them.
			if !found && len(targets) == 0 {
				return channel.ErrInvalidPolicy
			}
			for _, a := range targets {
				if channel.IsBot(s.Provider) && channel.HasBotProof(ctx, channel.BotProof{Connection: a.ID, Field: e.Field, ID: m.ID, Revision: a.Revision}) {
					if !validActor(m.RunAs, emailSender) {
						return channel.ErrInvalidPolicy
					}
					if err := bindBotProof(ctx, q, project, a, e.Field, m); err != nil {
						return err
					}
				} else if found {
					continue
				}
				var err error
				m, err = verifiedMember(ctx, q, project, a.ID, e.Field, m)
				if err != nil {
					return err
				}
			}
			edit.Members[i] = m
		}
		if err := d.Apply(id, edit, f); err != nil {
			return err
		}
	}
	return nil
}

// Permissions supplies read, preview and save from the same transaction snapshot.
// Version covers inherited dependencies and the complete assignment selection.
func (s *ChannelStore) Permissions(ctx context.Context, project string, changes []channel.Changes, save bool) ([]channel.Snapshot, error) {
	p, _ := models.PrincipalFromContext(ctx)
	var out []channel.Snapshot
	err := s.withReviewTx(ctx, func(q sqlExecutor, files *staleFiles) error {
		out = nil
		if !canChannelAct(ctx, q, project, p.UserID, true) {
			return persistence.ErrProjectDenied
		}
		seen := map[string]bool{}
		for _, change := range changes {
			provider := change.Provider
			if seen[provider] || len(channel.Fields(provider)) == 0 {
				return channel.ErrInvalidPolicy
			}
			seen[provider] = true
			all, denied, err := policyAccounts(ctx, q, project, provider)
			if err != nil {
				return err
			}
			d, rev, err := readRules(ctx, q, project, provider)
			if err != nil {
				return err
			}
			// Keep every assignment in the version, but expose only editable rows.
			var accounts []channel.AccountPolicy
			for _, a := range all {
				if a.Enabled && !denied[a.ID] {
					accounts = append(accounts, a)
				}
			}
			if len(accounts) == 0 {
				return channel.ErrUnavailable
			}
			snap := channel.Snapshot{Provider: provider, CanEditDefaults: len(denied) == 0, Accounts: accounts, Revision: rev, Fields: channel.Fields(provider), Changed: []string{}}
			var managedBot bool
			if channel.IsBot(provider) && len(accounts) > 0 {
				if err := q.QueryRowContext(ctx, `SELECT credential_ref='channel_bots' FROM channel_connections WHERE id=?`, accounts[0].ID).Scan(&managedBot); err != nil {
					return err
				}
			}
			managedX := provider == "x" && len(accounts) > 0 && accounts[0].XAccount != ""
			snap.DirectMembers = managedBot || provider == "github" || managedX
			if managedX {
				snap.RequireRunAs = !s.emailAuthOff
			}
			var inheritedGitHub bool
			if provider == "github" {
				// policyAccounts already limits members to personal connections they own.
				// Only organization admins can set shared sender defaults or delegate Run as.
				if _, err := orgActor(ctx, q, p.UserID); err == persistence.ErrOrgDenied {
					snap.OwnSendersOnly = true
					snap.ReadOnlyRunAs = make(map[string]string)
				} else if err != nil {
					return err
				}
				snap.RequireRunAs = !s.emailAuthOff
				if _, present := d[""][githubSenderField]; !present {
					rule, err := legacyGitHubSenders(ctx, q, project)
					if err != nil {
						return err
					}
					setGitHubDefault(d, rule)
					inheritedGitHub = true
				}
			}
			if provider == "email" || managedBot {
				delete(snap.Fields, "actions.ack")
				snap.RequireRunAs = !s.emailAuthOff
			}
			// ID-only edits resolve Run as at save time. Fence changes to the
			// verified mappings even when the connection revision is unchanged.
			var bindings string
			readBindings := func() error {
				return q.QueryRowContext(ctx, `SELECT json_group_array(json_array(v.connection_id,v.native_id,v.run_as) ORDER BY v.connection_id,v.native_id)
                FROM channel_verified_members v
                JOIN channel_connections c ON c.id=v.connection_id AND c.revision=v.revision
                JOIN channel_assignments a USING(project_id,connection_id,grant_revision)
                WHERE v.project_id=? AND a.provider=? AND a.active=1 AND c.legacy=0 AND v.field='inbound.sender'
                AND (a.provider <> 'x' OR NOT EXISTS(SELECT 1 FROM x_grants WHERE connection=v.connection_id)
                    OR EXISTS(SELECT 1 FROM x_authorized_users WHERE project_id=v.project_id AND x_user_id=v.native_id AND verified_by<>'' AND application_user_id=v.run_as))`, project, provider).Scan(&bindings)
			}
			if provider == "github" {
				raw, _ := json.Marshal(d[""][githubSenderField])
				bindings = string(raw)
			} else if err = readBindings(); err != nil {
				return err
			}
			snap.Version = policyVersion(project, snap, all, bindings)
			if (save || len(change.Edits) > 0) && change.Version != snap.Version {
				return fmt.Errorf("%w: %s", channel.ErrConflict, provider)
			}
			if (managedBot || managedX) && !save {
				if _, err := q.ExecContext(ctx, "SAVEPOINT preview_members"); err != nil {
					return err
				}
			}
			before := channel.Document{}
			for id, rules := range d {
				before[id] = maps.Clone(rules)
			}
			for _, e := range change.Edits {
				if snap.OwnSendersOnly && e.Field == githubSenderField {
					if slices.Contains(e.IDs, "") || slices.ContainsFunc(e.Members, func(m channel.Member) bool {
						return m.RunAs != "" && m.RunAs != p.UserID
					}) {
						return persistence.ErrProjectDenied
					}
				}
				for _, id := range e.IDs {
					if denied[id] || (id == "" && !snap.CanEditDefaults) {
						return persistence.ErrProjectDenied
					}
				}
				if err := applyEdit(ctx, q, project, snap, d, e); err != nil {
					return err
				}
			}
			audit := map[string][]string{}
			if managedX && len(change.Edits) > 0 {
				// Include paused accounts only for revocations inherited from Defaults.
				syncAccounts := accounts
				if snap.CanEditDefaults {
					syncAccounts = all
				}
				if err := syncXLists(ctx, q, project, syncAccounts, before, d, audit, change.Edits, bindings); err != nil {
					return err
				}
			}
			values := func(id string) map[string]channel.Effective {
				result := map[string]channel.Effective{}
				for k, f := range snap.Fields {
					result[k] = d.Resolve(id, k, f)
					if !reflect.DeepEqual(before[id][k], d[id][k]) {
						audit[id] = append(audit[id], k)
					}
				}
				if len(audit[id]) > 0 {
					snap.Changed = append(snap.Changed, id)
				}
				return result
			}
			snap.Defaults = values("")
			for i := range accounts {
				a := &accounts[i]
				a.Values = values(a.ID)
				if snap.OwnSendersOnly && snap.RequireRunAs && len(audit[a.ID]) > 0 {
					old := before.Resolve(a.ID, githubSenderField, snap.Fields[githubSenderField])
					if err := checkPersonalGitHubSenders(p.UserID, old, snap.Defaults[githubSenderField], a.Values[githubSenderField]); err != nil {
						return err
					}
				}
				a.Custom = len(d[a.ID]) > 0
				if a.Custom {
					snap.Custom++
				}
			}
			if (managedBot || managedX) && len(change.Edits) > 0 {
				if err := readBindings(); err != nil {
					return err
				}
			}
			if managedBot || managedX {
				if err := markUnverifiedAccountLists(ctx, q, project, snap); err != nil {
					return err
				}
			}
			if (managedBot || managedX) && !save {
				if _, err := q.ExecContext(ctx, "ROLLBACK TO preview_members"); err != nil {
					return err
				}
				if _, err := q.ExecContext(ctx, "RELEASE preview_members"); err != nil {
					return err
				}
			}
			if err := markUnverifiedSenders(ctx, q, project, snap, bindings); err != nil {
				return err
			}
			// A requested identity refresh needs a Save even when the access
			// list is unchanged. Do not create a policy override or revision.
			if !save && (managedBot || managedX) {
				for _, e := range change.Edits {
					if e.Op == "add" && (len(e.RefreshIDs) > 0 || e.Rebind) {
						for _, id := range e.IDs {
							if !slices.Contains(snap.Changed, id) {
								snap.Changed = append(snap.Changed, id)
							}
						}
					}
				}
			}
			snap.Index()
			if save && len(audit) > 0 {
				snap.Revision++
				if provider == "github" {
					if inheritedGitHub && !slices.ContainsFunc(change.Edits, func(e channel.Edit) bool { return e.Field == githubSenderField }) {
						delete(d[""], githubSenderField)
						if len(d[""]) == 0 {
							delete(d, "")
						}
					} else {
						raw, _ := json.Marshal(d[""][githubSenderField])
						bindings = string(raw)
					}
				}
				raw, _ := json.Marshal(d)
				delta, _ := json.Marshal(audit)
				if _, err := q.ExecContext(ctx, `INSERT INTO channel_permissions VALUES(?,?,?,?) ON CONFLICT(project_id,provider) DO UPDATE SET revision=excluded.revision,rules=excluded.rules`, project, provider, rev+1, string(raw)); err != nil {
					return err
				}
				if _, err := q.ExecContext(ctx, `INSERT INTO channel_permission_audit(project_id,provider,revision,actor,changes) VALUES(?,?,?,?,?)`, project, provider, rev+1, p.UserID, string(delta)); err != nil {
					return err
				}
				if channel.IsBot(provider) {
					if err := s.revokeInbound(ctx, q, project, provider, d); err != nil {
						return err
					}
				}
				if provider == "x" {
					if err := files.recheckX(ctx, q, project, "", 0, rev+1); err != nil {
						return err
					}
				}
			}
			// A repair can change sender bindings without changing the policy revision.
			// Previews keep the original version so the same edits can be saved.
			if save && len(change.Edits) > 0 {
				snap.Version = policyVersion(project, snap, all, bindings)
			}
			// Add stores verified identities with an empty, version-checked change set.
			if save && len(channel.VerifiedIdentities(ctx)) > 0 {
				if err := saveChannelIdentities(ctx, q, provider, p.UserID); err != nil {
					return err
				}
			}
			out = append(out, snap)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
