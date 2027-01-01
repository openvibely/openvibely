package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// Installed during server assembly. This callback only reads runtime settings.
type steeringReplies func(channel.Origin) (enabled, known bool)

func (r *ThreadInputRepo) SetSteeringReplies(f func(channel.Origin) (bool, bool)) {
	r.steeringReplies = f
}
func (r *TaskRepo) SetSteeringReplies(f func(channel.Origin) (bool, bool)) { r.steeringReplies = f }

func steeringActor(ctx context.Context) (string, error) {
	if p, ok := models.PrincipalFromContext(ctx); ok {
		if p.UserID == "" {
			return "", persistence.ErrProjectDenied
		}
		return p.UserID, nil
	}
	if _, ok := persistence.MaintenanceOrg(ctx); ok || persistence.ServerMaintenance(ctx) {
		return "", nil
	}
	return "", persistence.ErrProjectDenied
}

// CheckSteeringAccess is a read-only UI hint. Admission checks the actual
// execution again in the transaction that stores the instructions.
func (r *ThreadInputRepo) CheckSteeringAccess(ctx context.Context, executionID string) error {
	return r.CheckQueuedSteeringAccess(ctx, executionID, "")
}

func (r *ThreadInputRepo) CheckQueuedSteeringAccess(ctx context.Context, executionID, inputID string) error {
	actor, err := steeringActor(ctx)
	if err != nil {
		return err
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var project string
	err = tx.QueryRowContext(ctx, `SELECT t.project_id FROM executions e JOIN tasks t ON t.id=e.task_id WHERE e.id=? AND e.status='running' AND e.steering_closed=0 AND `+workspaceExecutionPredicate(ctx), executionID).Scan(&project)
	if errors.Is(err, sql.ErrNoRows) {
		return persistence.ErrProjectDenied
	}
	if err != nil {
		return err
	}
	if actor != "" {
		if err := authorizeSteeringSender(ctx, tx, executionID, actor, project, r.steeringReplies); err != nil {
			return err
		}
	}
	if inputID == "" {
		return nil
	}
	queued, err := scanThreadInput(tx.QueryRowContext(ctx, `SELECT `+threadInputSelectColumns+` FROM thread_inputs WHERE id=? AND input_mode='queued' AND input_status='pending' AND run_execution_id=? AND `+inputWritePredicate(ctx), inputID, executionID))
	if errors.Is(err, sql.ErrNoRows) {
		return persistence.ErrProjectDenied
	}
	if err != nil {
		return err
	}
	return r.authorizeConversion(ctx, tx, executionID, queued)
}

func (r *ThreadInputRepo) CheckSteeringParticipants(ctx context.Context, executionID string) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return checkSteeringParticipants(ctx, tx, executionID, r.steeringReplies)
}

func checkSteeringParticipants(ctx context.Context, tx sqlExecutor, executionID string, settings steeringReplies) error {
	rows, err := tx.QueryContext(ctx, `SELECT p.user_id,t.project_id FROM execution_steering_participants p JOIN executions e ON e.id=p.execution_id JOIN tasks t ON t.id=e.task_id WHERE p.execution_id=?`, executionID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var project string
	var users []string
	for rows.Next() {
		var user string
		if err := rows.Scan(&user, &project); err != nil {
			return err
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, user := range users {
		if user == "" { // Legacy delivery with no verifiable author.
			return persistence.ErrProjectDenied
		}
		if err := authorizeSteeringSender(ctx, tx, executionID, user, project, settings); err != nil {
			return err
		}
	}
	return nil
}

func recordSteeringInput(ctx context.Context, tx sqlExecutor, executionID, inputID string) error {
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO execution_steering_participants(execution_id,user_id)
 SELECT run_execution_id,author_user_id FROM thread_inputs WHERE id=? AND input_mode='steering' AND run_execution_id=? AND author_user_id<>''
 UNION ALL SELECT run_execution_id,steering_actor_id FROM thread_inputs WHERE id=? AND input_mode='steering' AND run_execution_id=? AND steering_actor_id<>''`, inputID, executionID, inputID, executionID)
	return err
}

// Recheck the channel grant as the stored author. The executor or the person
// converting a queued message can be a different user. Only the ingress check
// uses this identity, leaving the execution and steering privilege checks intact.
func requireSteeringProvenance(ctx context.Context, tx sqlExecutor, inputID, author string) error {
	if author != "" {
		ctx = models.WithPrincipal(ctx, models.Principal{UserID: author, OrgID: activeOrg(ctx)})
	}
	return requireInputProvenance(ctx, tx, inputID)
}

// Conversion never transfers authorship. Both the sender and the user who
// changed the delivery mode must still qualify at the point of delivery.
func (r *ThreadInputRepo) authorizeSteeringInput(ctx context.Context, tx sqlExecutor, executionID, inputID string) error {
	var author, project string
	var actor sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT author_user_id,steering_actor_id,project_id FROM thread_inputs WHERE id=? AND run_execution_id=? AND input_mode='steering'`, inputID, executionID).Scan(&author, &actor, &project)
	if errors.Is(err, sql.ErrNoRows) {
		return persistence.ErrProjectDenied
	}
	if err != nil {
		return err
	}
	if err := requireSteeringProvenance(ctx, tx, inputID, author); err != nil {
		return err
	}
	if !actor.Valid && author == "" {
		return persistence.ErrProjectDenied
	}
	if actor.String != "" && actor.String != author {
		if err := authorizeSteeringSender(ctx, tx, executionID, actor.String, project, r.steeringReplies); err != nil {
			return err
		}
	}
	if author == "" {
		return nil
	}
	return authorizeSteeringSender(ctx, tx, executionID, author, project, r.steeringReplies)
}

// Compare capabilities of this execution, not display authors or the user
// that first created the task. Automatic Merge uses the contributor role
// checked above. Publishing a PR additionally needs a usable shared identity.
func checkSteeringPrivileges(ctx context.Context, tx sqlExecutor, executionID, task, project, via, executor, user string, settings steeringReplies) error {
	role, err := projectRole(ctx, tx, executor, project)
	if err != nil {
		return err
	}
	if !canEditProject(role) {
		return persistence.ErrProjectDenied
	}
	var runtime, followup, publish, admin, requestAdmin, private bool
	err = tx.QueryRowContext(ctx, `SELECT coalesce(e.agent_config_id,'')<>'',e.is_followup,
 t.git_auto_action='create_pr' OR EXISTS(SELECT 1 FROM automation_github_issue_task_provenance WHERE task_id=t.id AND project_id=t.project_id),
 EXISTS(SELECT 1 FROM org_memberships WHERE org_id=? AND user_id=? AND role IN ('owner','admin')),
 EXISTS(SELECT 1 FROM org_memberships WHERE org_id=? AND user_id=? AND role IN ('owner','admin')),
 EXISTS(SELECT 1 FROM channel_connections c JOIN channel_assignments a ON a.connection_id=c.id WHERE a.project_id=t.project_id AND a.active AND c.enabled AND c.owner_kind='user' AND c.owner_id=?)
 OR EXISTS(SELECT 1 FROM organization_github_connections g WHERE g.org_id=? AND g.user_id=? AND g.pat<>'' AND NOT EXISTS(
  SELECT 1 FROM channel_assignments a JOIN channel_connections c ON c.id=a.connection_id WHERE a.project_id=t.project_id AND a.active AND a.is_default AND c.provider='github' AND c.credential_ref='native:named'))
 FROM executions e JOIN tasks t ON t.id=e.task_id WHERE e.id=?`, activeOrg(ctx), executor, activeOrg(ctx), user, executor, activeOrg(ctx), executor, executionID).Scan(&runtime, &followup, &publish, &admin, &requestAdmin, &private)
	if err != nil {
		return err
	}
	if private {
		return persistence.ErrProjectDenied
	}
	// Model-backed turns can use project management and organization tools.
	// Do not require management for contributor-only actions like Merge.
	if runtime {
		requester, err := projectRole(ctx, tx, user, project)
		if err != nil {
			return err
		}
		if admin && !requestAdmin || role != "editor" && requester == "editor" {
			return persistence.ErrProjectDenied
		}
	}
	if publish {
		if err := checkSteeringPublication(ctx, tx, task, project, user); err != nil {
			return err
		}
	}
	o, err := readChannelOrigin(ctx, tx, "execution", executionID)
	if err != nil {
		return err
	}
	if o.Provider == "" && !followup {
		o, err = readChannelOrigin(ctx, tx, "task", task)
		if err != nil {
			return err
		}
	}
	if o.Provider == "" && !followup && isChatProvider(via) {
		o.Provider = via
		o.Project = project
	}
	if !isChatProvider(o.Provider) {
		return nil
	}
	if o.Project != project || o.Assignment == 0 || o.Principal != executor || o.Sender == "" || o.Conversation == "" {
		return persistence.ErrProjectDenied
	}
	live, err := resolveChannel(ctx, tx, project, o.Provider, o.ConnectionID)
	if err != nil {
		return steeringPolicyError(err)
	}
	o, ok := o.WithCurrentRevision(live)
	if !ok {
		return persistence.ErrProjectDenied
	}
	if settings != nil {
		if enabled, known := settings(o); known && !enabled {
			return nil
		}
	}
	// An inbound follow-up may use a different conversation from the task's
	// first message. Evaluate both actions on the exact execution origin.
	automatic := o.OriginalReply(task, executor, "probe")
	automatic.OriginalTaskID = ""
	send := o.OriginalReply(task, user, "probe")
	if o.Provider == "x" {
		var raw string
		if err := tx.QueryRowContext(ctx, `SELECT config FROM channel_connections WHERE id=?`, o.ConnectionID).Scan(&raw); err != nil {
			return err
		}
		var opts channel.XOptions
		if err := json.Unmarshal([]byte(raw), &opts); err != nil {
			return err
		}
		if !opts.Allows(automatic) {
			return nil
		}
		if !opts.Allows(send) {
			return persistence.ErrProjectDenied
		}
	}
	policy, _, err := readRules(ctx, tx, project, o.Provider)
	if err != nil {
		return err
	}
	var verifyErr error
	verify := func(key string, m channel.Member) bool {
		current, err := verifiedMember(ctx, tx, project, o.ConnectionID, key, m)
		if err != nil && !errors.Is(err, channel.ErrInvalidPolicy) {
			verifyErr = err
		}
		return err == nil && current == m
	}
	replyErr := policy.Evaluate(automatic, verify)
	if verifyErr != nil {
		return verifyErr
	}
	if errors.Is(replyErr, channel.ErrUnavailable) {
		return nil
	}
	if replyErr != nil && !errors.Is(replyErr, channel.ErrReview) {
		return replyErr
	}
	sendErr := policy.Evaluate(send, verify)
	if verifyErr != nil {
		return verifyErr
	}
	if sendErr == nil || errors.Is(sendErr, channel.ErrReview) && errors.Is(replyErr, channel.ErrReview) {
		return nil
	}
	return steeringPolicyError(sendErr)
}

func steeringPolicyError(err error) error {
	if errors.Is(err, channel.ErrUnavailable) || errors.Is(err, channel.ErrReview) || errors.Is(err, sql.ErrNoRows) {
		return persistence.ErrProjectDenied
	}
	return err
}

func checkSteeringPublication(ctx context.Context, tx sqlExecutor, task, project, user string) error {
	var repository, target string
	err := tx.QueryRowContext(ctx, `SELECT p.repo_url,coalesce(t.auto_pr_target_url,p.auto_pr_target_url) FROM tasks t JOIN projects p ON p.id=t.project_id WHERE t.id=?`, task).Scan(&repository, &target)
	if err != nil {
		return err
	}
	o, err := resolveChannel(ctx, tx, project, "github", "")
	if err != nil {
		return steeringPolicyError(err)
	}
	if o.Assignment == 0 {
		return persistence.ErrProjectDenied
	}
	var shared bool
	if err := tx.QueryRowContext(ctx, `SELECT owner_kind='organization' AND owner_id=org_id FROM channel_connections WHERE id=?`, o.ConnectionID).Scan(&shared); err != nil {
		return err
	}
	if !shared {
		return persistence.ErrProjectDenied
	}
	o.Principal = user
	if target == "" {
		target = repository
	}
	for i, raw := range []string{repository, target} {
		if i == 1 && repository == target {
			break
		}
		destination := steeringRepository(raw)
		if !channel.ValidRepository(o.Scope, destination) {
			return persistence.ErrProjectDenied
		}
		for _, op := range []string{"read", "publish_branch", "publish_pr"} {
			_, err := checkChannelAction(ctx, tx, channel.Action{Origin: o, Operation: op, Kind: "repository", Target: destination})
			if err != nil {
				return steeringPolicyError(err)
			}
		}
	}
	return nil
}

func (r *ThreadInputRepo) cancelRevokedSteering(ctx context.Context, tx sqlExecutor, executionID, id string) (bool, error) {
	var project, author string
	err := tx.QueryRowContext(ctx, `SELECT project_id,author_user_id FROM thread_inputs WHERE id=? AND run_execution_id=? AND input_mode='steering' AND input_status='pending' AND NOT EXISTS (SELECT 1 FROM thread_input_provider_steering WHERE thread_input_id=thread_inputs.id)`, id, executionID).Scan(&project, &author)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = r.authorizeSteeringInput(ctx, tx, executionID, id)
	if !errors.Is(err, persistence.ErrProjectDenied) {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE thread_inputs SET input_status='cancelled',updated_at=datetime('now') WHERE id=?`, id); err != nil {
		return false, err
	}
	return true, projectAudit(ctx, tx, project, author, "steering.access_revoked", id, `{}`)
}

func (r *ThreadInputRepo) authorizeConversion(ctx context.Context, tx sqlExecutor, executionID string, queued models.ThreadInput) error {
	if err := requireSteeringProvenance(ctx, tx, queued.ID, queued.AuthorUserID); err != nil {
		return err
	}
	if queued.AuthorUserID == "" {
		if actor, err := steeringActor(ctx); err != nil || actor != "" {
			return persistence.ErrProjectDenied
		}
		return nil
	}
	return authorizeSteeringSender(ctx, tx, executionID, queued.AuthorUserID, queued.ProjectID, r.steeringReplies)
}

func activeSteeringExecution(ctx context.Context, tx sqlExecutor, task string) (string, error) {
	var id string
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*),coalesce(max(id),'') FROM executions WHERE task_id=? AND status='running'`, task).Scan(&count, &id); err != nil {
		return "", err
	}
	if count > 1 {
		return "", persistence.ErrProjectDenied
	}
	return id, nil
}

// The task editor, edit_task and legacy merge toggles can all change what
// gets published by the active execution. Compare actual persisted settings
// under the write lock, after normalization and the legacy SQLite triggers.
func (r *TaskRepo) guardActiveGitSettings(ctx context.Context, task string, write func(sqlExecutor) error) func(sqlExecutor) error {
	return func(tx sqlExecutor) error {
		actor, err := steeringActor(ctx)
		if err != nil {
			return err
		}
		if actor == "" {
			return write(tx)
		}
		run, err := activeSteeringExecution(ctx, tx, task)
		if err != nil {
			return err
		}
		if run == "" {
			return write(tx)
		}
		type settings struct {
			action, trigger, branch string
			target                  sql.NullString
			merge, goal             bool
		}
		read := func() (settings, error) {
			var state settings
			err := tx.QueryRowContext(ctx, `SELECT git_auto_action,git_auto_trigger,merge_target_branch,auto_pr_target_url,auto_merge,auto_merge_on_goal_achieved FROM tasks WHERE id=?`, task).Scan(&state.action, &state.trigger, &state.branch, &state.target, &state.merge, &state.goal)
			return state, err
		}
		before, err := read()
		if err != nil {
			return err
		}
		if err := write(tx); err != nil {
			return err
		}
		after, err := read()
		if err != nil {
			return err
		}
		if before == after {
			return nil
		}
		var project, executor string
		err = tx.QueryRowContext(ctx, `SELECT t.project_id,coalesce(r.user_id,'') FROM tasks t JOIN executions e ON e.task_id=t.id LEFT JOIN execution_run_identities r ON r.execution_id=e.id WHERE t.id=? AND e.id=?`, task, run).Scan(&project, &executor)
		if err != nil {
			return err
		}
		if executor == actor {
			return nil
		}
		if err := authorizeSteeringSender(ctx, tx, run, actor, project, r.steeringReplies); err != nil {
			return err
		}
		if before.target != after.target && after.action != models.GitCreatePR {
			if err := checkSteeringPublication(ctx, tx, task, project, actor); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO execution_steering_participants(execution_id,user_id) VALUES(?,?)`, run, actor)
		return err
	}
}

// Canonicalize the stored Git remote without consulting the filesystem or a
// provider. An unrecognized remote cannot establish publication authority.
func steeringRepository(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "git@") {
		host, path, ok := strings.Cut(strings.TrimPrefix(raw, "git@"), ":")
		if !ok {
			return ""
		}
		raw = "ssh://" + host + "/" + path
	} else if !strings.Contains(raw, "://") {
		raw = "https://github.com/" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	host := u.Host
	switch u.Scheme {
	case "ssh":
		host = u.Hostname()
	case "http", "https":
		if u.User != nil {
			return ""
		}
		if u.Scheme == "https" && u.Port() == "443" {
			host = u.Hostname()
		}
	default:
		return ""
	}
	return strings.ToLower(host + "/" + strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git"))
}
