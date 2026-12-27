package migrations

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/pressly/goose/v3"
)

func init() {
	// The older reader additionally restricts every list to global senders.
	// Keep the conservative lists on downgrade rather than reinstating Allow all.
	goose.AddNamedMigrationContext("279_email_sender_policy.go", upgradeEmailSenders, func(context.Context, *sql.Tx) error { return nil })
}

// Before 279, even Allow all required a global entry. Freeze that effective
// access in existing managed policies. No mailbox or legacy settings are created.
func upgradeEmailSenders(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT lower(email_address) FROM email_authorized_senders ORDER BY 1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	allowed := map[string]bool{}
	senders := []channel.Member{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if channel.ValidAddress(id) {
			allowed[id] = true
			senders = append(senders, channel.Member{ID: id})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = tx.QueryContext(ctx, `SELECT project_id,rules FROM channel_permissions WHERE provider='email'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	updates := map[string]string{}
	const key = "inbound.sender"
	for rows.Next() {
		var project, raw string
		if err := rows.Scan(&project, &raw); err != nil {
			return err
		}
		var doc channel.Document
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return err
		}
		base := doc[""][key]
		filter := func(list []channel.Member) []channel.Member {
			return slices.DeleteFunc(slices.Clone(list), func(m channel.Member) bool { return m.RunAs != "" || !allowed[m.ID] })
		}
		changed := false
		for id, rules := range doc {
			r, ok := rules[key]
			if !ok {
				continue
			}
			old := r
			switch {
			case r.Mode == "all" || r.Mode == "" && base.Mode == "all":
				if r.Mode == "all" {
					r.Mode = "list"
				}
				if id == "" || base.Mode != "all" || r.Members != nil {
					r.Members = senders
				}
			case id != "" && base.Mode == "all" && r.Mode == "list" && r.Members == nil:
				// This override used the dormant default list, not all global senders.
				r.Members = append([]channel.Member{}, filter(base.Members)...)
			default:
				r.Members = filter(r.Members)
			}
			if old.Mode != r.Mode || (old.Members == nil) != (r.Members == nil) || !slices.Equal(old.Members, r.Members) {
				rules[key] = r
				changed = true
			}
		}
		if changed {
			b, err := json.Marshal(doc)
			if err != nil {
				return err
			}
			updates[project] = string(b)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for project, raw := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE channel_permissions SET rules=?, revision=revision+1 WHERE project_id=? AND provider='email'`, raw, project); err != nil {
			return err
		}
	}
	return nil
}
