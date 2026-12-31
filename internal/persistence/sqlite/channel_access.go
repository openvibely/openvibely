package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func projectAccounts(ctx context.Context, q sqlExecutor, project string, routing bool) ([]models.ChannelAccess, error) {
	rows, err := q.QueryContext(ctx, `SELECT c.id,c.provider,c.display_name,c.enabled,c.revision,c.owner_kind,c.owner_id,coalesce(a.active,0),coalesce(a.is_default,0),coalesce(a.revision,0),coalesce(a.routes,'[]') FROM channel_connections c LEFT JOIN channel_assignments a ON a.connection_id=c.id AND a.project_id=? WHERE c.legacy=0 AND `+channelVisibility(ctx)+`
		AND (NOT ? OR (c.enabled AND a.active AND c.provider<>'github'))
		AND (c.credential_ref<>'channel_bots' OR coalesce(json_extract(nullif(c.config,''),'$.disconnected'),0)=0)
		AND (c.provider<>'x' OR NOT EXISTS (SELECT 1 FROM x_grants g WHERE g.connection=c.id AND length(g.sealed)=0))
		AND (c.provider!='webhook' OR EXISTS(SELECT 1 FROM webhook_endpoints WHERE id=c.account)) ORDER BY c.display_name COLLATE NOCASE,c.id`, project, routing)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type entry struct {
		models.ChannelAccess
		kind, owner string
	}
	var all []entry
	for rows.Next() {
		var a entry
		var data string
		if err = rows.Scan(&a.ID, &a.Provider, &a.Name, &a.Enabled, &a.ConnectionRevision, &a.kind, &a.owner, &a.Active, &a.Default, &a.Revision, &data); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(data), &a.Routes); err != nil {
			return nil, err
		}
		all = append(all, a)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	out := []models.ChannelAccess{}
	for _, a := range all {
		if authorizeChannelOwner(ctx, q, a.kind, a.owner, project) != nil {
			continue
		}
		if a.Provider == "github" {
			a.Default = a.Active
		}
		if a.Provider == "webhook" && a.Active && len(a.Routes) == 0 {
			w, err := scanWebhookEndpoint(q.QueryRowContext(ctx, `SELECT `+webhookColumns+` FROM webhook_endpoints WHERE 'legacy:webhook:'||id=?`, a.ID))
			if err != nil {
				return nil, err
			}
			if w.ProjectID == project {
				rule := models.ChannelRule{Destination: "task", Title: w.TitleTemplate, Prompt: w.PromptTemplate, Instructions: w.SystemInstructions, Priority: w.DefaultPriority, Defaults: w.TaskDefaults, Auto: w.GitAutoAction, Branch: w.MergeTargetBranch}
				if w.AgentDefinitionID != nil {
					rule.Agent = *w.AgentDefinitionID
				}
				a.Routes = []models.ChannelRule{rule}
			}
		}
		out = append(out, a.ChannelAccess)
	}
	return out, nil
}

func (s *ChannelStore) ProjectChannels(ctx context.Context, project string, changes []models.ChannelAccess, routing bool) (out []models.ChannelAccess, err error) {
	if len(changes) == 0 {
		return projectAccounts(ctx, s.db, project, routing)
	}
	err = s.withReviewTx(ctx, func(q sqlExecutor, files *staleFiles) error {
		current, e := projectAccounts(ctx, q, project, routing)
		if e != nil {
			return e
		}
		available := map[string]models.ChannelAccess{}
		defaults := map[string]string{}
		for _, a := range current {
			available[a.ID] = a
			if a.Default {
				defaults[a.Provider] = a.ID
			}
		}
		for _, c := range changes {
			a, ok := available[c.ID]
			if !ok || a.Provider == "github" || a.Provider != c.Provider || a.Revision != c.Revision || a.ConnectionRevision != c.ConnectionRevision {
				return channel.ErrConflict
			}
			delete(available, c.ID)
			if routing {
				b, e := json.Marshal(c.Routes)
				if e != nil {
					return e
				}
				if e = channelChange(q.ExecContext(ctx, `UPDATE channel_assignments SET routes=?,revision=revision+1 WHERE project_id=? AND connection_id=? AND active=1 AND revision=?`, string(b), project, c.ID, c.Revision)); e != nil {
					return e
				}
				continue
			}
			// Paused assignments can only be revoked or have their default cleared.
			if !a.Enabled && c.Active && (!a.Default || c.Default) {
				return channel.ErrConflict
			}
			if c.Default && (!c.Active || c.Provider == "webhook") {
				return channel.ErrInvalidPolicy
			}
			if a.Default && !c.Default {
				delete(defaults, a.Provider)
			}
		}
		if !routing {
			// Clear old defaults first. A default changed by another editor cannot be silently displaced.
			for _, def := range []bool{false, true} {
				for _, a := range changes {
					if a.Default != def {
						continue
					}
					if def {
						if id := defaults[a.Provider]; id != "" && id != a.ID {
							return channel.ErrConflict
						}
						defaults[a.Provider] = a.ID
					}
					if e = assignChannel(ctx, q, files, project, a.ID, a.Active, a.Default, a.Revision); e != nil {
						return e
					}
					if a.Active && a.Provider == "webhook" {
						p, _ := models.PrincipalFromContext(ctx)
						if _, e = q.ExecContext(ctx, `UPDATE channel_assignments SET webhook_actor=? WHERE project_id=? AND connection_id=? AND NOT EXISTS(SELECT 1 FROM webhook_endpoints WHERE project_id=? AND 'legacy:webhook:'||id=?)`, p.UserID, project, a.ID, project, a.ID); e != nil {
							return e
						}
					}
				}
			}
		}
		out, e = projectAccounts(ctx, q, project, routing)
		return e
	})
	return
}

func routeFor(data, source string) (models.ChannelRule, error) {
	var rules []models.ChannelRule
	if err := json.Unmarshal([]byte(data), &rules); err != nil {
		return models.ChannelRule{}, err
	}
	var fallback models.ChannelRule
	for _, r := range rules {
		if r.Source == source {
			return r, nil
		}
		if r.Source == "" {
			fallback = r
		}
	}
	return fallback, nil
}
func readRoute(ctx context.Context, q sqlExecutor, o channel.Origin) (models.ChannelRule, models.ChannelAccess, error) {
	var data string
	account := models.ChannelAccess{ID: o.ConnectionID, Provider: o.Provider}
	if err := q.QueryRowContext(ctx, `SELECT a.routes, c.display_name, a.revision
		FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id
		WHERE a.project_id=? AND a.connection_id=? AND a.active=1 AND a.grant_revision=?`, o.Project, o.ConnectionID, o.Assignment).Scan(&data, &account.Name, &account.Revision); err != nil {
		return models.ChannelRule{}, models.ChannelAccess{}, err
	}
	rule, err := routeFor(data, o.AdmissionTarget)
	return rule, account, err
}
func (s *ChannelStore) IncomingRule(ctx context.Context, o channel.Origin) (models.ChannelRule, models.ChannelAccess, error) {
	return readRoute(ctx, s.db, o)
}

// The original project keeps its existing template and actor. Shared endpoints
// get only transport settings, never another project's prompt or Git automation.
func routedEndpoint(ctx context.Context, q sqlExecutor, base *models.WebhookEndpoint, project string) (*models.WebhookEndpoint, error) {
	var actor, data string
	var rev int64
	if err := q.QueryRowContext(ctx, `SELECT a.webhook_actor,a.routes,a.revision FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id JOIN project_organizations p ON p.project_id=a.project_id AND p.org_id=c.org_id WHERE a.project_id=? AND a.connection_id=? AND a.active AND c.enabled`, project, "legacy:webhook:"+base.ID).Scan(&actor, &data, &rev); err != nil {
		return nil, err
	}
	w := *base
	w.RouteRevision = rev
	if project != base.ProjectID {
		w.ProjectID = project
		w.RunAsUserID = actor
		models.ChannelRule{Priority: 2}.Apply(&w)
		if actor == "" {
			return nil, persistence.ErrProjectDenied
		}
	}
	rule, err := routeFor(data, "")
	if err != nil {
		return nil, err
	}
	if rule.Destination == "off" {
		return nil, channel.ErrUnavailable
	}
	if rule.Destination == "task" {
		rule.Apply(&w)
	}
	return &w, nil
}
func (r *ChannelStore) Deliveries(ctx context.Context, w *models.WebhookEndpoint) ([]*models.WebhookEndpoint, error) {
	if !persistence.ServerMaintenance(ctx) {
		var org string
		if err := r.db.QueryRowContext(ctx, `SELECT org_id FROM channel_connections WHERE id=?`, "legacy:webhook:"+w.ID).Scan(&org); err != nil || org != activeOrg(ctx) || authorizeChannelOwner(ctx, r.db, "organization", org, "") != nil {
			return nil, persistence.ErrProjectDenied
		}
	}
	rows, err := r.db.QueryContext(ctx, `SELECT project_id FROM channel_assignments WHERE connection_id=? AND active ORDER BY project_id`, "legacy:webhook:"+w.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	var result []*models.WebhookEndpoint
	for _, id := range ids {
		v, e := routedEndpoint(ctx, r.db, w, id)
		if errors.Is(e, sql.ErrNoRows) || errors.Is(e, channel.ErrUnavailable) || errors.Is(e, persistence.ErrProjectDenied) {
			continue
		}
		if e != nil {
			return nil, e
		}
		result = append(result, v)
	}
	return result, nil
}

func (s *ChannelStore) AcceptRoute(ctx context.Context, tx persistence.Tx, e channel.Event, rule models.ChannelRule, id string) error {
	q, err := executorFromTx(tx)
	if err != nil {
		return err
	}
	live, _, err := readRoute(ctx, q, e.Origin)
	if err != nil || !reflect.DeepEqual(live, rule) {
		return channel.ErrConflict
	}
	var accepted bool
	err = s.acceptEvent(ctx, q, e, func(persistence.Tx) (string, error) { return id, nil }, &accepted)
	if err != nil {
		return err
	}
	if !accepted {
		return channel.ErrAlreadyReceived
	}
	if rule.Agent != "" {
		return NewWebhookRepo(s.db).SetTaskAgentAssignmentsInTx(ctx, tx, id, []string{rule.Agent})
	}
	return nil
}

// GlobalWebhook only edits transport settings. The server selects the organization
// and never accepts task defaults, a project or an execution identity here.
func (s *ChannelStore) GlobalWebhook(ctx context.Context, op string, w *models.WebhookEndpoint) (result *models.WebhookEndpoint, err error) {
	org := activeOrg(ctx)
	err = withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		if err := authorizeChannelOwner(ctx, q, "organization", org, ""); err != nil {
			return err
		}
		if op == "save" && w.ID == "" {
			return q.QueryRowContext(ctx, `INSERT INTO webhook_endpoints(channel_org,name,enabled,path_token,secret) VALUES(?,?,?,?,?) RETURNING id`, org, w.Name, w.Enabled, w.PathToken, w.Secret).Scan(&w.ID)
		}
		var rev int64
		if err := q.QueryRowContext(ctx, `SELECT revision FROM channel_connections WHERE id=? AND provider='webhook' AND org_id=? AND NOT legacy`, "legacy:webhook:"+w.ID, org).Scan(&rev); err != nil {
			return err
		}
		switch op {
		case "get", "test":
			var err error
			result, err = scanWebhookEndpoint(q.QueryRowContext(ctx, `SELECT `+webhookColumns+` FROM webhook_endpoints WHERE id=?`, w.ID))
			if err == nil {
				result.RouteRevision = rev
			}
			return err
		case "save":
			if rev != w.RouteRevision {
				return channel.ErrConflict
			}
			return channelChange(q.ExecContext(ctx, `UPDATE webhook_endpoints SET name=?,enabled=?,secret=CASE WHEN ? THEN ? ELSE secret END, updated_at=datetime('now') WHERE id=?`, w.Name, w.Enabled, w.ReplaceSecret, w.Secret, w.ID))
		case "rotate":
			secret, err := GenerateSecret()
			if err != nil {
				return err
			}
			return channelChange(q.ExecContext(ctx, `UPDATE webhook_endpoints SET secret=?,updated_at=datetime('now') WHERE id=?`, secret, w.ID))
		case "delete":
			return channelChange(q.ExecContext(ctx, `DELETE FROM webhook_endpoints WHERE id=?`, w.ID))
		}
		return channel.ErrUnavailable
	})
	return
}
func (s *ChannelStore) GlobalWebhookCards(ctx context.Context, limit, offset int, filter persistence.WebhookCardFilter) ([]models.WebhookEndpoint, error) {
	if authorizeChannelOwner(ctx, s.db, "organization", activeOrg(ctx), "") != nil {
		return nil, nil
	}
	return NewWebhookRepo(s.db).listWebhookCards(ctx, "", limit, offset, filter, true)
}
