package database

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"
)

const latestMigrationVersion = 252

func openMigrationTestDB(tb testing.TB, dbPath string) *sql.DB {
	tb.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		tb.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA foreign_keys=ON",
		"PRAGMA busy_timeout=5000",
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			tb.Fatalf("failed to apply %s: %v", pragma, err)
		}
	}
	tb.Cleanup(func() { _ = db.Close() })
	return db
}

func TestMigration177DropsLegacyMemoryScheduleThatBlocksProjectDeletion(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-memory-schedule-177.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 176); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE memory_consolidation_runs (id TEXT PRIMARY KEY);
		CREATE TABLE memory_consolidation_schedules (
			project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
			last_run_id TEXT REFERENCES memory_consolidation_runs(id) ON DELETE SET NULL
		);
		INSERT INTO projects(id, name) VALUES ('suggestion-engine-fixture', 'Suggestion Engine');
		INSERT INTO memory_consolidation_schedules(project_id) VALUES ('suggestion-engine-fixture');
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE memory_consolidation_runs`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(`DELETE FROM projects WHERE id = 'suggestion-engine-fixture'`); err == nil || !strings.Contains(err.Error(), "no such table: main.memory_consolidation_runs") {
		t.Fatalf("legacy project deletion error = %v, want missing memory_consolidation_runs", err)
	}
	if err := goose.UpTo(db, ".", 177); err != nil {
		t.Fatal(err)
	}
	var legacyTableCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'memory_consolidation_schedules'`).Scan(&legacyTableCount); err != nil {
		t.Fatal(err)
	}
	if legacyTableCount != 0 {
		t.Fatalf("legacy memory schedule table count = %d, want 0", legacyTableCount)
	}
	if _, err := db.Exec(`DELETE FROM projects WHERE id = 'suggestion-engine-fixture'`); err != nil {
		t.Fatalf("project deletion after migration 177: %v", err)
	}
}

func TestMigration153TelegramUsernameOnlyLookupIndexDownDropsOnlyNewIndex(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "telegram-username-index-153.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("failed to run migrations: %v", err)
	}

	assertIndexExists := func(indexName string, want bool) {
		t.Helper()
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, indexName).Scan(&count); err != nil {
			t.Fatalf("failed to inspect index %s: %v", indexName, err)
		}
		if got := count == 1; got != want {
			t.Fatalf("index %s exists = %v, want %v", indexName, got, want)
		}
	}

	assertIndexExists("idx_telegram_auth_username_lower_unknown_id", true)
	assertIndexExists("idx_telegram_auth_unique_username", true)
	assertIndexExists("idx_telegram_auth_user", true)

	if err := goose.DownTo(db, ".", 152); err != nil {
		t.Fatalf("failed to migrate down to 152: %v", err)
	}
	assertIndexExists("idx_telegram_auth_username_lower_unknown_id", false)
	assertIndexExists("idx_telegram_auth_unique_username", true)
	assertIndexExists("idx_telegram_auth_user", true)
}

func TestMigration143DropsPredictiveCollisionTables(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "drop-predictive-collisions-143.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 142); err != nil {
		t.Fatal(err)
	}

	tables := []string{
		"impact_analyses",
		"conflict_predictions",
		"conflict_history",
		"execution_order_recommendations",
	}
	for _, table := range tables {
		var count int
		if err := db.QueryRow(
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`,
			table,
		).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("table %s does not exist before migration 143", table)
		}
	}

	if err := goose.UpTo(db, ".", 143); err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		var count int
		if err := db.QueryRow(
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`,
			table,
		).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("table %s still exists after migration 143", table)
		}
	}

	if err := goose.DownTo(db, ".", 142); err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		var count int
		if err := db.QueryRow(
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`,
			table,
		).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("table %s was not recreated by migration 143 rollback", table)
		}
	}
}

func TestMigration130IndexesTaskDeletionForeignKeys(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "task-deletion-indexes-130.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 129); err != nil {
		t.Fatal(err)
	}

	if plan := explainQueryPlan(t, db, `SELECT rowid FROM alerts WHERE execution_id = ?`, "execution"); !strings.Contains(plan, "SCAN alerts") {
		t.Fatalf("migration 129 alerts execution lookup plan = %q, want table scan baseline", plan)
	}
	if err := goose.UpTo(db, ".", 130); err != nil {
		t.Fatal(err)
	}

	queries := map[string]string{
		"idx_alerts_execution_id":                 `SELECT rowid FROM alerts WHERE execution_id = ?`,
		"idx_alerts_task_id":                      `SELECT rowid FROM alerts WHERE task_id = ?`,
		"idx_alerts_source_task_id":               `SELECT rowid FROM alerts WHERE source_task_id = ?`,
		"idx_architect_tasks_task_id":             `SELECT rowid FROM architect_tasks WHERE task_id = ?`,
		"idx_automation_dispatch_outbox_task":     `SELECT rowid FROM automation_dispatch_outbox WHERE task_id = ?`,
		"idx_conflict_history_task_a":             `SELECT rowid FROM conflict_history WHERE task_a_id = ?`,
		"idx_conflict_history_task_b":             `SELECT rowid FROM conflict_history WHERE task_b_id = ?`,
		"idx_insights_task_id":                    `SELECT rowid FROM insights WHERE task_id = ?`,
		"idx_llm_usage_events_task":               `SELECT rowid FROM llm_usage_events WHERE task_id = ?`,
		"idx_schedules_task_id":                   `SELECT rowid FROM schedules WHERE task_id = ?`,
		"idx_skill_analytics_events_task":         `SELECT rowid FROM skill_analytics_events WHERE task_id = ?`,
		"idx_task_attachments_file_path":          `SELECT rowid FROM task_attachments WHERE file_path = ?`,
		"idx_chat_attachments_file_path":          `SELECT rowid FROM chat_attachments WHERE file_path = ?`,
		"idx_thread_inputs_attachment_session_id": `SELECT rowid FROM thread_inputs WHERE attachment_session_id = ? AND attachment_session_id IS NOT NULL AND attachment_session_id <> ''`,
	}
	for indexName, query := range queries {
		plan := explainQueryPlan(t, db, query, "task")
		if !strings.Contains(plan, "USING COVERING INDEX "+indexName) {
			t.Errorf("query plan for %s = %q, want covering index", indexName, plan)
		}
	}
	manifestPlan := explainQueryPlan(t, db, `
		WITH owned_sessions(attachment_session_id) AS (
			SELECT ti.attachment_session_id
			FROM thread_inputs ti
			WHERE ti.task_id = ?
			  AND ti.attachment_session_id IS NOT NULL AND ti.attachment_session_id <> ''
			UNION
			SELECT ti.attachment_session_id
			FROM executions owner_execution
			CROSS JOIN thread_inputs ti INDEXED BY idx_thread_inputs_steering_turn
				ON ti.run_execution_id = owner_execution.id
			WHERE owner_execution.task_id = ? AND ti.task_id IS NULL
			  AND ti.attachment_session_id IS NOT NULL AND ti.attachment_session_id <> ''
		)
		SELECT owned.attachment_session_id
		FROM owned_sessions owned
		WHERE NOT EXISTS (
			SELECT 1 FROM thread_inputs other
			WHERE other.attachment_session_id IS NOT NULL AND other.attachment_session_id <> ''
			  AND other.attachment_session_id = owned.attachment_session_id
			  AND (
				(other.task_id IS NOT NULL AND other.task_id <> ?)
				OR (other.task_id IS NULL AND NOT EXISTS (
					SELECT 1 FROM executions other_execution
					WHERE other_execution.id = other.run_execution_id AND other_execution.task_id = ?
				))
			  )
		  )`, "task", "task", "task", "task")
	if strings.Contains(manifestPlan, "SCAN ti") || strings.Contains(manifestPlan, "SCAN other") {
		t.Fatalf("pending upload manifest plan = %q, want indexed thread input searches", manifestPlan)
	}
	if !strings.Contains(manifestPlan, "idx_thread_inputs_pending_task") ||
		!strings.Contains(manifestPlan, "idx_thread_inputs_steering_turn") ||
		!strings.Contains(manifestPlan, "idx_thread_inputs_attachment_session_id") {
		t.Fatalf("pending upload manifest plan = %q, want task, execution, and shared-session indexes", manifestPlan)
	}
}

func TestMigration130AllowsLegacyDatabaseWithoutArchitectTables(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-task-deletion-indexes-130.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 129); err != nil {
		t.Fatal(err)
	}

	for _, table := range []string{"architect_tasks", "architect_messages", "architect_sessions", "architect_templates"} {
		if _, err := db.Exec(`DROP TABLE ` + table); err != nil {
			t.Fatalf("dropping legacy-absent table %s: %v", table, err)
		}
	}
	if err := goose.UpTo(db, ".", 130); err != nil {
		t.Fatalf("migration 130 on legacy database without architect tables: %v", err)
	}

	var indexCount int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'index' AND name = 'idx_architect_tasks_task_id'
	`).Scan(&indexCount); err != nil {
		t.Fatal(err)
	}
	if indexCount != 0 {
		t.Fatalf("legacy architect task index count = %d, want 0", indexCount)
	}
	if plan := explainQueryPlan(t, db, `SELECT rowid FROM alerts WHERE execution_id = ?`, "execution"); !strings.Contains(plan, "USING COVERING INDEX idx_alerts_execution_id") {
		t.Fatalf("legacy alerts execution lookup plan = %q, want migration 130 index", plan)
	}
}

func TestMigration132IndexesLifecycleExecutionParentForeignKey(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "lifecycle-parent-index-132.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 131); err != nil {
		t.Fatal(err)
	}

	query := `SELECT rowid FROM lifecycle_executions WHERE parent_execution_id = ?`
	if plan := explainQueryPlan(t, db, query, "parent"); !strings.Contains(plan, "SCAN lifecycle_executions") {
		t.Fatalf("migration 131 lifecycle parent lookup plan = %q, want table scan baseline", plan)
	}
	if err := goose.UpTo(db, ".", 132); err != nil {
		t.Fatal(err)
	}
	if plan := explainQueryPlan(t, db, query, "parent"); !strings.Contains(plan, "USING COVERING INDEX idx_lifecycle_executions_parent_execution_id") {
		t.Fatalf("migration 132 lifecycle parent lookup plan = %q, want covering index", plan)
	}
}

const systemUpdateQueuedCountQuery = `SELECT
	(SELECT COUNT(*) FROM tasks WHERE status IN ('pending','queued')) +
	(SELECT COUNT(*) FROM thread_inputs WHERE input_status = 'pending' AND input_mode = 'queued')`

func TestMigration170IndexesSystemUpdateQueuedThreadInputCount(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "thread-inputs-global-queued-count-170.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 169); err != nil {
		t.Fatal(err)
	}
	seedMigration170QueuedCountFixture(t, db, 200000)

	before := explainQueryPlan(t, db, systemUpdateQueuedCountQuery)
	if !strings.Contains(before, "SCAN thread_inputs") {
		t.Fatalf("migration 169 update queued-count plan = %q, want historical thread_inputs scan baseline", before)
	}

	if err := goose.UpTo(db, ".", 170); err != nil {
		t.Fatal(err)
	}

	var total int
	if err := db.QueryRow(systemUpdateQueuedCountQuery).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 7 {
		t.Fatalf("system update queued total = %d, want exact task + thread input count 7", total)
	}

	after := explainQueryPlan(t, db, systemUpdateQueuedCountQuery)
	if !strings.Contains(after, "SEARCH thread_inputs USING COVERING INDEX idx_thread_inputs_pending_queued_count") {
		t.Fatalf("migration 170 update queued-count plan = %q, want pending queued count index search", after)
	}
	if strings.Contains(after, "SCAN thread_inputs") {
		t.Fatalf("migration 170 update queued-count plan = %q, want no historical thread_inputs scan", after)
	}

	scopedPlans := map[string]struct {
		query string
		args  []any
		index string
	}{
		"task promotion": {
			query: `SELECT id FROM thread_inputs WHERE scope = 'task_thread' AND input_mode = 'queued' AND input_status = 'pending' AND task_id = ? ORDER BY queue_position ASC, created_at ASC, rowid ASC LIMIT 1`,
			args:  []any{"target-task-170"},
			index: "idx_thread_inputs_pending_task",
		},
		"chat promotion": {
			query: `SELECT id FROM thread_inputs WHERE scope = 'chat' AND input_mode = 'queued' AND input_status = 'pending' AND project_id = ? ORDER BY queue_position ASC, created_at ASC, rowid ASC LIMIT 1`,
			args:  []any{"target-project-170"},
			index: "idx_thread_inputs_pending_chat",
		},
	}
	for name, tc := range scopedPlans {
		plan := explainQueryPlan(t, db, tc.query, tc.args...)
		if !strings.Contains(plan, tc.index) {
			t.Fatalf("%s plan after migration 170 = %q, want existing scoped index %s", name, plan, tc.index)
		}
		if strings.Contains(plan, "USE TEMP B-TREE") {
			t.Fatalf("%s plan after migration 170 = %q, want scoped index to preserve queue ordering", name, plan)
		}
	}
}

const recoverableQueuedChatProjectIDsAfterQuery = `
	SELECT ti.project_id
	FROM thread_inputs ti
	LEFT JOIN executions guarded ON guarded.id = ti.run_execution_id
	WHERE ti.scope = 'chat'
	  AND ti.input_mode = 'queued'
	  AND ti.input_status = 'pending'
	  AND COALESCE(ti.project_id, '') != ''
	  AND ti.project_id > ?
	  AND (ti.run_execution_id IS NULL OR guarded.status IN ('completed', 'failed', 'cancelled'))
	  AND NOT EXISTS (
	    SELECT 1
	    FROM executions active
	    JOIN tasks active_task ON active_task.id = active.task_id
	    WHERE active_task.project_id = ti.project_id
	      AND active_task.category = 'chat'
	      AND active.status = 'running'
	  )
	GROUP BY ti.project_id
	ORDER BY ti.project_id
	LIMIT ?`

func TestMigration171IndexesRecoverableQueuedChatProjectPaging(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "thread-inputs-recover-chat-171.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 170); err != nil {
		t.Fatal(err)
	}
	seedMigration171RecoverableChatFixture(t, db, 5000, 10)

	before := explainQueryPlan(t, db, recoverableQueuedChatProjectIDsAfterQuery, "", 100)
	if !strings.Contains(before, "USING INDEX idx_thread_inputs_pending_chat") {
		t.Fatalf("migration 170 recoverable chat plan = %q, want existing project-ordered chat index baseline", before)
	}
	if !strings.Contains(before, "scope=? AND project_id>?") {
		t.Fatalf("migration 170 recoverable chat plan = %q, want project-keyed baseline before pending filters", before)
	}

	if err := goose.UpTo(db, ".", 171); err != nil {
		t.Fatal(err)
	}

	var ids []string
	rows, err := db.Query(recoverableQueuedChatProjectIDsAfterQuery, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 10 || ids[0] != "recover-chat-00991" || ids[len(ids)-1] != "recover-chat-01000" {
		t.Fatalf("recoverable chat ids = %#v, want sparse pending projects 00991..01000", ids)
	}

	after := explainQueryPlan(t, db, recoverableQueuedChatProjectIDsAfterQuery, "", 100)
	if !strings.Contains(after, "SEARCH ti USING COVERING INDEX idx_thread_inputs_recover_chat_project") {
		t.Fatalf("migration 171 recoverable chat plan = %q, want recovery covering index", after)
	}
	if !strings.Contains(after, "scope=? AND input_status=? AND input_mode=? AND project_id>?") {
		t.Fatalf("migration 171 recoverable chat plan = %q, want keyset search by scope/status/mode/project", after)
	}
	if strings.Contains(after, "USING INDEX idx_thread_inputs_pending_chat (scope=? AND project_id>?") {
		t.Fatalf("migration 171 recoverable chat plan = %q, want no historical chat scan by project before pending filters", after)
	}

	scopedPlans := map[string]struct {
		query string
		args  []any
		index string
	}{
		"chat promotion": {
			query: `SELECT id FROM thread_inputs WHERE scope = 'chat' AND input_mode = 'queued' AND input_status = 'pending' AND project_id = ? ORDER BY queue_position ASC, created_at ASC, rowid ASC LIMIT 1`,
			args:  []any{"recover-chat-00991"},
			index: "idx_thread_inputs_pending_chat",
		},
		"chat pending list": {
			query: `SELECT id FROM thread_inputs WHERE scope = 'chat' AND project_id = ? AND input_status = 'pending' AND NOT (input_mode = 'steering' AND COALESCE(expected_turn_id, '') = '') ORDER BY queue_position ASC, created_at ASC, rowid ASC`,
			args:  []any{"recover-chat-00991"},
			index: "idx_thread_inputs_pending_chat",
		},
	}
	for name, tc := range scopedPlans {
		plan := explainQueryPlan(t, db, tc.query, tc.args...)
		if !strings.Contains(plan, tc.index) {
			t.Fatalf("%s plan after migration 171 = %q, want %s", name, plan, tc.index)
		}
		if name == "chat promotion" && strings.Contains(plan, "USE TEMP B-TREE") {
			t.Fatalf("%s plan after migration 171 = %q, want existing FIFO ordering index without temp sort", name, plan)
		}
	}

	countPlan := explainQueryPlan(t, db, systemUpdateQueuedCountQuery)
	if !strings.Contains(countPlan, "SEARCH thread_inputs USING COVERING INDEX idx_thread_inputs_pending_queued_count") {
		t.Fatalf("migration 171 update queued-count plan = %q, want global pending queued count index", countPlan)
	}
}

func TestMigration159IndexesTaskLifecycleActivityOrdering(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "lifecycle-task-started-index-159.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 158); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-159', 'Migration 159', '', '');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt) VALUES
			('task-159', 'project-159', 'Task 159', 'active', 0, 'completed', 'p'),
			('other-task-159', 'project-159', 'Other Task 159', 'active', 0, 'completed', 'p');
		INSERT INTO agents (id, name, system_prompt) VALUES ('agent-159', 'Agent 159', 'x');
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 4000)
		INSERT INTO lifecycle_executions
			(id, task_id, agent_id, when_slot, skill_key, output_contract, status, input_json, output_json, started_at)
		SELECT 'exec-159-' || printf('%05d', n), 'task-159', 'agent-159', 'after_complete', 'summarize_activity', 'activity_summary', 'completed', '{"input":"hidden"}', '{"summary":"shown"}', datetime('2026-01-01 12:00:00', '-' || n || ' seconds')
		FROM seq;
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 4000)
		INSERT INTO lifecycle_executions
			(id, task_id, agent_id, when_slot, skill_key, output_contract, status, input_json, output_json, started_at)
		SELECT 'other-exec-159-' || printf('%05d', n), 'other-task-159', 'agent-159', 'after_complete', 'summarize_activity', 'activity_summary', 'completed', '{"input":"hidden"}', '{"summary":"shown"}', datetime('2026-01-01 12:00:00', '-' || n || ' seconds')
		FROM seq;
	`); err != nil {
		t.Fatalf("seed lifecycle rows: %v", err)
	}

	listQuery := `
		SELECT id, agent_id, when_slot, skill_key, output_contract, status, output_json, error, started_at, completed_at
		FROM lifecycle_executions
		WHERE task_id = ?
		ORDER BY started_at DESC, id DESC`
	before := explainQueryPlan(t, db, listQuery, "task-159")
	if !strings.Contains(before, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("migration 158 lifecycle list plan = %q, want temporary sort baseline", before)
	}

	if err := goose.UpTo(db, ".", 159); err != nil {
		t.Fatal(err)
	}

	after := explainQueryPlan(t, db, listQuery, "task-159")
	if !strings.Contains(after, "idx_lifecycle_executions_task_started") {
		t.Fatalf("migration 159 lifecycle list plan = %q, want task started index", after)
	}
	if strings.Contains(after, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("migration 159 lifecycle list plan = %q, want no temporary sort", after)
	}
}

func TestMigration135IndexesProjectScopedAlertOrdering(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "alerts-project-created-index-135.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 134); err != nil {
		t.Fatal(err)
	}

	// The production Alerts page newest-100 query filters by project and orders by
	// (created_at DESC, id DESC). Populate enough rows across many projects so the
	// planner makes a meaningful choice rather than trivially scanning.
	if _, err := db.Exec(`INSERT INTO projects (id, name, description, repo_path) VALUES ('target-135', 'Target 135', '', '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 4000)
		INSERT INTO alerts (project_id, title, created_at)
		SELECT 'target-135', 'a' || n, datetime('now', '-' || n || ' seconds') FROM seq`); err != nil {
		t.Fatal(err)
	}

	listQuery := `SELECT id FROM alerts WHERE project_id = ? ORDER BY created_at DESC, id DESC LIMIT 100 OFFSET 0`

	before := explainQueryPlan(t, db, listQuery, "target-135")
	if !strings.Contains(before, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("migration 134 alerts list plan = %q, want temporary sort baseline", before)
	}

	if err := goose.UpTo(db, ".", 135); err != nil {
		t.Fatal(err)
	}

	after := explainQueryPlan(t, db, listQuery, "target-135")
	if !strings.Contains(after, "idx_alerts_project_created") {
		t.Fatalf("migration 135 alerts list plan = %q, want project-plus-order index", after)
	}
	if strings.Contains(after, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("migration 135 alerts list plan = %q, want no temporary sort", after)
	}

	// The composite index leads with project_id, so the narrow project-only index
	// is redundant and must be dropped by the migration.
	var projectOnly int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_alerts_project_id'`).Scan(&projectOnly); err != nil {
		t.Fatal(err)
	}
	if projectOnly != 0 {
		t.Fatalf("idx_alerts_project_id index count = %d, want 0 after migration 135", projectOnly)
	}

	// A bare project_id equality lookup must remain indexed by the composite index.
	projectLookup := explainQueryPlan(t, db, `SELECT id FROM alerts WHERE project_id = ?`, "target-135")
	if strings.Contains(projectLookup, "SCAN alerts") {
		t.Fatalf("project lookup plan = %q, want indexed search after migration 135", projectLookup)
	}

	// The Down migration restores the narrow project-only index and drops the composite.
	if err := goose.DownTo(db, ".", 134); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_alerts_project_id'`).Scan(&projectOnly); err != nil {
		t.Fatal(err)
	}
	if projectOnly != 1 {
		t.Fatalf("idx_alerts_project_id index count = %d, want 1 after migration 135 down", projectOnly)
	}
	var composite int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_alerts_project_created'`).Scan(&composite); err != nil {
		t.Fatal(err)
	}
	if composite != 0 {
		t.Fatalf("idx_alerts_project_created index count = %d, want 0 after migration 135 down", composite)
	}
}

func TestMigration131RetiredAttachmentSessionRejectsNewOwners(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "retired-attachment-sessions-131.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatal(err)
	}

	const sessionID = "0123456789abcdef0123456789abcdef"
	if _, err := db.Exec(`INSERT INTO retired_attachment_sessions(session_id) VALUES (?)`, sessionID); err != nil {
		t.Fatalf("retiring attachment session: %v", err)
	}
	_, err := db.Exec(`
		INSERT INTO thread_inputs
			(id, scope, project_id, input_mode, input_status, content, attachment_session_id, queue_position)
		VALUES ('late-owner', 'chat', 'default', 'queued', 'pending', 'late', ?, 1)`, sessionID)
	if err == nil || !strings.Contains(err.Error(), "attachment session retired") {
		t.Fatalf("late owner error = %v, want attachment session retired", err)
	}

	plan := explainQueryPlan(t, db, `
		SELECT 1 FROM thread_inputs
		WHERE attachment_session_id = ?
		  AND attachment_session_id IS NOT NULL AND attachment_session_id <> ''`, sessionID)
	if !strings.Contains(plan, "USING COVERING INDEX idx_thread_inputs_attachment_session_id") {
		t.Fatalf("attachment session ownership plan = %q, want covering ownership index", plan)
	}
}

func seedMigration170QueuedCountFixture(tb testing.TB, db *sql.DB, threadInputs int) {
	tb.Helper()
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('target-project-170', 'Migration 170', '', '');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt) VALUES
			('target-task-170', 'target-project-170', 'Pending Task 170', 'active', 0, 'pending', 'p'),
			('queued-task-170', 'target-project-170', 'Queued Task 170', 'active', 0, 'queued', 'p'),
			('completed-task-170', 'target-project-170', 'Completed Task 170', 'active', 0, 'completed', 'p');
	`); err != nil {
		tb.Fatalf("seed migration 170 project/tasks: %v", err)
	}
	if _, err := db.Exec(`
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < ?)
		INSERT INTO thread_inputs (id, scope, project_id, task_id, input_mode, input_status, content, queue_position, created_at)
		SELECT
			'hist-170-' || printf('%06d', n),
			CASE WHEN n % 3 = 0 THEN 'task_thread' ELSE 'chat' END,
			'target-project-170',
			CASE WHEN n % 3 = 0 THEN 'completed-task-170' ELSE NULL END,
			CASE WHEN n % 2 = 0 THEN 'queued' ELSE 'steering' END,
			CASE WHEN n IN (50000, 100000, 150000) THEN 'pending' ELSE 'applied' END,
			'historical input',
			n,
			datetime('2026-01-01 00:00:00', '+' || n || ' seconds')
		FROM seq`, threadInputs); err != nil {
		tb.Fatalf("seed migration 170 historical thread inputs: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO thread_inputs (id, scope, project_id, task_id, input_mode, input_status, content, queue_position, created_at) VALUES
			('task-pending-170', 'task_thread', 'target-project-170', 'target-task-170', 'queued', 'pending', 'task pending', 1, '2026-01-02 00:00:00'),
			('chat-pending-170', 'chat', 'target-project-170', NULL, 'queued', 'pending', 'chat pending', 1, '2026-01-02 00:00:01');
	`); err != nil {
		tb.Fatalf("seed migration 170 sparse pending thread inputs: %v", err)
	}
}

func seedMigration171RecoverableChatFixture(tb testing.TB, db *sql.DB, historicalInputs, pendingProjects int) {
	tb.Helper()
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('recover-chat-default', 'Migration 171 default', '', '');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt) VALUES ('recover-chat-task-171', 'recover-chat-default', 'Migration 171 Task', 'active', 0, 'completed', 'p')`); err != nil {
		tb.Fatalf("seed migration 171 default rows: %v", err)
	}
	if _, err := db.Exec(`
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 1000)
		INSERT INTO projects (id, name, description, repo_path)
		SELECT 'recover-chat-' || printf('%05d', n), 'Recover Chat ' || n, '', ''
		FROM seq`); err != nil {
		tb.Fatalf("seed migration 171 projects: %v", err)
	}
	if _, err := db.Exec(`
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < ?)
		INSERT INTO thread_inputs (id, scope, project_id, input_mode, input_status, content, queue_position, created_at)
		SELECT
			'recover-hist-171-' || printf('%06d', n),
			'chat',
			'recover-chat-' || printf('%05d', ((n - 1) % 1000) + 1),
			'queued',
			CASE WHEN n % 2 = 0 THEN 'applied' ELSE 'cancelled' END,
			'historical chat input',
			n,
			datetime('2026-01-01 00:00:00', '+' || n || ' seconds')
		FROM seq`, historicalInputs); err != nil {
		tb.Fatalf("seed migration 171 historical thread inputs: %v", err)
	}
	if _, err := db.Exec(`
		WITH RECURSIVE seq(n) AS (SELECT 1000 - ? + 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 1000)
		INSERT INTO thread_inputs (id, scope, project_id, input_mode, input_status, content, queue_position, created_at)
		SELECT
			'recover-pending-171-' || printf('%05d', n),
			'chat',
			'recover-chat-' || printf('%05d', n),
			'queued',
			'pending',
			'pending chat input',
			n,
			'2026-01-02 00:00:00'
		FROM seq`, pendingProjects); err != nil {
		tb.Fatalf("seed migration 171 pending thread inputs: %v", err)
	}
}

func explainQueryPlan(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(details, "; ")
}

func BenchmarkMigration170SystemUpdateQueuedCount(b *testing.B) {
	for _, tc := range []struct {
		name    string
		version int64
	}{
		{name: "migration_169_scan", version: 169},
		{name: "migration_170_indexed", version: 170},
	} {
		b.Run(tc.name, func(b *testing.B) {
			dbPath := filepath.Join(b.TempDir(), tc.name+".db")
			db := openMigrationTestDB(b, dbPath)
			goose.SetBaseFS(migrations.FS)
			if err := goose.SetDialect("sqlite3"); err != nil {
				b.Fatal(err)
			}
			if err := goose.UpTo(db, ".", tc.version); err != nil {
				b.Fatal(err)
			}
			seedMigration170QueuedCountFixture(b, db, 200000)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var total int
				if err := db.QueryRow(systemUpdateQueuedCountQuery).Scan(&total); err != nil {
					b.Fatal(err)
				}
				if total != 7 {
					b.Fatalf("system update queued total = %d, want 7", total)
				}
			}
		})
	}
}

func TestMigration122DeletesFailedPublicationCreatedSchedulesBeforeDroppingJournal(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "automation-publication-schedules-122.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 121); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-122', 'Migration 122', '', '');
		INSERT INTO automations (id, project_id, stable_key, name, automation_type, lifecycle_state)
			VALUES ('automation-122', 'project-122', 'automation-122', 'Automation 122', 'custom', 'active');
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key, published_at)
			VALUES ('published-version-122', 'project-122', 'automation-122', 1, 'published', 'manual', 'custom', CURRENT_TIMESTAMP);
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key)
			VALUES ('failed-version-122', 'project-122', 'automation-122', 2, 'draft', 'manual', 'custom');
		UPDATE automations SET published_version_id = 'published-version-122' WHERE id = 'automation-122';
		INSERT INTO automation_nodes (id, project_id, automation_id, version_id, node_key, name, node_type, role)
			VALUES ('published-node-122', 'project-122', 'automation-122', 'published-version-122', 'published', 'Published', 'trigger', 'schedule');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt)
			VALUES ('published-task-122', 'project-122', 'Published task', 'scheduled', 2, 'pending', 'published');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt)
			VALUES ('failed-task-122', 'project-122', 'Failed task', 'scheduled', 2, 'pending', 'failed');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt)
			VALUES ('ordinary-task-122', 'project-122', 'Ordinary task', 'scheduled', 2, 'pending', 'ordinary');
		INSERT INTO schedules (id, task_id, run_at, repeat_type, repeat_interval, enabled, next_run)
			VALUES ('published-schedule-122', 'published-task-122', CURRENT_TIMESTAMP, 'daily', 1, 1, CURRENT_TIMESTAMP);
		INSERT INTO schedules (id, task_id, run_at, repeat_type, repeat_interval, enabled, next_run)
			VALUES ('failed-schedule-122', 'failed-task-122', CURRENT_TIMESTAMP, 'daily', 1, 0, CURRENT_TIMESTAMP);
		INSERT INTO schedules (id, task_id, run_at, repeat_type, repeat_interval, enabled, next_run)
			VALUES ('ordinary-schedule-122', 'ordinary-task-122', CURRENT_TIMESTAMP, 'daily', 1, 1, CURRENT_TIMESTAMP);
		INSERT INTO automation_definition_resources
			(project_id, automation_id, version_id, node_id, resource_type, resource_id, relation)
			VALUES ('project-122', 'automation-122', 'published-version-122', 'published-node-122', 'schedule', 'published-schedule-122', 'owned');
		INSERT INTO automation_trigger_owners
			(schedule_id, project_id, automation_id, version_id, node_id, ownership_state)
			VALUES ('published-schedule-122', 'project-122', 'automation-122', 'published-version-122', 'published-node-122', 'active');
		INSERT INTO automation_publication_attempts
			(id, project_id, automation_id, version_id, plan_revision, status)
			VALUES ('failed-attempt-122', 'project-122', 'automation-122', 'failed-version-122', 'failed-revision', 'failed');
		INSERT INTO automation_publication_steps
			(attempt_id, step_key, operation, target_key, status, resource_type, resource_id)
			VALUES ('failed-attempt-122', 'schedule:failed', 'create', 'schedule:failed', 'completed', 'schedule', 'failed-schedule-122');
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 122); err != nil {
		t.Fatal(err)
	}

	for scheduleID, want := range map[string]int{
		"failed-schedule-122":    0,
		"published-schedule-122": 1,
		"ordinary-schedule-122":  1,
	} {
		var got int
		if err := db.QueryRow(`SELECT COUNT(*) FROM schedules WHERE id = ?`, scheduleID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("schedule %s count = %d, want %d", scheduleID, got, want)
		}
	}
	var tasks int
	if err := db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE id IN ('published-task-122','failed-task-122','ordinary-task-122')`).Scan(&tasks); err != nil {
		t.Fatal(err)
	}
	if tasks != 3 {
		t.Fatalf("backing task count = %d, want 3", tasks)
	}
}

func TestMigration124_BackfillsOnlyFeatureOwnedAutomationIssueTasks(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "automation-issue-origin-124.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 123); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-124', 'Migration 124', '', '');
		INSERT INTO automations (id, project_id, stable_key, name, automation_type, lifecycle_state)
			VALUES ('automation-124', 'project-124', 'automation-124', 'Automation 124', 'custom', 'active');
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key)
			VALUES ('version-124', 'project-124', 'automation-124', 1, 'published', 'manual', 'custom');
		UPDATE automations SET published_version_id = 'version-124' WHERE id = 'automation-124';
		INSERT INTO automation_nodes (id, project_id, automation_id, version_id, node_key, name, node_type, role)
			VALUES ('task-node-124', 'project-124', 'automation-124', 'version-124', 'implementation', 'Implementation', 'agent_task', 'task');
		INSERT INTO automation_nodes (id, project_id, automation_id, version_id, node_key, name, node_type, role)
			VALUES ('action-node-124', 'project-124', 'automation-124', 'version-124', 'create-task', 'Create task', 'action', 'create_task');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt, created_via)
			VALUES ('feature-task-124', 'project-124', 'Feature issue task', 'backlog', 2, 'pending', 'feature', '');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt, created_via)
			VALUES ('generic-task-124', 'project-124', 'Generic task', 'backlog', 2, 'pending', 'generic', '');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt, created_via)
			VALUES ('wrong-node-task-124', 'project-124', 'Wrong node task', 'backlog', 2, 'pending', 'wrong node', '');
		INSERT INTO automation_work_items (id, project_id, automation_id, origin_version_id, work_item_key)
			VALUES ('feature-work-124', 'project-124', 'automation-124', 'version-124', 'feature-work-124');
		INSERT INTO automation_work_items (id, project_id, automation_id, origin_version_id, work_item_key)
			VALUES ('generic-work-124', 'project-124', 'automation-124', 'version-124', 'generic-work-124');
		INSERT INTO automation_work_items (id, project_id, automation_id, origin_version_id, work_item_key)
			VALUES ('wrong-node-work-124', 'project-124', 'automation-124', 'version-124', 'wrong-node-work-124');
		INSERT INTO automation_activities (id, project_id, automation_id, version_id, node_id, work_item_id, activity_key, activity_type, status)
			VALUES ('feature-activity-124', 'project-124', 'automation-124', 'version-124', 'task-node-124', 'feature-work-124', 'work-item:feature-work-124:implementation-task', 'create_task', 'completed');
		INSERT INTO automation_activities (id, project_id, automation_id, version_id, node_id, work_item_id, activity_key, activity_type, status)
			VALUES ('generic-activity-124', 'project-124', 'automation-124', 'version-124', 'task-node-124', 'generic-work-124', 'execution:generic:create-task', 'create_task', 'completed');
		INSERT INTO automation_activities (id, project_id, automation_id, version_id, node_id, work_item_id, activity_key, activity_type, status)
			VALUES ('wrong-node-activity-124', 'project-124', 'automation-124', 'version-124', 'action-node-124', 'wrong-node-work-124', 'work-item:wrong-node-work-124:implementation-task', 'create_task', 'completed');
		INSERT INTO automation_activity_resources (activity_id, resource_type, resource_id, relation)
			VALUES ('feature-activity-124', 'task', 'feature-task-124', 'child');
		INSERT INTO automation_activity_resources (activity_id, resource_type, resource_id, relation)
			VALUES ('generic-activity-124', 'task', 'generic-task-124', 'child');
		INSERT INTO automation_activity_resources (activity_id, resource_type, resource_id, relation)
			VALUES ('wrong-node-activity-124', 'task', 'wrong-node-task-124', 'child');
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 124); err != nil {
		t.Fatal(err)
	}

	for taskID, want := range map[string]string{
		"feature-task-124":    "automation:automation-124:implementation",
		"generic-task-124":    "",
		"wrong-node-task-124": "",
	} {
		var got string
		if err := db.QueryRow(`SELECT created_via FROM tasks WHERE id = ?`, taskID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("task %s created_via = %q, want %q", taskID, got, want)
		}
	}
}

func TestMigration127FailsClosedForExistingGitHubIssueClaims(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "automation-github-issue-dedup-127.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 126); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-127', 'Migration 127', '', '');
		INSERT INTO automation_github_issue_dedup_leases
			(project_id, repository_full_name, title_fingerprint, owner_token, lease_expires_at)
			VALUES ('project-127', 'example/runtime', 'uncertain', 'uncertain-owner', '2020-01-01 00:00:00');
		INSERT INTO automation_github_issue_dedup_leases
			(project_id, repository_full_name, title_fingerprint, owner_token, lease_expires_at, created_issue_number)
			VALUES ('project-127', 'example/runtime', 'completed', 'completed-owner', '2020-01-01 00:00:00', 91);
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 127); err != nil {
		t.Fatal(err)
	}

	for fingerprint, want := range map[string]string{"uncertain": "dispatched", "completed": "completed"} {
		var got string
		if err := db.QueryRow(`SELECT mutation_state FROM automation_github_issue_dedup_leases
			WHERE project_id = 'project-127' AND repository_full_name = 'example/runtime' AND title_fingerprint = ?`, fingerprint).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("claim %s mutation_state = %q, want %q", fingerprint, got, want)
		}
	}
	if _, err := db.Exec(`INSERT INTO automation_github_issue_dedup_leases
		(project_id, repository_full_name, title_fingerprint, owner_token, lease_expires_at)
		VALUES ('project-127', 'example/runtime', 'new-reservation', 'new-owner', CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	var newState string
	if err := db.QueryRow(`SELECT mutation_state FROM automation_github_issue_dedup_leases
		WHERE project_id = 'project-127' AND title_fingerprint = 'new-reservation'`).Scan(&newState); err != nil {
		t.Fatal(err)
	}
	if newState != "reserved" {
		t.Fatalf("new claim mutation_state = %q, want reserved", newState)
	}
}

func TestMigration128LeavesHistoricalGitHubIssueProjectionSourceUnknown(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "automation-github-issue-projection-source-128.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 127); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-128', 'Migration 128', '', '');
		INSERT INTO automation_github_issue_dedup_leases
			(project_id, repository_full_name, title_fingerprint, owner_token, lease_expires_at, created_issue_number, mutation_state)
			VALUES ('project-128', 'example/runtime', 'completed', 'completed-owner', '2020-01-01 00:00:00', 92, 'completed');
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 128); err != nil {
		t.Fatal(err)
	}
	var source string
	if err := db.QueryRow(`SELECT projection_source_json FROM automation_github_issue_dedup_leases
		WHERE project_id = 'project-128' AND title_fingerprint = 'completed'`).Scan(&source); err != nil {
		t.Fatal(err)
	}
	if source != "" {
		t.Fatalf("historical projection source = %q, want empty fail-closed provenance", source)
	}
}

func TestMigration125_RemovesLegacyDraftGraphsAndUnsavedAutomationShells(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "automation-current-graph-125.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 124); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-125', 'Migration 125', '', '');
		INSERT INTO automations (id, project_id, stable_key, name, automation_type, lifecycle_state)
			VALUES ('saved-automation-125', 'project-125', 'saved-125', 'Saved', 'custom', 'active');
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key, published_at)
			VALUES ('published-version-125', 'project-125', 'saved-automation-125', 1, 'published', 'manual', 'custom', CURRENT_TIMESTAMP);
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key)
			VALUES ('failed-draft-version-125', 'project-125', 'saved-automation-125', 2, 'draft', 'manual', 'custom');
		UPDATE automations SET published_version_id = 'published-version-125' WHERE id = 'saved-automation-125';
		INSERT INTO automation_graph_metadata (version_id, project_id, automation_id, candidate_json)
			VALUES ('failed-draft-version-125', 'project-125', 'saved-automation-125', '{"schema_version":1}');

		INSERT INTO automations (id, project_id, stable_key, name, automation_type, lifecycle_state)
			VALUES ('draft-shell-125', 'project-125', 'draft-125', 'Unsaved draft', 'custom', 'draft');
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key)
			VALUES ('draft-shell-version-125', 'project-125', 'draft-shell-125', 1, 'draft', 'manual', 'custom');
		INSERT INTO automation_graph_metadata (version_id, project_id, automation_id, candidate_json)
			VALUES ('draft-shell-version-125', 'project-125', 'draft-shell-125', '{"schema_version":1}');

		INSERT INTO automation_nodes (id, project_id, automation_id, version_id, node_key, name, node_type, role)
			VALUES ('published-node-125', 'project-125', 'saved-automation-125', 'published-version-125', 'published', 'Published', 'trigger', 'schedule');
		INSERT INTO automation_nodes (id, project_id, automation_id, version_id, node_key, name, node_type, role)
			VALUES ('failed-node-125', 'project-125', 'saved-automation-125', 'failed-draft-version-125', 'failed', 'Failed', 'trigger', 'schedule');
		INSERT INTO automation_nodes (id, project_id, automation_id, version_id, node_key, name, node_type, role)
			VALUES ('shell-node-125', 'project-125', 'draft-shell-125', 'draft-shell-version-125', 'shell', 'Shell', 'trigger', 'schedule');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt)
			VALUES ('published-task-125', 'project-125', 'Published task', 'scheduled', 2, 'pending', 'published');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt)
			VALUES ('failed-task-125', 'project-125', 'Failed task', 'scheduled', 2, 'pending', 'failed');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt)
			VALUES ('shell-task-125', 'project-125', 'Shell task', 'scheduled', 2, 'pending', 'shell');
		INSERT INTO schedules (id, task_id, run_at, repeat_type, repeat_interval, enabled, next_run)
			VALUES ('published-schedule-125', 'published-task-125', CURRENT_TIMESTAMP, 'daily', 1, 1, CURRENT_TIMESTAMP);
		INSERT INTO schedules (id, task_id, run_at, repeat_type, repeat_interval, enabled, next_run)
			VALUES ('failed-schedule-125', 'failed-task-125', CURRENT_TIMESTAMP, 'daily', 1, 0, CURRENT_TIMESTAMP);
		INSERT INTO schedules (id, task_id, run_at, repeat_type, repeat_interval, enabled, next_run)
			VALUES ('shell-schedule-125', 'shell-task-125', CURRENT_TIMESTAMP, 'daily', 1, 0, CURRENT_TIMESTAMP);
		INSERT INTO automation_definition_resources
			(project_id, automation_id, version_id, node_id, resource_type, resource_id, relation)
			VALUES ('project-125', 'saved-automation-125', 'published-version-125', 'published-node-125', 'schedule', 'published-schedule-125', 'owned');
		INSERT INTO automation_definition_resources
			(project_id, automation_id, version_id, node_id, resource_type, resource_id, relation)
			VALUES ('project-125', 'saved-automation-125', 'failed-draft-version-125', 'failed-node-125', 'schedule', 'failed-schedule-125', 'owned');
		INSERT INTO automation_definition_resources
			(project_id, automation_id, version_id, node_id, resource_type, resource_id, relation)
			VALUES ('project-125', 'draft-shell-125', 'draft-shell-version-125', 'shell-node-125', 'schedule', 'shell-schedule-125', 'owned');
		INSERT INTO automation_trigger_owners
			(schedule_id, project_id, automation_id, version_id, node_id, ownership_state)
			VALUES ('published-schedule-125', 'project-125', 'saved-automation-125', 'published-version-125', 'published-node-125', 'active');
		INSERT INTO automation_trigger_owners
			(schedule_id, project_id, automation_id, version_id, node_id, ownership_state)
			VALUES ('failed-schedule-125', 'project-125', 'saved-automation-125', 'failed-draft-version-125', 'failed-node-125', 'active');
		INSERT INTO automation_trigger_owners
			(schedule_id, project_id, automation_id, version_id, node_id, ownership_state)
			VALUES ('shell-schedule-125', 'project-125', 'draft-shell-125', 'draft-shell-version-125', 'shell-node-125', 'active');
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 125); err != nil {
		t.Fatal(err)
	}

	var graphCount, version, draftShells, retainedMetadata, admissionTable int
	if err := db.QueryRow(`SELECT COUNT(*), MIN(version) FROM automation_versions WHERE automation_id = 'saved-automation-125'`).Scan(&graphCount, &version); err != nil {
		t.Fatal(err)
	}
	if graphCount != 1 || version != 1 {
		t.Fatalf("saved Automation graphs = %d at version %d, want exactly one current graph at version 1", graphCount, version)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM automations WHERE id = 'draft-shell-125'`).Scan(&draftShells); err != nil {
		t.Fatal(err)
	}
	if draftShells != 0 {
		t.Fatalf("unsaved draft Automation shells = %d, want 0", draftShells)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM automation_graph_metadata WHERE version_id IN ('failed-draft-version-125','draft-shell-version-125')`).Scan(&retainedMetadata); err != nil {
		t.Fatal(err)
	}
	if retainedMetadata != 0 {
		t.Fatalf("retained legacy draft metadata = %d, want 0", retainedMetadata)
	}
	for scheduleID, want := range map[string]int{
		"published-schedule-125": 1,
		"failed-schedule-125":    0,
		"shell-schedule-125":     0,
	} {
		var got int
		if err := db.QueryRow(`SELECT COUNT(*) FROM schedules WHERE id = ?`, scheduleID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("schedule %s count = %d, want %d", scheduleID, got, want)
		}
	}
	var preservedTasks int
	if err := db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE id IN ('published-task-125','failed-task-125','shell-task-125')`).Scan(&preservedTasks); err != nil {
		t.Fatal(err)
	}
	if preservedTasks != 3 {
		t.Fatalf("backing task count = %d, want 3", preservedTasks)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'automation_paused_task_admissions'`).Scan(&admissionTable); err != nil {
		t.Fatal(err)
	}
	if admissionTable != 1 {
		t.Fatal("automation_paused_task_admissions table was not created")
	}
}

func TestMigration112_BackfillsOperationalAlertsWithoutInferringProject(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "alerts-112.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 111); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO projects (id, name, description, repo_path) VALUES ('legacy-project', 'Legacy', '', '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO alerts (id, project_id, type, severity, title, message) VALUES ('legacy-alert', 'legacy-project', 'task_failed', 'error', 'Legacy failure', 'preserve me')`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 112); err != nil {
		t.Fatal(err)
	}
	var projectID, scope, body, source, decision, processing string
	if err := db.QueryRow(`SELECT project_id, scope, body, source, decision_state, processing_state FROM alerts WHERE id = 'legacy-alert'`).Scan(&projectID, &scope, &body, &source, &decision, &processing); err != nil {
		t.Fatal(err)
	}
	if projectID != "legacy-project" || scope != "project" || body != "preserve me" || source != "operational" || decision != "not_required" || processing != "not_applicable" {
		t.Fatalf("unexpected legacy backfill: project=%q scope=%q body=%q source=%q decision=%q processing=%q", projectID, scope, body, source, decision, processing)
	}
	if _, err := db.Exec(`INSERT INTO alerts (project_id, type, severity, title) VALUES (NULL, 'custom', 'info', 'global')`); err == nil {
		t.Fatal("projectless/global alert unexpectedly inserted")
	}
}

// TestMigrations_PreserveForeignKeyData verifies that all migrations preserve
// foreign key referenced data when recreating tables.
func TestMigration100_RepairsSkippedChannelTargetsWhenOldLocalDiscordUsed099(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "old-discord-099.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 98); err != nil {
		t.Fatalf("failed to migrate to 098: %v", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS discord_authorized_users (
			id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
			project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			discord_user_id TEXT NOT NULL,
			display_name TEXT NOT NULL DEFAULT '',
			added_at DATETIME NOT NULL DEFAULT (datetime('now')),
			added_by TEXT NOT NULL DEFAULT 'web'
		);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_discord_auth_unique_user_id ON discord_authorized_users(project_id, discord_user_id);
		CREATE INDEX IF NOT EXISTS idx_discord_auth_project ON discord_authorized_users(project_id);
		CREATE INDEX IF NOT EXISTS idx_discord_auth_user ON discord_authorized_users(discord_user_id);
		CREATE TABLE IF NOT EXISTS discord_task_context (
			task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
			discord_channel_id TEXT NOT NULL,
			discord_thread_id TEXT NOT NULL DEFAULT '',
			discord_message_id TEXT NOT NULL DEFAULT '',
			discord_user_id TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT (datetime('now')),
			updated_at DATETIME NOT NULL DEFAULT (datetime('now'))
		);
		CREATE INDEX IF NOT EXISTS idx_discord_task_context_channel ON discord_task_context(discord_channel_id, discord_thread_id);
	`); err != nil {
		t.Fatalf("failed to simulate old local discord 099 schema: %v", err)
	}
	for _, column := range []string{"discord_channel_id", "discord_thread_id", "discord_message_id", "discord_user_id"} {
		if !tableHasColumn(t, db, "thread_inputs", column) {
			if _, err := db.Exec(`ALTER TABLE thread_inputs ADD COLUMN ` + column + ` TEXT NOT NULL DEFAULT ''`); err != nil {
				t.Fatalf("failed to simulate old local discord 099 column %s: %v", column, err)
			}
		}
	}
	if _, err := db.Exec(`INSERT INTO goose_db_version (version_id, is_applied) VALUES (99, 1)`); err != nil {
		t.Fatalf("failed to simulate old local discord 099 goose row: %v", err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("failed to run pending migrations after stale 099: %v", err)
	}

	for _, table := range []string{"channel_targets", "channel_message_sends", "discord_authorized_users", "discord_task_context", "discord_user_projects"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count); err != nil {
			t.Fatalf("failed to inspect table %s: %v", table, err)
		}
		if count != 1 {
			t.Fatalf("expected table %s to exist after repaired migration chain", table)
		}
	}
	for _, column := range []string{"discord_channel_id", "discord_thread_id", "discord_message_id", "discord_user_id"} {
		if !tableHasColumn(t, db, "thread_inputs", column) {
			t.Fatalf("expected thread_inputs.%s to exist after discord migration", column)
		}
	}
	var maxVersion int
	if err := db.QueryRow(`SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1`).Scan(&maxVersion); err != nil {
		t.Fatalf("failed to read max goose version: %v", err)
	}
	if maxVersion != latestMigrationVersion {
		t.Fatalf("max goose version = %d, want %d", maxVersion, latestMigrationVersion)
	}
}

func assertXChannelSchema172(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, table := range []string{"x_authorized_users", "x_user_projects", "x_task_context", "x_inbound_receipts"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("expected table %s", table)
		}
	}
	for table, columns := range map[string][]string{
		"x_task_context":     {"account_id", "conversation_id", "reply_to_tweet_id", "x_user_id", "username"},
		"x_inbound_receipts": {"lease_token", "lease_expires_at", "task_id"},
		"thread_inputs":      {"x_account_id", "x_conversation_id", "x_reply_to_tweet_id", "x_user_id", "x_username"},
	} {
		for _, column := range columns {
			if !tableHasColumn(t, db, table, column) {
				t.Fatalf("expected %s.%s after consolidated X migration", table, column)
			}
		}
	}
	for _, index := range []string{"idx_x_authorized_users_project", "idx_x_user_projects_project", "idx_x_task_context_conversation", "idx_x_inbound_receipts_project", "idx_x_inbound_receipts_task"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, index).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("expected index %s", index)
		}
	}
}

func TestMigration172CreatesConsolidatedXSchemaFromPublicBaseline(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "x-consolidated-fresh-172.db"))
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 171); err != nil {
		t.Fatalf("migrate to public baseline 171: %v", err)
	}
	if err := goose.UpTo(db, ".", 172); err != nil {
		t.Fatalf("apply consolidated X migration: %v", err)
	}
	assertXChannelSchema172(t, db)
	var maxVersion int
	if err := db.QueryRow(`SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1`).Scan(&maxVersion); err != nil {
		t.Fatal(err)
	}
	if maxVersion != 172 {
		t.Fatalf("max goose version = %d, want 172", maxVersion)
	}
}

func TestMigration172RollsBackConsolidatedXSchemaToPublicBaseline(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "x-consolidated-rollback-172.db"))
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 171); err != nil {
		t.Fatalf("migrate to public baseline 171: %v", err)
	}
	if err := goose.UpTo(db, ".", 172); err != nil {
		t.Fatalf("apply consolidated X migration: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects(id, name, description, repo_path) VALUES('x-rollback-project', 'X rollback', '', '');
		INSERT INTO x_authorized_users(project_id, x_user_id, username) VALUES('x-rollback-project', 'author', 'alice');
	`); err != nil {
		t.Fatalf("seed X rollback data: %v", err)
	}
	if err := goose.DownTo(db, ".", 171); err != nil {
		t.Fatalf("roll back consolidated X migration: %v", err)
	}

	for _, table := range []string{"x_authorized_users", "x_user_projects", "x_task_context", "x_inbound_receipts"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("expected table %s to be removed by rollback", table)
		}
	}
	for _, column := range []string{"x_account_id", "x_conversation_id", "x_reply_to_tweet_id", "x_user_id", "x_username"} {
		if tableHasColumn(t, db, "thread_inputs", column) {
			t.Fatalf("expected thread_inputs.%s to be removed by rollback", column)
		}
	}
	var projectName string
	if err := db.QueryRow(`SELECT name FROM projects WHERE id = 'x-rollback-project'`).Scan(&projectName); err != nil {
		t.Fatalf("public schema unusable after X rollback: %v", err)
	}
	if projectName != "X rollback" {
		t.Fatalf("project name = %q, want X rollback", projectName)
	}
}

func TestMigration173AddsXAuthorizedUserLookupIndex(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "x-authorized-user-index-173.db"))
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 172); err != nil {
		t.Fatalf("migrate to X schema 172: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects(id, name, description, repo_path) VALUES('x-index-project', 'X index', '', '');
		INSERT INTO x_authorized_users(project_id, x_user_id) VALUES('x-index-project', 'author');
	`); err != nil {
		t.Fatalf("seed X authorization lookup fixture: %v", err)
	}

	assertIndex := func(want bool) {
		t.Helper()
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, "idx_x_authorized_users_user_project").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if got := count == 1; got != want {
			t.Fatalf("X authorized-user lookup index exists = %v, want %v", got, want)
		}
	}
	assertIndex(false)

	if err := goose.UpTo(db, ".", 173); err != nil {
		t.Fatalf("apply X authorized-user lookup index migration: %v", err)
	}
	assertIndex(true)
	plan := explainQueryPlan(t, db, `
		SELECT p.id
		FROM x_authorized_users AS au
		JOIN projects AS p ON p.id = au.project_id
		WHERE au.x_user_id = ?
		ORDER BY p.is_default DESC, p.name ASC
		LIMIT 1`, "author")
	if !strings.Contains(plan, "idx_x_authorized_users_user_project") {
		t.Fatalf("X authorized-user lookup plan = %q, want user-keyed index", plan)
	}
	if strings.Contains(plan, "SCAN projects") {
		t.Fatalf("X authorized-user lookup plan scans projects: %q", plan)
	}

	if err := goose.DownTo(db, ".", 172); err != nil {
		t.Fatalf("roll back X authorized-user lookup index migration: %v", err)
	}
	assertIndex(false)
}

func TestMigration175BackfillsDurableAlertImplementationTaskHistory(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "alert-implementation-history-175.db"))
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 174); err != nil {
		t.Fatalf("migrate to public alert history baseline 174: %v", err)
	}

	const (
		projectID              = "11111111111111111111111111111111"
		completedWithoutLinkID = "55555555555555555555555555555555"
		eligibleWithoutLinkID  = "21212121212121212121212121212121"
		messageOnlyAlertID     = "66666666666666666666666666666666"
		failedResultAlertID    = "77777777777777777777777777777777"
		wrongCallerAlertID     = "88888888888888888888888888888888"
		uncorroboratedAlertID  = "99999999999999999999999999999999"
		forgedResultAlertID    = "19191919191919191919191919191919"
		liveTaskAlertID        = "15151515151515151515151515151515"
		linkedStateAlertID     = "16161616161616161616161616161616"
		projectionAlertID      = "17171717171717171717171717171717"
		pendingActivityAlertID = "25252525252525252525252525252525"
	)
	if _, err := db.Exec(`
		INSERT INTO projects(id, name, description, repo_path) VALUES
			('11111111111111111111111111111111', 'Reported project', '', ''),
			('22222222222222222222222222222222', 'Other project', '', '');
		INSERT INTO tasks(id, project_id, title, category, status) VALUES
			('33333333333333333333333333333333', '11111111111111111111111111111111', 'Approved inbox', 'scheduled', 'pending'),
			('44444444444444444444444444444444', '11111111111111111111111111111111', 'Other inbox', 'scheduled', 'pending'),
			('18181818181818181818181818181818', '11111111111111111111111111111111', 'Live implementation', 'completed', 'completed');
		INSERT INTO alerts(id, project_id, title, decision_state, processing_state, claimant, processing_error) VALUES
			('55555555555555555555555555555555', '11111111111111111111111111111111', 'Completed without durable link evidence', 'approved', 'completed', '33333333333333333333333333333333', 'Created and linked implementation task.'),
			('21212121212121212121212121212121', '11111111111111111111111111111111', 'Eligible topology without link event', 'approved', 'completed', '33333333333333333333333333333333', ''),
			('66666666666666666666666666666666', '11111111111111111111111111111111', 'Message only', 'approved', 'completed', '33333333333333333333333333333333', 'Created and linked implementation task aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.'),
			('77777777777777777777777777777777', '11111111111111111111111111111111', 'Failed tool result', 'approved', 'completed', '33333333333333333333333333333333', 'Failed to create linked implementation task.'),
			('88888888888888888888888888888888', '11111111111111111111111111111111', 'Wrong claimant topology', 'approved', 'completed', '44444444444444444444444444444444', ''),
			('99999999999999999999999999999999', '11111111111111111111111111111111', 'Uncorroborated task result', 'approved', 'completed', '33333333333333333333333333333333', ''),
			('19191919191919191919191919191919', '11111111111111111111111111111111', 'Forged result marker', 'approved', 'completed', '33333333333333333333333333333333', ''),
			('16161616161616161616161616161616', '11111111111111111111111111111111', 'Historical linked state', 'approved', 'implementation_task_linked', '33333333333333333333333333333333', ''),
			('17171717171717171717171717171717', '11111111111111111111111111111111', 'Automation projection', 'approved', 'completed', '33333333333333333333333333333333', ''),
			('25252525252525252525252525252525', '11111111111111111111111111111111', 'Pending task creation activity', 'approved', 'completed', '33333333333333333333333333333333', '');
		INSERT INTO alerts(id, project_id, title, decision_state, processing_state, claimant, implementation_task_id) VALUES
			('15151515151515151515151515151515', '11111111111111111111111111111111', 'Live implementation task', 'approved', 'failed', '33333333333333333333333333333333', '18181818181818181818181818181818');
		INSERT INTO executions(id, task_id, task_project_id, status, output) VALUES
			('dddddddddddddddddddddddddddddddd', '33333333333333333333333333333333', '11111111111111111111111111111111', 'completed',
			 '[Using tool: create_alert_implementation_task]' || char(10) || '[Using tool: create_alert_implementation_task]' || char(10) || '[Tool create_alert_implementation_task done]' || char(10) || '{"alert_id":"55555555555555555555555555555555","implementation_task_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","task":{"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","project_id":"11111111111111111111111111111111"}}' || char(10) || '[/Tool]' || char(10) || '[Tool create_alert_implementation_task done]' || char(10) || '{"alert_id":"21212121212121212121212121212121","implementation_task_id":"23232323232323232323232323232323","task":{"id":"23232323232323232323232323232323","project_id":"11111111111111111111111111111111"}}' || char(10) || '[/Tool]' || char(10)),
			('eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee', '33333333333333333333333333333333', '11111111111111111111111111111111', 'completed',
			 '[Using tool: create_alert_implementation_task]' || char(10) || '[Tool create_alert_implementation_task error]' || char(10) || '{"alert_id":"77777777777777777777777777777777","implementation_task_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}' || char(10) || '[/Tool]' || char(10)),
			('ffffffffffffffffffffffffffffffff', '44444444444444444444444444444444', '11111111111111111111111111111111', 'completed',
			 '[Using tool: create_alert_implementation_task]' || char(10) || '[Tool create_alert_implementation_task done]' || char(10) || '{"alert_id":"88888888888888888888888888888888","implementation_task_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","task":{"id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","project_id":"11111111111111111111111111111111"}}' || char(10) || '[/Tool]' || char(10)),
			('12121212121212121212121212121212', '33333333333333333333333333333333', '11111111111111111111111111111111', 'completed',
			 '[Using tool: create_alert_implementation_task]' || char(10) || '[Tool create_alert_implementation_task done]' || char(10) || '{"alert_id":"99999999999999999999999999999999","implementation_task_id":"cccccccccccccccccccccccccccccccc","task":{"id":"cccccccccccccccccccccccccccccccc","project_id":"11111111111111111111111111111111"}}' || char(10) || '[/Tool]' || char(10)),
			('20202020202020202020202020202020', '33333333333333333333333333333333', '11111111111111111111111111111111', 'completed',
				 '[Using tool: create_alert_implementation_task]' || char(10) || '[Tool create_alert_implementation_task done]' || char(10) || '{"alert_id":"19191919191919191919191919191919","implementation_task_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","task":{"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","project_id":"11111111111111111111111111111111"}}' || char(10) || '[/Tool]' || char(10));
		INSERT INTO llm_usage_events(id, provider, project_id, chat_thread_id) VALUES
			('13131313131313131313131313131313', 'test', '11111111111111111111111111111111', 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'),
			('24242424242424242424242424242424', 'test', '11111111111111111111111111111111', '23232323232323232323232323232323'),
			('14141414141414141414141414141414', 'test', '22222222222222222222222222222222', 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb');
		INSERT INTO automations (id, project_id, stable_key, name, automation_type, lifecycle_state)
			VALUES ('migration-175-automation', '11111111111111111111111111111111', 'migration-175', 'Migration history', 'custom', 'active');
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key)
			VALUES ('migration-175-version', '11111111111111111111111111111111', 'migration-175-automation', 1, 'published', 'manual', 'custom');
		UPDATE automations SET published_version_id = 'migration-175-version' WHERE id = 'migration-175-automation';
		INSERT INTO automation_nodes (id, project_id, automation_id, version_id, node_key, name, node_type, role) VALUES
			('migration-175-inbox-node', '11111111111111111111111111111111', 'migration-175-automation', 'migration-175-version', 'inbox', 'Approved inbox', 'agent_task', 'native_inbox'),
			('migration-175-node', '11111111111111111111111111111111', 'migration-175-automation', 'migration-175-version', 'implementation', 'Implementation', 'agent_task', 'implementation');
		INSERT INTO automation_edges (id, project_id, automation_id, version_id, source_node_id, target_node_id, edge_key)
			VALUES ('migration-175-edge', '11111111111111111111111111111111', 'migration-175-automation', 'migration-175-version', 'migration-175-inbox-node', 'migration-175-node', 'inbox-to-implementation');
		INSERT INTO automation_definition_resources (id, project_id, automation_id, version_id, node_id, resource_type, resource_id)
			VALUES ('migration-175-inbox-resource', '11111111111111111111111111111111', 'migration-175-automation', 'migration-175-version', 'migration-175-inbox-node', 'task', '33333333333333333333333333333333');
		INSERT INTO automation_artifact_mailbox_owners (project_id, automation_id, artifact_type, artifact_id, producer_node_key, action_node_key, gate_node_key, mailbox_node_key) VALUES
			('11111111111111111111111111111111', 'migration-175-automation', 'alert', '55555555555555555555555555555555', 'producer', 'action', 'gate', 'inbox'),
			('11111111111111111111111111111111', 'migration-175-automation', 'alert', '21212121212121212121212121212121', 'producer', 'action', 'gate', 'inbox'),
			('11111111111111111111111111111111', 'migration-175-automation', 'alert', '88888888888888888888888888888888', 'producer', 'action', 'gate', 'inbox');
		INSERT INTO automation_work_items (id, project_id, automation_id, origin_version_id, work_item_key)
			VALUES ('migration-175-work', '11111111111111111111111111111111', 'migration-175-automation', 'migration-175-version', 'migration-175-work');
		INSERT INTO automation_activities (id, project_id, automation_id, version_id, node_id, work_item_id, activity_key, activity_type, status) VALUES
			('migration-175-activity', '11111111111111111111111111111111', 'migration-175-automation', 'migration-175-version', 'migration-175-node', 'migration-175-work', 'migration-175-activity', 'create_implementation_task', 'completed'),
			('migration-175-pending-activity', '11111111111111111111111111111111', 'migration-175-automation', 'migration-175-version', 'migration-175-node', 'migration-175-work', 'migration-175-pending-activity', 'create_implementation_task', 'running');
		INSERT INTO automation_activity_resources (activity_id, resource_type, resource_id) VALUES
			('migration-175-activity', 'alert', '17171717171717171717171717171717'),
			('migration-175-activity', 'task', 'deleted-migration-175-task'),
			('migration-175-pending-activity', 'alert', '25252525252525252525252525252525'),
			('migration-175-pending-activity', 'task', 'pending-migration-175-task');
	`); err != nil {
		t.Fatalf("seed schema-174 alert task history: %v", err)
	}

	readHistory := func() map[string]int {
		t.Helper()
		rows, err := db.Query(`SELECT id, implementation_task_was_linked FROM alerts WHERE project_id = ? ORDER BY id`, projectID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := map[string]int{}
		for rows.Next() {
			var id string
			var linked int
			if err := rows.Scan(&id, &linked); err != nil {
				t.Fatal(err)
			}
			got[id] = linked
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return got
	}
	want := map[string]int{
		completedWithoutLinkID: 0,
		eligibleWithoutLinkID:  0,
		messageOnlyAlertID:     0,
		failedResultAlertID:    0,
		wrongCallerAlertID:     0,
		uncorroboratedAlertID:  0,
		forgedResultAlertID:    0,
		liveTaskAlertID:        1,
		linkedStateAlertID:     1,
		projectionAlertID:      1,
		pendingActivityAlertID: 0,
	}

	if err := goose.UpTo(db, ".", 175); err != nil {
		t.Fatalf("upgrade schema-174 alert history through migration 175: %v", err)
	}
	if got := readHistory(); !reflect.DeepEqual(got, want) {
		t.Fatalf("restored implementation task history = %#v, want %#v", got, want)
	}
	if err := goose.DownTo(db, ".", 174); err != nil {
		t.Fatalf("roll back alert implementation task history: %v", err)
	}
	var historyColumnCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('alerts') WHERE name = 'implementation_task_was_linked'`).Scan(&historyColumnCount); err != nil {
		t.Fatal(err)
	}
	if historyColumnCount != 0 {
		t.Fatalf("implementation task history columns after rollback = %d, want 0", historyColumnCount)
	}
	if err := goose.UpTo(db, ".", 175); err != nil {
		t.Fatalf("reapply alert implementation task history: %v", err)
	}
	if got := readHistory(); !reflect.DeepEqual(got, want) {
		t.Fatalf("reapplied implementation task history = %#v, want %#v", got, want)
	}
}

func TestMigration174UsesOrderedTaskDiscoveryAccessPath(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "task-discovery-order-index-174.db"))
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 173); err != nil {
		t.Fatalf("migrate to task schema 173: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects(id, name, description, repo_path)
		VALUES('task-discovery-index-project-174', 'Task discovery index', '', '');
		WITH RECURSIVE seq(n) AS (
			SELECT 1
			UNION ALL
			SELECT n + 1 FROM seq WHERE n < 4000
		)
		INSERT INTO tasks (id, project_id, title, category, status, updated_at)
		SELECT
			'task-discovery-index-174-' || printf('%05d', n),
			'task-discovery-index-project-174',
			'Discovery task ' || n,
			CASE WHEN n % 20 = 0 THEN 'chat' ELSE 'active' END,
			'pending',
			datetime('2026-01-01 00:00:00', '+' || n || ' seconds')
		FROM seq;
	`); err != nil {
		t.Fatalf("seed task discovery index fixture: %v", err)
	}

	pageQuery := `
		SELECT id, title, category, status, priority, updated_at, parent_task_id, swarm_role
		FROM tasks
		WHERE project_id = ? AND category != 'chat'
		ORDER BY updated_at DESC, id ASC
		LIMIT ? OFFSET ?`
	for _, limit := range []int{20, 50} {
		before := explainQueryPlan(t, db, pageQuery, "task-discovery-index-project-174", limit, 0)
		if !strings.Contains(before, "USE TEMP B-TREE FOR ORDER BY") {
			t.Fatalf("pre-174 discovery page plan for limit %d = %q, want temporary sort baseline", limit, before)
		}
	}

	if err := goose.UpTo(db, ".", 174); err != nil {
		t.Fatalf("apply task discovery order index migration: %v", err)
	}
	assertOrderedDiscoveryPlan := func(tb *testing.T, name, query string, args ...any) {
		tb.Helper()
		plan := explainQueryPlan(tb, db, query, args...)
		if strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
			tb.Fatalf("%s discovery page plan = %q, want no temporary sort", name, plan)
		}
		if !strings.Contains(plan, "USING") || !strings.Contains(plan, "project_id=?") {
			tb.Fatalf("%s discovery page plan = %q, want project-scoped ordered access", name, plan)
		}
	}
	for _, limit := range []int{20, 50} {
		assertOrderedDiscoveryPlan(t, "default", pageQuery, "task-discovery-index-project-174", limit, 0)
	}

	for _, category := range []string{"active", "backlog", "scheduled", "completed"} {
		category := category
		t.Run("category_"+category, func(t *testing.T) {
			query := `
				SELECT id, title, category, status, priority, updated_at, parent_task_id, swarm_role
				FROM tasks
				WHERE project_id = ? AND category != 'chat' AND category = ?
				ORDER BY updated_at DESC, id ASC
				LIMIT ? OFFSET ?`
			assertOrderedDiscoveryPlan(t, "category="+category, query, "task-discovery-index-project-174", category, 20, 0)
		})
	}
	for _, status := range []string{"pending", "queued", "running", "completed", "failed", "cancelled", "blocked"} {
		status := status
		t.Run("status_"+status, func(t *testing.T) {
			query := `
				SELECT id, title, category, status, priority, updated_at, parent_task_id, swarm_role
				FROM tasks
				WHERE project_id = ? AND category != 'chat' AND status = ?
				ORDER BY updated_at DESC, id ASC
				LIMIT ? OFFSET ?`
			assertOrderedDiscoveryPlan(t, "status="+status, query, "task-discovery-index-project-174", status, 20, 0)
		})
	}

	titlePlan := explainQueryPlan(t, db, `
		SELECT id, title, category, status, priority, updated_at, parent_task_id, swarm_role
		FROM tasks
		WHERE project_id = ? AND category != 'chat' AND title LIKE ?
		ORDER BY
			CASE WHEN LOWER(title) = LOWER(?) THEN 0
			     WHEN LOWER(title) LIKE LOWER(? || '%') THEN 1
			     ELSE 2 END,
			updated_at DESC, id ASC
		LIMIT ? OFFSET ?`, "task-discovery-index-project-174", "%Discovery%", "Discovery", "Discovery", 20, 0)
	if !strings.Contains(titlePlan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("title-filtered discovery plan = %q, want CASE ordering to remain separately planned", titlePlan)
	}

	if err := goose.DownTo(db, ".", 173); err != nil {
		t.Fatalf("roll back task discovery order index migration: %v", err)
	}
	for _, limit := range []int{20, 50} {
		afterDown := explainQueryPlan(t, db, pageQuery, "task-discovery-index-project-174", limit, 0)
		if !strings.Contains(afterDown, "USE TEMP B-TREE FOR ORDER BY") {
			t.Fatalf("post-174-down discovery page plan for limit %d = %q, want temporary sort restored", limit, afterDown)
		}
	}
}

func TestMigration195_ChannelTargetListOrderIndex(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "channel-target-list-order-195.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 193); err != nil {
		t.Fatalf("migrate to channel target schema 193: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects(id, name, description, repo_path)
		VALUES('channel-target-list-order-project-195', 'Channel target list order', '', '');
		WITH RECURSIVE seq(n) AS (
			SELECT 1
			UNION ALL
			SELECT n + 1 FROM seq WHERE n < 2000
		)
		INSERT INTO channel_targets (id, project_id, platform, target_kind, name, target_id, thread_id, is_home, default_subject, updated_at)
		SELECT
			'channel-target-list-order-195-' || printf('%05d', n),
			'channel-target-list-order-project-195',
			CASE n % 4 WHEN 0 THEN 'discord' WHEN 1 THEN 'email' WHEN 2 THEN 'slack' ELSE 'telegram' END,
			CASE n % 4 WHEN 1 THEN 'email' WHEN 3 THEN 'chat' ELSE 'channel' END,
			'name-' || printf('%05d', n),
			'dest-' || printf('%05d', n),
			'',
			CASE WHEN n % 500 = 0 THEN 1 ELSE 0 END,
			'Subject ' || n,
			datetime('2026-01-01 00:00:00', '+' || n || ' seconds')
		FROM seq;
	`); err != nil {
		t.Fatalf("seed channel target list order fixture: %v", err)
	}

	pageQuery := `
		SELECT project_id, platform, target_kind, name, target_id, thread_id, is_home, default_subject
		FROM channel_targets
		WHERE project_id = ?
		ORDER BY platform ASC, is_home DESC, name ASC, target_id ASC
		LIMIT ? OFFSET ?`
	before := explainQueryPlan(t, db, pageQuery, "channel-target-list-order-project-195", 50, 0)
	if !strings.Contains(before, "USE TEMP B-TREE") {
		t.Fatalf("pre-195 channel target page plan = %q, want temporary sort baseline", before)
	}

	if err := goose.UpTo(db, ".", 195); err != nil {
		t.Fatalf("apply channel target list order index migration: %v", err)
	}
	after := explainQueryPlan(t, db, pageQuery, "channel-target-list-order-project-195", 50, 0)
	if strings.Contains(after, "USE TEMP B-TREE") {
		t.Fatalf("post-195 channel target page plan = %q, want no temporary sort", after)
	}
	if !strings.Contains(after, "idx_channel_targets_project_list_order") || !strings.Contains(after, "project_id=?") {
		t.Fatalf("post-195 channel target page plan = %q, want list-order index", after)
	}

	if err := goose.DownTo(db, ".", 193); err != nil {
		t.Fatalf("roll back channel target list order index migration: %v", err)
	}
	afterDown := explainQueryPlan(t, db, pageQuery, "channel-target-list-order-project-195", 50, 0)
	if !strings.Contains(afterDown, "USE TEMP B-TREE") {
		t.Fatalf("post-195-down channel target page plan = %q, want temporary sort restored", afterDown)
	}
}

func TestMigration196AddsProviderSessionStateWithoutChangingCompactionState(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "provider-session-state-196.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 195); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO chat_compaction_checkpoints (
		scope_type, scope_id, model_config_id, compatibility_key, source_execution_id,
		history_json, summary, strategy, provider_state_json
	) VALUES ('chat_project', 'project-196', 'model-196', 'compat-196', 'exec-196',
		'[]', 'summary-196', 'openai_responses', '[{"type":"compaction"}]')`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 196); err != nil {
		t.Fatal(err)
	}
	var summary, providerState, sessionState string
	if err := db.QueryRow(`SELECT summary, provider_state_json, provider_session_state_json
		FROM chat_compaction_checkpoints WHERE scope_type = 'chat_project' AND scope_id = 'project-196'`).
		Scan(&summary, &providerState, &sessionState); err != nil {
		t.Fatal(err)
	}
	if summary != "summary-196" || providerState != `[{"type":"compaction"}]` || sessionState != "" {
		t.Fatalf("migrated state = summary %q provider %q session %q", summary, providerState, sessionState)
	}
	if err := goose.DownTo(db, ".", 195); err != nil {
		t.Fatal(err)
	}
	if tableHasColumn(t, db, "chat_compaction_checkpoints", "provider_session_state_json") {
		t.Fatal("migration 196 rollback retained provider_session_state_json")
	}
}

func TestMigration197AddsDurableProviderSteeringLedger(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "provider-steering-197.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 196); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 197); err != nil {
		t.Fatal(err)
	}
	var tableCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'thread_input_provider_steering'`).Scan(&tableCount); err != nil {
		t.Fatal(err)
	}
	if tableCount != 1 {
		t.Fatalf("provider steering table count = %d, want 1", tableCount)
	}
	if err := goose.DownTo(db, ".", 196); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'thread_input_provider_steering'`).Scan(&tableCount); err != nil {
		t.Fatal(err)
	}
	if tableCount != 0 {
		t.Fatal("migration 197 rollback retained provider steering table")
	}
}

func TestMigration202QuarantinesUnresolvedProviderSteering(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "recover-provider-steering-202.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 201); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path)
		VALUES ('provider-steering-202', 'Provider steering 202', '', '');
		INSERT INTO thread_inputs
			(id, scope, project_id, input_mode, input_status, content, queue_position)
		VALUES
			('ambiguous-202', 'chat', 'provider-steering-202', 'steering', 'pending', 'ambiguous', 1),
			('pending-202', 'chat', 'provider-steering-202', 'steering', 'pending', 'pending', 2),
			('confirmed-202', 'chat', 'provider-steering-202', 'steering', 'applied', 'confirmed', 3);
		INSERT INTO thread_input_provider_steering
			(thread_input_id, steering_id, delivery_state)
		VALUES
			('ambiguous-202', 'steer-ambiguous-202', 'accepted_ambiguous'),
			('pending-202', 'steer-pending-202', 'accepted_pending'),
			('confirmed-202', 'steer-confirmed-202', 'accepted_confirmed');
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 202); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"ambiguous-202", "pending-202"} {
		var mode, turnID, expectedTurnID string
		if err := db.QueryRow(`SELECT input_mode, COALESCE(turn_id, ''), COALESCE(expected_turn_id, '') FROM thread_inputs WHERE id = ?`, id).
			Scan(&mode, &turnID, &expectedTurnID); err != nil {
			t.Fatal(err)
		}
		if mode != "steering" || turnID != "" || expectedTurnID != "" {
			t.Fatalf("quarantined input %s = mode %q turn %q expected %q", id, mode, turnID, expectedTurnID)
		}
	}
	var unresolved int
	if err := db.QueryRow(`SELECT COUNT(*) FROM thread_input_provider_steering WHERE delivery_state != 'accepted_confirmed'`).Scan(&unresolved); err != nil {
		t.Fatal(err)
	}
	if unresolved != 2 {
		t.Fatalf("unresolved provider steering rows = %d, want 2", unresolved)
	}
	var ambiguous int
	if err := db.QueryRow(`SELECT COUNT(*) FROM thread_input_provider_steering WHERE delivery_state = 'accepted_ambiguous'`).Scan(&ambiguous); err != nil {
		t.Fatal(err)
	}
	if ambiguous != 2 {
		t.Fatalf("ambiguous provider steering rows = %d, want 2", ambiguous)
	}
	var confirmed int
	if err := db.QueryRow(`SELECT COUNT(*) FROM thread_input_provider_steering WHERE thread_input_id = 'confirmed-202' AND delivery_state = 'accepted_confirmed'`).Scan(&confirmed); err != nil {
		t.Fatal(err)
	}
	if confirmed != 1 {
		t.Fatal("confirmed provider steering receipt was removed")
	}
}

func TestMigration203ForwardQuarantinesProviderSteering(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "forward-quarantine-provider-steering-203.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 202); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path)
		VALUES ('provider-steering-203', 'Provider steering 203', '', '');
		INSERT INTO thread_inputs
			(id, scope, project_id, input_mode, input_status, content, queue_position)
		VALUES ('pending-203', 'chat', 'provider-steering-203', 'steering', 'pending', 'pending', 1);
		INSERT INTO thread_input_provider_steering
			(thread_input_id, steering_id, delivery_state)
		VALUES ('pending-203', 'steer-pending-203', 'accepted_pending');
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 203); err != nil {
		t.Fatal(err)
	}

	var state string
	if err := db.QueryRow(`SELECT delivery_state FROM thread_input_provider_steering WHERE thread_input_id = 'pending-203'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "accepted_ambiguous" {
		t.Fatalf("provider steering state = %q, want accepted_ambiguous", state)
	}
}

func TestMigration108_SystemChannelInboundAuthorizationDedupe(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "system-channel-auth.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 107); err != nil {
		t.Fatalf("failed to migrate to 107: %v", err)
	}
	for _, id := range []string{"project-one", "project-two"} {
		if _, err := db.Exec(`INSERT INTO projects (id, name, description, repo_path) VALUES (?, ?, '', '')`, id, id); err != nil {
			t.Fatalf("failed to insert project %s: %v", id, err)
		}
	}
	if _, err := db.Exec(`
		INSERT INTO slack_authorized_users (id, project_id, slack_user_id, display_name) VALUES ('slack-one', 'project-one', 'U123', 'One');
		INSERT INTO slack_authorized_users (id, project_id, slack_user_id, display_name) VALUES ('slack-two', 'project-two', 'U123', 'Two');
		INSERT INTO discord_authorized_users (id, project_id, discord_user_id, display_name) VALUES ('discord-one', 'project-one', '123456789012345678', 'One');
		INSERT INTO discord_authorized_users (id, project_id, discord_user_id, display_name) VALUES ('discord-two', 'project-two', '123456789012345678', 'Two');
		INSERT INTO email_authorized_senders (id, project_id, email_address, display_name) VALUES ('email-one', 'project-one', 'sender@example.com', 'One');
		INSERT INTO email_authorized_senders (id, project_id, email_address, display_name) VALUES ('email-two', 'project-two', 'SENDER@example.com', 'Two');
		INSERT INTO telegram_authorized_users (id, project_id, telegram_user_id, telegram_username, display_name) VALUES ('telegram-one', 'project-one', 999, '', 'One');
		INSERT INTO telegram_authorized_users (id, project_id, telegram_user_id, telegram_username, display_name) VALUES ('telegram-two', 'project-two', 999, '', 'Two');
		INSERT INTO telegram_authorized_users (id, project_id, telegram_user_id, telegram_username, display_name) VALUES ('telegram-username-one', 'project-one', 0, 'AliceUser', 'One');
		INSERT INTO telegram_authorized_users (id, project_id, telegram_user_id, telegram_username, display_name) VALUES ('telegram-username-two', 'project-two', 0, 'aliceuser', 'Two');
	`); err != nil {
		t.Fatalf("failed to seed duplicate auth rows: %v", err)
	}
	if err := goose.UpTo(db, ".", 108); err != nil {
		t.Fatalf("failed to run migration 108: %v", err)
	}
	assertSingleAuthRow := func(table, where string) {
		t.Helper()
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE ` + where).Scan(&count); err != nil {
			t.Fatalf("failed to count %s: %v", table, err)
		}
		if count != 1 {
			t.Fatalf("%s duplicate count = %d, want 1", table, count)
		}
	}
	assertSingleAuthRow("slack_authorized_users", `slack_user_id = 'U123'`)
	assertSingleAuthRow("discord_authorized_users", `discord_user_id = '123456789012345678'`)
	assertSingleAuthRow("email_authorized_senders", `lower(email_address) = 'sender@example.com'`)
	assertSingleAuthRow("telegram_authorized_users", `telegram_user_id = 999`)
	assertSingleAuthRow("telegram_authorized_users", `lower(telegram_username) = 'aliceuser'`)
	if _, err := db.Exec(`INSERT INTO telegram_authorized_users (id, project_id, telegram_user_id, telegram_username, display_name) VALUES ('telegram-username-three', 'project-two', 0, 'ALICEUSER', 'Three')`); err == nil {
		t.Fatal("expected global Telegram username uniqueness to reject mixed-case duplicate")
	}
	if err := goose.UpTo(db, ".", 180); err != nil {
		t.Fatalf("failed to restore project-scoped authorization migration: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO slack_authorized_users (id, project_id, slack_user_id, display_name) VALUES ('slack-project-two', 'project-two', 'U123', 'Two Again');
		INSERT INTO discord_authorized_users (id, project_id, discord_user_id, display_name) VALUES ('discord-project-two', 'project-two', '123456789012345678', 'Two Again');
		INSERT INTO email_authorized_senders (id, project_id, email_address, display_name) VALUES ('email-project-two', 'project-two', 'sender@example.com', 'Two Again');
		INSERT INTO telegram_authorized_users (id, project_id, telegram_user_id, telegram_username, display_name) VALUES ('telegram-project-two', 'project-two', 999, '', 'Two Again');
		INSERT INTO telegram_authorized_users (id, project_id, telegram_user_id, telegram_username, display_name) VALUES ('telegram-username-project-two', 'project-two', 0, 'ALICEUSER', 'Two Again');
	`); err != nil {
		t.Fatalf("project-scoped authorization migration must permit same identities in another project: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO channel_targets (id, project_id, platform, name, target_id) VALUES ('target-one', 'project-one', 'email', '', 'one@example.com')`); err != nil {
		t.Fatalf("channel_targets must remain project-scoped and insertable after auth migration: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO channel_targets (id, project_id, platform, name, target_id) VALUES ('target-two', 'project-two', 'email', '', 'one@example.com')`); err != nil {
		t.Fatalf("same outbound target destination should remain allowed in another project: %v", err)
	}
}

func TestMigration105_AllowsMixtureProviderAndConfig(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "mixture-105.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("failed to run migrations: %v", err)
	}
	if !tableHasColumn(t, db, "agent_configs", "mixture_config_json") {
		t.Fatal("expected agent_configs.mixture_config_json column")
	}
	if _, err := db.Exec(`INSERT INTO agent_configs (id, name, provider, model, auth_method, mixture_config_json) VALUES ('mixture-105', 'Mixture', 'mixture', 'default', 'api_key', '{"enabled":false}')`); err != nil {
		t.Fatalf("expected mixture provider row to insert: %v", err)
	}
	var raw string
	if err := db.QueryRow(`SELECT mixture_config_json FROM agent_configs WHERE id = 'mixture-105'`).Scan(&raw); err != nil {
		t.Fatalf("failed to read mixture config: %v", err)
	}
	if raw != `{"enabled":false}` {
		t.Fatalf("mixture_config_json = %q", raw)
	}
}

func TestMigration107_AllowsLocalDatabaseWithOldSwarmVersion106(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "old-swarm-106.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 105); err != nil {
		t.Fatalf("failed to migrate to 105: %v", err)
	}
	if _, err := db.Exec(`
		ALTER TABLE tasks ADD COLUMN swarm_role TEXT NOT NULL DEFAULT '';
		ALTER TABLE tasks ADD COLUMN swarm_status TEXT NOT NULL DEFAULT '';
		ALTER TABLE tasks ADD COLUMN swarm_config TEXT NOT NULL DEFAULT '{}';
		ALTER TABLE tasks ADD COLUMN swarm_sequence INTEGER NOT NULL DEFAULT 0;
		CREATE INDEX IF NOT EXISTS idx_tasks_swarm_parent
		  ON tasks(parent_task_id, swarm_role, swarm_sequence);
	`); err != nil {
		t.Fatalf("failed to simulate old local swarm schema: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO goose_db_version (version_id, is_applied) VALUES (106, 1)`); err != nil {
		t.Fatalf("failed to simulate old local swarm 106 goose row: %v", err)
	}

	if err := goose.Up(db, ".", goose.WithAllowMissing()); err != nil {
		t.Fatalf("expected allow-missing migrations to recover old local swarm 106 database: %v", err)
	}

	for _, column := range []string{"swarm_role", "swarm_status", "swarm_config", "swarm_sequence"} {
		if !tableHasColumn(t, db, "tasks", column) {
			t.Fatalf("expected tasks.%s after swarm migration recovery", column)
		}
	}
	for _, table := range []string{"email_authorized_senders", "email_task_context"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count); err != nil {
			t.Fatalf("failed to inspect table %s: %v", table, err)
		}
		if count != 1 {
			t.Fatalf("expected table %s to exist after recovered migration chain", table)
		}
	}
	var maxVersion int
	if err := db.QueryRow(`SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1`).Scan(&maxVersion); err != nil {
		t.Fatalf("failed to read max goose version: %v", err)
	}
	if maxVersion != latestMigrationVersion {
		t.Fatalf("max goose version = %d, want %d", maxVersion, latestMigrationVersion)
	}
}

func tableHasColumn(t *testing.T, db *sql.DB, table, column string) bool {
	t.Helper()
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		t.Fatalf("failed to inspect columns for %s: %v", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			t.Fatalf("failed to scan column for %s: %v", table, err)
		}
		if name == column {
			return true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("failed to iterate columns for %s: %v", table, err)
	}
	return false
}

func TestMigration100_ChannelTargetsAllowMultipleUnnamedTargets(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "channel-targets.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("failed to run migrations: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO projects (id, name, description, repo_path) VALUES ('channel-target-project', 'Channel Target Project', '', '')`); err != nil {
		t.Fatalf("failed to insert project: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO channel_targets (id, project_id, platform, name, target_id) VALUES ('target-one', 'channel-target-project', 'email', '', 'one@example.com')`); err != nil {
		t.Fatalf("failed to insert first unnamed target: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO channel_targets (id, project_id, platform, name, target_id) VALUES ('target-two', 'channel-target-project', 'email', '', 'two@example.com')`); err != nil {
		t.Fatalf("expected second unnamed target to be allowed: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO channel_targets (id, project_id, platform, name, target_id) VALUES ('target-three', 'channel-target-project', 'email', 'billing', 'three@example.com')`); err != nil {
		t.Fatalf("failed to insert named target: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO channel_targets (id, project_id, platform, name, target_id) VALUES ('target-four', 'channel-target-project', 'email', 'billing', 'four@example.com')`); err == nil {
		t.Fatal("expected duplicate non-empty target name to be rejected")
	}
}

func TestMigrations_PreserveForeignKeyData(t *testing.T) {
	// Create a temporary database
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	db := openMigrationTestDB(t, dbPath)

	// Run all migrations
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("failed to run migrations: %v", err)
	}

	// Create test data
	// Create a project
	if _, err := db.Exec(`INSERT INTO projects (id, name, description, repo_path) VALUES ('test-project', 'Test Project', 'Test', '/tmp')`); err != nil {
		t.Fatalf("failed to insert project: %v", err)
	}

	// Create a task
	if _, err := db.Exec(`INSERT INTO tasks (id, project_id, title, category, status) VALUES ('test-task', 'test-project', 'Test Task', 'scheduled', 'pending')`); err != nil {
		t.Fatalf("failed to insert task: %v", err)
	}

	// Create a schedule
	if _, err := db.Exec(`INSERT INTO schedules (id, task_id, run_at, repeat_type) VALUES ('test-schedule', 'test-task', datetime('now'), 'daily')`); err != nil {
		t.Fatalf("failed to insert schedule: %v", err)
	}

	// Create an execution
	if _, err := db.Exec(`INSERT INTO executions (id, task_id, status, started_at) VALUES ('test-exec', 'test-task', 'completed', datetime('now'))`); err != nil {
		t.Fatalf("failed to insert execution: %v", err)
	}

	// Verify the data exists
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM schedules WHERE task_id = 'test-task'").Scan(&count); err != nil {
		t.Fatalf("failed to count schedules: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 schedule, got %d", count)
	}

	if err := db.QueryRow("SELECT COUNT(*) FROM executions WHERE task_id = 'test-task'").Scan(&count); err != nil {
		t.Fatalf("failed to count executions: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 execution, got %d", count)
	}

	// Now verify that the schema has proper constraints
	var schema string
	if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='tasks'").Scan(&schema); err != nil {
		t.Fatalf("failed to get tasks schema: %v", err)
	}

	// Check for CHECK constraints
	if schema == "" {
		t.Fatal("tasks table schema is empty")
	}

	// Verify foreign keys are enabled
	var fkEnabled int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&fkEnabled); err != nil {
		t.Fatalf("failed to check foreign keys: %v", err)
	}
	if fkEnabled != 1 {
		t.Fatal("foreign keys should be enabled")
	}

	t.Logf("✅ All migrations completed successfully and preserved foreign key data")
}

func TestMigrations_AgentsTableDoesNotContainColorColumn(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("failed to run migrations: %v", err)
	}

	rows, err := db.Query("PRAGMA table_info(agents)")
	if err != nil {
		t.Fatalf("failed to inspect agents schema: %v", err)
	}
	defer rows.Close()

	for rows.Next() {
		var cid int
		var name string
		var colType string
		var notNull int
		var defaultValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultValue, &pk); err != nil {
			t.Fatalf("failed to scan agents column metadata: %v", err)
		}
		if name == "color" {
			t.Fatalf("expected agents table to not include legacy color column")
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("failed during agents schema inspection: %v", err)
	}
}

// TestMigrations_TaskConstraints verifies that the latest schema enforces task
// category and status constraints while allowing custom tags since migration 229.
func TestMigrations_TaskConstraints(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("failed to run migrations: %v", err)
	}

	// Create a project first
	if _, err := db.Exec(`INSERT INTO projects (id, name) VALUES ('test-proj', 'Test')`); err != nil {
		t.Fatalf("failed to insert project: %v", err)
	}

	// Test category CHECK constraint
	_, err := db.Exec(`INSERT INTO tasks (id, project_id, title, category) VALUES ('t1', 'test-proj', 'Test 1', 'invalid-category')`)
	if err == nil {
		t.Fatal("expected error for invalid category, got nil")
	}

	// Test status CHECK constraint
	_, err = db.Exec(`INSERT INTO tasks (id, project_id, title, status) VALUES ('t2', 'test-proj', 'Test 2', 'invalid-status')`)
	if err == nil {
		t.Fatal("expected error for invalid status, got nil")
	}

	// Custom tags are allowed by migration 229.
	_, err = db.Exec(`INSERT INTO tasks (id, project_id, title, tag) VALUES ('custom-tag-task', 'test-proj', 'Test 3', 'docs/security')`)
	if err != nil {
		t.Fatalf("expected custom tag insert to succeed: %v", err)
	}

	// Valid inserts should succeed
	if _, err := db.Exec(`INSERT INTO tasks (id, project_id, title, category, status, tag) VALUES ('t4', 'test-proj', 'Test 4', 'active', 'pending', 'feature')`); err != nil {
		t.Fatalf("expected valid insert to succeed: %v", err)
	}

	t.Logf("✅ All CHECK constraints working correctly")
}

func TestMigrations_GitHubRepoURLAndTaskPullRequests(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("failed to run migrations: %v", err)
	}

	// Ensure projects.repo_url exists
	rows, err := db.Query("PRAGMA table_info(projects)")
	if err != nil {
		t.Fatalf("failed to inspect projects table: %v", err)
	}
	defer rows.Close()

	repoURLExists := false
	for rows.Next() {
		var cid int
		var name string
		var colType string
		var notNull int
		var defaultValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultValue, &pk); err != nil {
			t.Fatalf("failed to scan projects column: %v", err)
		}
		if name == "repo_url" {
			repoURLExists = true
		}
	}
	if !repoURLExists {
		t.Fatal("expected projects table to include repo_url column")
	}

	prRows, err := db.Query("PRAGMA table_info(task_pull_requests)")
	if err != nil {
		t.Fatalf("failed to inspect task_pull_requests table: %v", err)
	}
	defer prRows.Close()
	prColumns := map[string]bool{}
	for prRows.Next() {
		var cid int
		var name string
		var colType string
		var notNull int
		var defaultValue sql.NullString
		var pk int
		if err := prRows.Scan(&cid, &name, &colType, &notNull, &defaultValue, &pk); err != nil {
			t.Fatalf("failed to scan task_pull_requests column: %v", err)
		}
		prColumns[name] = true
	}
	for _, column := range []string{"issue_number", "issue_url"} {
		if !prColumns[column] {
			t.Fatalf("expected task_pull_requests table to include %s column", column)
		}
	}

	// Ensure task_pull_requests exists and enforces task_id uniqueness/FK by insertion
	_, err = db.Exec(`INSERT INTO projects (id, name, description, repo_path, repo_url) VALUES ('gh-proj', 'GH Project', '', '/tmp/repo', 'https://github.com/openvibely/openvibely')`)
	if err != nil {
		t.Fatalf("failed to insert project: %v", err)
	}
	_, err = db.Exec(`INSERT INTO tasks (id, project_id, title, category, status) VALUES ('gh-task', 'gh-proj', 'Task', 'active', 'pending')`)
	if err != nil {
		t.Fatalf("failed to insert task: %v", err)
	}
	_, err = db.Exec(`INSERT INTO task_pull_requests (task_id, pr_number, pr_url, pr_state, issue_number, issue_url) VALUES ('gh-task', 10, 'https://github.com/openvibely/openvibely/pull/10', 'open', 20, 'https://github.com/openvibely/openvibely/issues/20')`)
	if err != nil {
		t.Fatalf("failed to insert task pull request: %v", err)
	}
	var issueNumber int
	var issueURL string
	if err := db.QueryRow(`SELECT issue_number, issue_url FROM task_pull_requests WHERE task_id = 'gh-task'`).Scan(&issueNumber, &issueURL); err != nil {
		t.Fatalf("failed to query task pull request issue metadata: %v", err)
	}
	if issueNumber != 20 || issueURL != "https://github.com/openvibely/openvibely/issues/20" {
		t.Fatalf("unexpected issue metadata: number=%d url=%q", issueNumber, issueURL)
	}
	_, err = db.Exec(`INSERT INTO task_pull_requests (task_id, pr_number, pr_url, pr_state) VALUES ('gh-task', 11, 'https://github.com/openvibely/openvibely/pull/11', 'open')`)
	if err == nil {
		t.Fatal("expected UNIQUE constraint failure for duplicate task_id in task_pull_requests")
	}
	var prRecordID string
	if err := db.QueryRow(`SELECT id FROM task_pull_requests WHERE task_id = 'gh-task'`).Scan(&prRecordID); err != nil {
		t.Fatalf("failed to query task pull request id: %v", err)
	}
	_, err = db.Exec(`INSERT INTO thread_inputs (id, scope, project_id, task_id, input_mode, input_status, content, queue_position) VALUES ('gh-feedback-input', 'task_thread', 'gh-proj', 'gh-task', 'queued', 'pending', 'Review feedback', 1)`)
	if err != nil {
		t.Fatalf("failed to insert thread input for feedback link: %v", err)
	}
	_, err = db.Exec(`INSERT INTO github_pr_feedback_forwarded (task_pull_request_id, task_id, repo_full_name, pr_number, feedback_kind, github_id, author_login, html_url, body, created_at, queued_thread_input_id) VALUES (?, 'gh-task', 'openvibely/openvibely', 10, 'issue_comment', '100', 'alice', 'https://github.com/openvibely/openvibely/pull/10#issuecomment-100', 'Looks good', '2026-07-09T00:00:00Z', 'gh-feedback-input')`, prRecordID)
	if err != nil {
		t.Fatalf("failed to insert forwarded github pr feedback: %v", err)
	}
	_, err = db.Exec(`INSERT INTO github_pr_feedback_forwarded (task_pull_request_id, task_id, repo_full_name, pr_number, feedback_kind, github_id, author_login, created_at) VALUES (?, 'gh-task', 'openvibely/openvibely', 10, 'issue_comment', '100', 'alice', '2026-07-09T00:00:00Z')`, prRecordID)
	if err == nil {
		t.Fatal("expected UNIQUE constraint failure for duplicate forwarded github pr feedback")
	}
}

func TestMigration082_NormalizesUnreleasedSkillCuratorNames(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 74); err != nil {
		t.Fatalf("failed to run migrations through 074: %v", err)
	}
	if err := applyUnreleasedLifecycleSchemaForTest(db); err != nil {
		t.Fatalf("failed to simulate unreleased lifecycle schema: %v", err)
	}
	for version := 75; version <= 81; version++ {
		if _, err := db.Exec(`INSERT INTO goose_db_version (version_id, is_applied) VALUES (?, 1)`, version); err != nil {
			t.Fatalf("failed to mark unreleased migration %d applied: %v", version, err)
		}
	}

	if _, err := db.Exec(`
		INSERT INTO agents (
			id, name, description, system_prompt, model, tools, tool_config,
			plugins, mcp_servers, skills, system_kind,
			key, scope, project_id, selectable_as_primary, enabled,
			permission_defaults_json, model_defaults_json,
			created_by, generated_status, absorbed_into, source_refs_json
		) VALUES (
			'sys_skill_curator_00000000000000000001', 'System: Agent Creator', '', '', 'inherit', '[]', '{}',
			'[]', '[]', '[]', 'agent_creator',
			'agent_creator', 'global', NULL, 0, 1,
			'{}', '{}', 'system', 'protected', NULL, '[]'
		)
	`); err != nil {
		t.Fatalf("failed to insert unreleased old Skill Curator agent: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO agent_lifecycle_hooks (
			id, agent_id, when_slot, skill_key, prompt_override, output_contract,
			blocking, enabled, permissions_json, run_policy_json, schedule_json
		) VALUES
			('hk_old_route', 'sys_skill_curator_00000000000000000001', 'route_task', 'route_task', '', 'selected_mode', 1, 1, '{}', '{}', NULL),
			('hk_old_maintain_agent_skill_library', 'sys_skill_curator_00000000000000000001', 'after_complete', 'maintain_agent_skill_library', '', 'learning_summary', 0, 1, '{}', '{}', NULL)
	`); err != nil {
		t.Fatalf("failed to insert old lifecycle hooks: %v", err)
	}

	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("failed to run consolidated migration 082: %v", err)
	}

	var key, systemKind, tools string
	if err := db.QueryRow(`SELECT key, system_kind, tools FROM agents WHERE id = 'sys_skill_curator_00000000000000000001'`).Scan(&key, &systemKind, &tools); err != nil {
		t.Fatalf("failed to load normalized agent: %v", err)
	}
	if key != "skill_curator" || systemKind != "skill_curator" {
		t.Fatalf("agent not normalized: key=%q system_kind=%q", key, systemKind)
	}
	if tools != `["skill_view","skills_list","agent_list","agent_view","skill_manage","skill_import","agent_skill_manage"]` {
		t.Fatalf("skill curator tools not normalized: %s", tools)
	}
	var routeCount int
	if err := db.QueryRow(`SELECT count(*) FROM agent_lifecycle_hooks WHERE id = 'hk_old_route'`).Scan(&routeCount); err != nil || routeCount != 0 {
		t.Fatalf("obsolete route remains: %d %v", routeCount, err)
	}
	var oldCount int
	if err := db.QueryRow(`
		SELECT COUNT(*)
		FROM agent_lifecycle_hooks h
		JOIN agents a ON a.id = h.agent_id
		WHERE a.key = 'agent_creator'
		   OR a.system_kind = 'agent_creator'
		   OR h.skill_key = 'maintain_agent_skill_library'
	`).Scan(&oldCount); err != nil {
		t.Fatalf("failed to count old identifiers: %v", err)
	}
	if oldCount != 0 {
		t.Fatalf("expected old Skill Curator identifiers to be removed, got %d", oldCount)
	}
}

func TestMigration082_SkipsWhenLocalDevDBAlreadyApplied082(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 74); err != nil {
		t.Fatalf("failed to run migrations through 074: %v", err)
	}
	if err := applyUnreleasedLifecycleSchemaForTest(db); err != nil {
		t.Fatalf("failed to simulate unreleased lifecycle schema: %v", err)
	}
	for version := 75; version <= 82; version++ {
		if _, err := db.Exec(`INSERT INTO goose_db_version (version_id, is_applied) VALUES (?, 1)`, version); err != nil {
			t.Fatalf("failed to mark unreleased migration %d applied: %v", version, err)
		}
	}

	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("expected local dev DB already at 082 to remain migratable: %v", err)
	}

	var maxVersion int
	if err := db.QueryRow(`SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1`).Scan(&maxVersion); err != nil {
		t.Fatalf("failed to read max goose version: %v", err)
	}
	if maxVersion != latestMigrationVersion {
		t.Fatalf("max goose version = %d, want %d", maxVersion, latestMigrationVersion)
	}
}

func TestMigration082_AppliesAfterPublic074(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 74); err != nil {
		t.Fatalf("failed to run migrations through 074: %v", err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("failed to run consolidated migration 082: %v", err)
	}

	for _, table := range []string{"agent_lifecycle_hooks", "lifecycle_executions", "agent_config_mutations", "lifecycle_execution_events"} {
		var name string
		if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name); err != nil {
			t.Fatalf("expected table %s after migration 082: %v", table, err)
		}
	}
	for _, column := range []string{"key", "scope", "permission_defaults_json", "model_defaults_json", "generated_status"} {
		if !testColumnExists(t, db, "agents", column) {
			t.Fatalf("expected agents.%s after migration 082", column)
		}
	}
	var routeCount int
	if err := db.QueryRow(`SELECT count(*) FROM agent_lifecycle_hooks WHERE agent_id = 'sys_skill_curator_00000000000000000001' AND when_slot = 'route_task'`).Scan(&routeCount); err != nil || routeCount != 0 {
		t.Fatalf("obsolete route remains: %d %v", routeCount, err)
	}

}

func applyUnreleasedLifecycleSchemaForTest(db *sql.DB) error {
	statements := []string{
		`ALTER TABLE agents ADD COLUMN key TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE agents ADD COLUMN scope TEXT NOT NULL DEFAULT 'global'`,
		`ALTER TABLE agents ADD COLUMN project_id TEXT NULL REFERENCES projects(id) ON DELETE SET NULL`,
		`ALTER TABLE agents ADD COLUMN selectable_as_primary INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE agents ADD COLUMN enabled INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE agents ADD COLUMN permission_defaults_json TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE agents ADD COLUMN model_defaults_json TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE agents ADD COLUMN created_by TEXT NOT NULL DEFAULT 'user'`,
		`ALTER TABLE agents ADD COLUMN generated_status TEXT NOT NULL DEFAULT 'user_edited'`,
		`ALTER TABLE agents ADD COLUMN absorbed_into TEXT NULL`,
		`ALTER TABLE agents ADD COLUMN source_refs_json TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE agents ADD COLUMN archived_at DATETIME NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_agents_key_unique ON agents(key) WHERE key <> ''`,
		`CREATE INDEX IF NOT EXISTS idx_agents_generated_status ON agents(generated_status)`,
		`CREATE INDEX IF NOT EXISTS idx_agents_scope_project ON agents(scope, project_id)`,
		`CREATE TABLE agent_lifecycle_hooks (
			id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
			agent_id TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
			when_slot TEXT NOT NULL CHECK (when_slot IN ('route_task','before_run','task_mode','after_complete','scheduled')),
			skill_key TEXT NOT NULL,
			prompt_override TEXT NOT NULL DEFAULT '',
			output_contract TEXT NOT NULL DEFAULT '' CHECK (output_contract IN ('','selected_mode','selected_skills','context_block','activity_summary','learning_summary','library_update_summary')),
			blocking INTEGER NOT NULL DEFAULT 0,
			enabled INTEGER NOT NULL DEFAULT 1,
			permissions_json TEXT NOT NULL DEFAULT '{}',
			run_policy_json TEXT NOT NULL DEFAULT '{}',
			schedule_json TEXT,
			created_at DATETIME NOT NULL DEFAULT (datetime('now')),
			updated_at DATETIME NOT NULL DEFAULT (datetime('now'))
		)`,
		`CREATE TABLE lifecycle_executions (
			id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
			task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
			task_run_id TEXT NOT NULL DEFAULT '',
			agent_id TEXT REFERENCES agents(id) ON DELETE SET NULL,
			when_slot TEXT NOT NULL CHECK (when_slot IN ('route_task','before_run','task_mode','after_complete','scheduled')),
			lifecycle_hook_id TEXT REFERENCES agent_lifecycle_hooks(id) ON DELETE SET NULL,
			parent_execution_id TEXT REFERENCES lifecycle_executions(id) ON DELETE SET NULL,
			skill_key TEXT NOT NULL DEFAULT '',
			output_contract TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','running','completed','failed','skipped')),
			input_json TEXT NOT NULL DEFAULT '{}',
			output_json TEXT NOT NULL DEFAULT '{}',
			error TEXT NOT NULL DEFAULT '',
			attempt_count INTEGER NOT NULL DEFAULT 0,
			priority INTEGER NOT NULL DEFAULT 0,
			next_retry_at DATETIME,
			idempotency_key TEXT NOT NULL DEFAULT '',
			started_at DATETIME NOT NULL DEFAULT (datetime('now')),
			completed_at DATETIME
		)`,
		`CREATE TABLE agent_config_mutations (
			id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
			lifecycle_execution_id TEXT REFERENCES lifecycle_executions(id) ON DELETE SET NULL,
			task_id TEXT REFERENCES tasks(id) ON DELETE SET NULL,
			task_run_id TEXT NOT NULL DEFAULT '',
			project_id TEXT NOT NULL DEFAULT '',
			actor_agent_id TEXT REFERENCES agents(id) ON DELETE SET NULL,
			target_type TEXT NOT NULL CHECK (target_type IN ('agent','skill','routing','hook','support_file')),
			target_key TEXT NOT NULL DEFAULT '',
			action TEXT NOT NULL,
			proposed_payload_json TEXT NOT NULL DEFAULT '{}',
			validation_status TEXT NOT NULL DEFAULT 'applied' CHECK (validation_status IN ('applied','blocked','no_op')),
			validation_errors_json TEXT NOT NULL DEFAULT '[]',
			changed_paths_json TEXT NOT NULL DEFAULT '[]',
			imported_config_changes_json TEXT NOT NULL DEFAULT '[]',
			evidence_refs_json TEXT NOT NULL DEFAULT '[]',
			idempotency_key TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT (datetime('now'))
		)`,
		`CREATE TABLE lifecycle_execution_events (
			id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
			lifecycle_execution_id TEXT NOT NULL REFERENCES lifecycle_executions(id) ON DELETE CASCADE,
			seq INTEGER NOT NULL,
			event_type TEXT NOT NULL,
			payload_json TEXT NOT NULL DEFAULT '{}',
			created_at DATETIME NOT NULL DEFAULT (datetime('now')),
			UNIQUE(lifecycle_execution_id, seq)
		)`,
	}
	for _, stmt := range statements {
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func testColumnExists(t *testing.T, db *sql.DB, table, column string) bool {
	t.Helper()
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		t.Fatalf("failed to inspect %s: %v", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var defaultValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			t.Fatalf("failed to scan %s column: %v", table, err)
		}
		if name == column {
			return true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("failed to iterate %s columns: %v", table, err)
	}
	return false
}

func TestMigration071_RebuildsAgentConfigsWithReferences(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	db := openMigrationTestDB(t, dbPath)

	if _, err := db.Exec("PRAGMA foreign_keys=ON"); err != nil {
		t.Fatalf("failed to enable foreign keys: %v", err)
	}

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 70); err != nil {
		t.Fatalf("failed to run migrations through 070: %v", err)
	}

	if _, err := db.Exec(`
		INSERT INTO agent_configs (id, name, provider, model, is_default, auth_method)
		VALUES ('agent-071', 'Agent 071', 'anthropic', 'claude-sonnet-4-5-20250929', 1, 'cli')
	`); err != nil {
		t.Fatalf("failed to insert agent config: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO projects (id, name, default_agent_config_id) VALUES ('project-071', 'Project 071', 'agent-071')`); err != nil {
		t.Fatalf("failed to insert project: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO tasks (id, project_id, title, category, status, agent_id)
		VALUES ('task-071', 'project-071', 'Task 071', 'active', 'pending', 'agent-071')
	`); err != nil {
		t.Fatalf("failed to insert task: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO executions (id, task_id, agent_config_id, status, started_at)
		VALUES ('execution-071', 'task-071', 'agent-071', 'running', datetime('now'))
	`); err != nil {
		t.Fatalf("failed to insert execution: %v", err)
	}

	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("failed to run migration 071 with existing references: %v", err)
	}

	if _, err := db.Exec(`UPDATE agent_configs SET reasoning_effort = 'max' WHERE id = 'agent-071'`); err != nil {
		t.Fatalf("expected migration 071 to allow reasoning_effort=max: %v", err)
	}

	var agentID, projectDefaultID, executionAgentID string
	if err := db.QueryRow(`SELECT agent_id FROM tasks WHERE id = 'task-071'`).Scan(&agentID); err != nil {
		t.Fatalf("failed to read task agent reference: %v", err)
	}
	if err := db.QueryRow(`SELECT default_agent_config_id FROM projects WHERE id = 'project-071'`).Scan(&projectDefaultID); err != nil {
		t.Fatalf("failed to read project default agent reference: %v", err)
	}
	if err := db.QueryRow(`SELECT agent_config_id FROM executions WHERE id = 'execution-071'`).Scan(&executionAgentID); err != nil {
		t.Fatalf("failed to read execution agent reference: %v", err)
	}
	for name, got := range map[string]string{
		"task agent":             agentID,
		"project default agent":  projectDefaultID,
		"execution agent config": executionAgentID,
	} {
		if got != "agent-071" {
			t.Fatalf("%s reference = %q, want agent-071", name, got)
		}
	}
}

func TestMigration091_BackfillsHistoricalLLMUsageFromExecutions(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 86); err != nil {
		t.Fatalf("failed to run migrations through 086: %v", err)
	}

	if _, err := db.Exec(`INSERT INTO agent_configs (id, name, provider, model, auth_method, api_key) VALUES ('agent-091', 'OpenAI API', 'openai', 'gpt-test', 'api_key', 'key')`); err != nil {
		t.Fatalf("failed to insert agent config: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO projects (id, name) VALUES ('project-091', 'Usage Project')`); err != nil {
		t.Fatalf("failed to insert project: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO tasks (id, project_id, title, category, status) VALUES ('task-091', 'project-091', 'Task 091', 'active', 'completed')`); err != nil {
		t.Fatalf("failed to insert task: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO executions (id, task_id, agent_config_id, status, tokens_used, duration_ms, started_at, completed_at) VALUES ('execution-091', 'task-091', 'agent-091', 'completed', 123, 456, datetime('now'), datetime('now'))`); err != nil {
		t.Fatalf("failed to insert execution: %v", err)
	}

	if err := goose.UpTo(db, ".", 218); err != nil {
		t.Fatalf("failed to run migration 091: %v", err)
	}

	assertUsageTrackingSchema091(t, db)
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("upgrade after checking historical usage schema: %v", err)
	}

	var provider, projectID, executionID, operation string
	var totalTokens, inputTokens, outputTokens int
	if err := db.QueryRow(`SELECT provider, project_id, execution_id, operation, total_tokens, input_tokens, output_tokens FROM llm_usage_events WHERE execution_id = 'execution-091'`).Scan(&provider, &projectID, &executionID, &operation, &totalTokens, &inputTokens, &outputTokens); err != nil {
		t.Fatalf("failed to read backfilled usage: %v", err)
	}
	if provider != "openai" || projectID != "project-091" || executionID != "execution-091" || operation != "task" || totalTokens != 123 || inputTokens != 0 || outputTokens != 0 {
		t.Fatalf("unexpected backfilled usage provider=%s project=%s exec=%s op=%s total=%d input=%d output=%d", provider, projectID, executionID, operation, totalTokens, inputTokens, outputTokens)
	}
}

func TestMigration091_LocalDevAlreadyAppliedUsageChainStillMigrates(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 86); err != nil {
		t.Fatalf("failed to run migrations through 086: %v", err)
	}
	if err := applyPreviouslyUnreleasedUsageSchemaForTest(db); err != nil {
		t.Fatalf("failed to simulate old usage migration chain: %v", err)
	}
	for version := 87; version <= 90; version++ {
		if _, err := db.Exec(`INSERT INTO goose_db_version (version_id, is_applied) VALUES (?, 1)`, version); err != nil {
			t.Fatalf("failed to mark old unreleased migration %d applied: %v", version, err)
		}
	}

	if _, err := db.Exec(`INSERT INTO agent_configs (id, name, provider, model, auth_method, api_key) VALUES ('agent-old-091', 'OpenAI API', 'openai', 'gpt-test', 'api_key', 'key')`); err != nil {
		t.Fatalf("failed to insert agent config: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO projects (id, name) VALUES ('project-old-091', 'Usage Project')`); err != nil {
		t.Fatalf("failed to insert project: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO tasks (id, project_id, title, category, status) VALUES ('task-old-091', 'project-old-091', 'Task 091', 'active', 'completed')`); err != nil {
		t.Fatalf("failed to insert task: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO executions (id, task_id, agent_config_id, status, tokens_used, duration_ms, started_at, completed_at) VALUES ('execution-old-091', 'task-old-091', 'agent-old-091', 'completed', 321, 654, datetime('now'), datetime('now'))`); err != nil {
		t.Fatalf("failed to insert execution: %v", err)
	}

	if err := goose.UpTo(db, ".", 218); err != nil {
		t.Fatalf("failed to run consolidated migration 091 from old usage chain: %v", err)
	}

	assertUsageTrackingSchema091(t, db)
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("upgrade after checking historical usage schema: %v", err)
	}
	if testColumnExists(t, db, "llm_usage_events", "request_status") {
		t.Fatal("expected request_status to be normalized away")
	}

	var totalTokens int
	if err := db.QueryRow(`SELECT total_tokens FROM llm_usage_events WHERE execution_id = 'execution-old-091'`).Scan(&totalTokens); err != nil {
		t.Fatalf("failed to read backfilled usage: %v", err)
	}
	if totalTokens != 321 {
		t.Fatalf("backfilled total tokens = %d, want 321", totalTokens)
	}

	var maxVersion int
	if err := db.QueryRow(`SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1`).Scan(&maxVersion); err != nil {
		t.Fatalf("failed to read max goose version: %v", err)
	}
	if maxVersion != latestMigrationVersion {
		t.Fatalf("max goose version = %d, want %d", maxVersion, latestMigrationVersion)
	}
}

func TestMigration095_AllowsCreatedSkillAnalyticsEvents(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "skill-analytics-created.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("failed to run migrations: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO skill_analytics_events (skill_scope, skill_handle, event_type, source, surface) VALUES ('global', 'created_skill', 'created', 'manual', 'task_thread')`); err != nil {
		t.Fatalf("created skill analytics event rejected: %v", err)
	}
}

func TestMigration193BackfillsSafeOAuthDisplayNameWithoutInferringPrincipal(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "oauth-provider-identity.db"))
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 192); err != nil {
		t.Fatalf("migrate to 192: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO oauth_connections (id, provider, name, oauth_access_token, oauth_refresh_token, oauth_revision)
		VALUES ('connection', 'anthropic', 'Legacy model name', 'access', 'refresh', 3);
		INSERT INTO agent_configs (id, name, provider, model, auth_method, oauth_connection_id)
		VALUES ('model', 'Model', 'anthropic', 'claude-test', 'oauth', 'connection');
		INSERT INTO account_usage_snapshots (id, provider, agent_config_id, oauth_connection_id, oauth_config_revision, account_display_name, account_detail, raw_json)
		VALUES ('current', 'anthropic', 'model', 'connection', 3, 'Provider Account', 'private@example.com', '{"account_id":"private"}'),
		       ('stale', 'anthropic', 'model', 'connection', 2, 'Stale Account', 'stale@example.com', '{}');`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 193); err != nil {
		t.Fatalf("migrate to 193: %v", err)
	}
	var displayName, principalHash string
	if err := db.QueryRow(`SELECT oauth_provider_display_name, oauth_principal_hash FROM oauth_connections WHERE id = 'connection'`).Scan(&displayName, &principalHash); err != nil {
		t.Fatal(err)
	}
	if displayName != "Provider Account" || principalHash != "" {
		t.Fatalf("provider identity = display %q principal %q, want current safe name and no inferred principal", displayName, principalHash)
	}
	if err := goose.DownTo(db, ".", 192); err != nil {
		t.Fatalf("rollback to 192: %v", err)
	}
	if testColumnExists(t, db, "oauth_connections", "oauth_provider_display_name") || testColumnExists(t, db, "oauth_connections", "oauth_principal_hash") {
		t.Fatal("migration 193 rollback retained provider identity columns")
	}
}

func TestMigration194RequiresFreshVerificationForExistingOAuthPrincipals(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "oauth-principal-verification.db"))
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 193); err != nil {
		t.Fatalf("migrate to 193: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO oauth_connections (id, provider, name, oauth_access_token, oauth_refresh_token, oauth_principal_hash)
		VALUES ('openai-legacy', 'openai', 'Legacy OpenAI', 'access', 'refresh', 'unverified-hash'),
		       ('anthropic-legacy', 'anthropic', 'Legacy Anthropic', 'access', 'refresh', 'unverified-hash')`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 194); err != nil {
		t.Fatalf("migrate to 194: %v", err)
	}
	for _, id := range []string{"openai-legacy", "anthropic-legacy"} {
		var verified bool
		if err := db.QueryRow(`SELECT oauth_principal_verified FROM oauth_connections WHERE id = ?`, id).Scan(&verified); err != nil {
			t.Fatal(err)
		}
		if verified {
			t.Fatalf("legacy principal %q was trusted without fresh verification", id)
		}
	}
	if err := goose.DownTo(db, ".", 193); err != nil {
		t.Fatalf("rollback to 193: %v", err)
	}
	if testColumnExists(t, db, "oauth_connections", "oauth_principal_verified") {
		t.Fatal("migration 194 rollback retained principal verification column")
	}
}

func TestMigration187CreatesSeparateOAuthConnectionsForExistingModels(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "shared-oauth-connections.db"))
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 186); err != nil {
		t.Fatalf("migrate to 186: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO agent_configs (id, name, provider, model, auth_method, oauth_access_token, oauth_refresh_token, oauth_expires_at, oauth_account_id, oauth_needs_reauth, oauth_config_revision)
		VALUES
			('openai-one', 'OpenAI One', 'openai', 'gpt-test', 'oauth', 'access-one', 'refresh-one', 111, 'shared-account', 0, 4),
				('openai-two', 'OpenAI Two', 'openai', 'gpt-test', 'oauth', 'access-two', 'refresh-two', 222, 'shared-account', 1, 7),
				('anthropic-one', 'Anthropic One', 'anthropic', 'claude-test', 'oauth', 'access-three', 'refresh-three', 333, 'shared-org', 0, 9);
			INSERT INTO account_usage_snapshots (id, provider, account_id, agent_config_id, oauth_config_revision, raw_json)
			VALUES ('openai-one-snapshot', 'openai', 'shared-account', 'openai-one', 4, '{}');	`); err != nil {
		t.Fatalf("seed OAuth configs: %v", err)
	}
	if err := goose.UpTo(db, ".", 187); err != nil {
		t.Fatalf("migrate to 187: %v", err)
	}
	rows, err := db.Query(`
		SELECT a.id, a.oauth_connection_id, c.provider, c.oauth_access_token,
		       c.oauth_refresh_token, c.oauth_expires_at, c.oauth_account_id,
		       c.oauth_needs_reauth, c.oauth_revision
		FROM agent_configs a JOIN oauth_connections c ON c.id = a.oauth_connection_id
		WHERE a.id IN ('openai-one', 'openai-two', 'anthropic-one') ORDER BY a.id`)
	if err != nil {
		t.Fatalf("query migrated OAuth connections: %v", err)
	}
	defer rows.Close()
	seen := map[string]string{}
	for rows.Next() {
		var id, connectionID, provider, access, refresh, account string
		var expires, revision int64
		var needsReauth bool
		if err := rows.Scan(&id, &connectionID, &provider, &access, &refresh, &expires, &account, &needsReauth, &revision); err != nil {
			t.Fatalf("scan migrated OAuth connection: %v", err)
		}
		if connectionID != id {
			t.Fatalf("model %s connection = %q, want private connection %q", id, connectionID, id)
		}
		seen[id] = access
	}
	if len(seen) != 3 || seen["openai-one"] != "access-one" || seen["openai-two"] != "access-two" || seen["anthropic-one"] != "access-three" {
		t.Fatalf("migrated connections = %+v", seen)
	}
	var duplicateCredentials int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM agent_configs
		WHERE id IN ('openai-one', 'openai-two', 'anthropic-one')
		  AND (oauth_access_token != '' OR oauth_refresh_token != '' OR oauth_expires_at != 0 OR oauth_account_id != '' OR oauth_needs_reauth != 0)`).Scan(&duplicateCredentials); err != nil {
		t.Fatalf("query legacy OAuth fields: %v", err)
	}
	if duplicateCredentials != 0 {
		t.Fatalf("%d migrated model rows retained duplicate OAuth state", duplicateCredentials)
	}
	var snapshotConnectionID string
	if err := db.QueryRow(`SELECT oauth_connection_id FROM account_usage_snapshots WHERE id = 'openai-one-snapshot'`).Scan(&snapshotConnectionID); err != nil {
		t.Fatalf("query migrated snapshot connection: %v", err)
	}
	if snapshotConnectionID != "openai-one" {
		t.Fatalf("migrated snapshot connection = %q, want %q", snapshotConnectionID, "openai-one")
	}
}

func TestMigration187ConsolidatesExactRotatingCredentialsWithoutMergingAccountIdentity(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "shared-rotating-oauth-connections.db"))
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 186); err != nil {
		t.Fatalf("migrate to 186: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO agent_configs (id, name, provider, model, auth_method, oauth_access_token, oauth_refresh_token, oauth_expires_at, oauth_account_id, oauth_config_revision)
		VALUES
			('openai-shared-one', 'OpenAI Shared One', 'openai', 'gpt-one', 'oauth', 'openai-access', 'openai-shared-refresh', 222, 'openai-account', 7),
			('openai-shared-two', 'OpenAI Shared Two', 'openai', 'gpt-two', 'oauth', 'openai-access', 'openai-shared-refresh', 111, 'openai-account', 4),
			('openai-separate', 'OpenAI Separate', 'openai', 'gpt-three', 'oauth', 'openai-other-access', 'openai-other-refresh', 333, 'openai-account', 9),
			('anthropic-shared-one', 'Anthropic Shared One', 'anthropic', 'claude-one', 'oauth', 'anthropic-access', 'anthropic-shared-refresh', 555, 'anthropic-account', 13),
			('anthropic-shared-two', 'Anthropic Shared Two', 'anthropic', 'claude-two', 'oauth', 'anthropic-access', 'anthropic-shared-refresh', 444, 'anthropic-account', 11),
			('anthropic-separate', 'Anthropic Separate', 'anthropic', 'claude-three', 'oauth', 'anthropic-other-access', 'anthropic-other-refresh', 666, 'anthropic-account', 15);
		INSERT INTO account_usage_snapshots (id, provider, account_id, agent_config_id, oauth_config_revision, raw_json)
		VALUES
			('openai-current', 'openai', 'openai-account', 'openai-shared-two', 4, '{}'),
			('openai-stale', 'openai', 'openai-account', 'openai-shared-two', 7, '{}'),
			('anthropic-current', 'anthropic', 'anthropic-account', 'anthropic-shared-two', 11, '{}'),
			('anthropic-stale', 'anthropic', 'anthropic-account', 'anthropic-shared-two', 13, '{}');
	`); err != nil {
		t.Fatalf("seed duplicate rotating OAuth credentials: %v", err)
	}
	if err := goose.UpTo(db, ".", 187); err != nil {
		t.Fatalf("migrate to 187: %v", err)
	}

	for _, provider := range []string{"openai", "anthropic"} {
		var firstConnection, secondConnection, separateConnection string
		if err := db.QueryRow(`SELECT oauth_connection_id FROM agent_configs WHERE id = ?`, provider+"-shared-one").Scan(&firstConnection); err != nil {
			t.Fatalf("query %s first shared connection: %v", provider, err)
		}
		if err := db.QueryRow(`SELECT oauth_connection_id FROM agent_configs WHERE id = ?`, provider+"-shared-two").Scan(&secondConnection); err != nil {
			t.Fatalf("query %s second shared connection: %v", provider, err)
		}
		if err := db.QueryRow(`SELECT oauth_connection_id FROM agent_configs WHERE id = ?`, provider+"-separate").Scan(&separateConnection); err != nil {
			t.Fatalf("query %s separate connection: %v", provider, err)
		}
		if firstConnection != secondConnection {
			t.Fatalf("%s exact rotating credentials were split across %q and %q", provider, firstConnection, secondConnection)
		}
		if separateConnection == firstConnection {
			t.Fatalf("%s distinct refresh tokens were merged from account identity", provider)
		}

		wantCurrentRevision := int64(7)
		if provider == "anthropic" {
			wantCurrentRevision = 13
		}
		var currentConnection string
		var currentRevision int64
		if err := db.QueryRow(`SELECT oauth_connection_id, oauth_config_revision FROM account_usage_snapshots WHERE id = ?`, provider+"-current").Scan(&currentConnection, &currentRevision); err != nil {
			t.Fatalf("query %s current snapshot: %v", provider, err)
		}
		if currentConnection != firstConnection || currentRevision != wantCurrentRevision {
			t.Fatalf("%s current snapshot = connection %q revision %d, want %q/%d", provider, currentConnection, currentRevision, firstConnection, wantCurrentRevision)
		}
		var staleConnection string
		var staleRevision int64
		if err := db.QueryRow(`SELECT oauth_connection_id, oauth_config_revision FROM account_usage_snapshots WHERE id = ?`, provider+"-stale").Scan(&staleConnection, &staleRevision); err != nil {
			t.Fatalf("query %s stale snapshot: %v", provider, err)
		}
		if staleConnection != firstConnection || staleRevision != -1 {
			t.Fatalf("%s stale snapshot = connection %q revision %d, want %q/-1", provider, staleConnection, staleRevision, firstConnection)
		}
	}

	var connectionCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM oauth_connections`).Scan(&connectionCount); err != nil {
		t.Fatalf("count migrated OAuth connections: %v", err)
	}
	if connectionCount != 4 {
		t.Fatalf("migrated OAuth connections = %d, want 4 credential owners", connectionCount)
	}
}

func TestMigration190RepairsPreviouslySplitRotatingCredentials(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "repair-split-rotating-oauth-connections.db"))
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 189); err != nil {
		t.Fatalf("migrate to 189: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO oauth_connections (id, provider, name, oauth_access_token, oauth_refresh_token, oauth_expires_at, oauth_account_id, oauth_needs_reauth, oauth_revision)
		VALUES
			('openai-old', 'openai', 'OpenAI Old', 'openai-old-access', 'openai-shared-refresh', 100, 'openai-account', 1, 4),
			('openai-healthy', 'openai', 'OpenAI Healthy', 'openai-healthy-access', 'openai-shared-refresh', 200, 'openai-account', 0, 7),
			('openai-separate', 'openai', 'OpenAI Separate', 'openai-other-access', 'openai-other-refresh', 300, 'openai-account', 0, 9),
			('anthropic-old', 'anthropic', 'Anthropic Old', 'anthropic-old-access', 'anthropic-shared-refresh', 400, 'anthropic-account', 1, 11),
			('anthropic-healthy', 'anthropic', 'Anthropic Healthy', 'anthropic-healthy-access', 'anthropic-shared-refresh', 500, 'anthropic-account', 0, 13),
			('anthropic-separate', 'anthropic', 'Anthropic Separate', 'anthropic-other-access', 'anthropic-other-refresh', 600, 'anthropic-account', 0, 15);
		INSERT INTO agent_configs (id, name, provider, model, auth_method, oauth_connection_id)
		VALUES
			('openai-model-old', 'OpenAI Model Old', 'openai', 'gpt-one', 'oauth', 'openai-old'),
			('openai-model-healthy', 'OpenAI Model Healthy', 'openai', 'gpt-two', 'oauth', 'openai-healthy'),
			('openai-model-separate', 'OpenAI Model Separate', 'openai', 'gpt-three', 'oauth', 'openai-separate'),
			('anthropic-model-old', 'Anthropic Model Old', 'anthropic', 'claude-one', 'oauth', 'anthropic-old'),
			('anthropic-model-healthy', 'Anthropic Model Healthy', 'anthropic', 'claude-two', 'oauth', 'anthropic-healthy'),
			('anthropic-model-separate', 'Anthropic Model Separate', 'anthropic', 'claude-three', 'oauth', 'anthropic-separate');
		INSERT INTO account_usage_snapshots (id, provider, account_id, agent_config_id, oauth_connection_id, oauth_config_revision, raw_json)
		VALUES
			('openai-current', 'openai', 'openai-account', 'openai-model-old', 'openai-old', 4, '{}'),
			('openai-stale', 'openai', 'openai-account', 'openai-model-old', 'openai-old', 7, '{}'),
			('anthropic-current', 'anthropic', 'anthropic-account', 'anthropic-model-old', 'anthropic-old', 11, '{}'),
			('anthropic-stale', 'anthropic', 'anthropic-account', 'anthropic-model-old', 'anthropic-old', 13, '{}');
	`); err != nil {
		t.Fatalf("seed previously split OAuth connections: %v", err)
	}
	if err := goose.UpTo(db, ".", 190); err != nil {
		t.Fatalf("migrate to 190: %v", err)
	}

	for _, provider := range []string{"openai", "anthropic"} {
		var oldModelConnection, healthyModelConnection, separateModelConnection string
		if err := db.QueryRow(`SELECT oauth_connection_id FROM agent_configs WHERE id = ?`, provider+"-model-old").Scan(&oldModelConnection); err != nil {
			t.Fatalf("query %s repaired old model: %v", provider, err)
		}
		if err := db.QueryRow(`SELECT oauth_connection_id FROM agent_configs WHERE id = ?`, provider+"-model-healthy").Scan(&healthyModelConnection); err != nil {
			t.Fatalf("query %s healthy model: %v", provider, err)
		}
		if err := db.QueryRow(`SELECT oauth_connection_id FROM agent_configs WHERE id = ?`, provider+"-model-separate").Scan(&separateModelConnection); err != nil {
			t.Fatalf("query %s separate model: %v", provider, err)
		}
		wantCanonical := provider + "-healthy"
		if oldModelConnection != wantCanonical || healthyModelConnection != wantCanonical {
			t.Fatalf("%s repaired connections = %q, %q, want %q", provider, oldModelConnection, healthyModelConnection, wantCanonical)
		}
		if separateModelConnection == wantCanonical {
			t.Fatalf("%s distinct refresh token was merged from account identity", provider)
		}

		var currentConnection string
		var currentRevision int64
		if err := db.QueryRow(`SELECT oauth_connection_id, oauth_config_revision FROM account_usage_snapshots WHERE id = ?`, provider+"-current").Scan(&currentConnection, &currentRevision); err != nil {
			t.Fatalf("query %s current snapshot: %v", provider, err)
		}
		wantRevision := int64(7)
		if provider == "anthropic" {
			wantRevision = 13
		}
		if currentConnection != wantCanonical || currentRevision != wantRevision {
			t.Fatalf("%s current snapshot = connection %q revision %d, want %q/%d", provider, currentConnection, currentRevision, wantCanonical, wantRevision)
		}
		var staleConnection string
		var staleRevision int64
		if err := db.QueryRow(`SELECT oauth_connection_id, oauth_config_revision FROM account_usage_snapshots WHERE id = ?`, provider+"-stale").Scan(&staleConnection, &staleRevision); err != nil {
			t.Fatalf("query %s stale snapshot: %v", provider, err)
		}
		wantStaleRevision := int64(-1)
		if staleConnection != wantCanonical || staleRevision != wantStaleRevision {
			t.Fatalf("%s stale snapshot = connection %q revision %d, want %q/%d", provider, staleConnection, staleRevision, wantCanonical, wantStaleRevision)
		}
	}

	if err := goose.DownTo(db, ".", 189); err != nil {
		t.Fatalf("roll back migration 190: %v", err)
	}
	if err := goose.UpTo(db, ".", 190); err != nil {
		t.Fatalf("reapply migration 190: %v", err)
	}
	for _, provider := range []string{"openai", "anthropic"} {
		var firstConnection, secondConnection string
		if err := db.QueryRow(`SELECT oauth_connection_id FROM agent_configs WHERE id = ?`, provider+"-model-old").Scan(&firstConnection); err != nil {
			t.Fatalf("query %s old model after re-upgrade: %v", provider, err)
		}
		if err := db.QueryRow(`SELECT oauth_connection_id FROM agent_configs WHERE id = ?`, provider+"-model-healthy").Scan(&secondConnection); err != nil {
			t.Fatalf("query %s healthy model after re-upgrade: %v", provider, err)
		}
		if firstConnection != secondConnection || firstConnection != provider+"-healthy" {
			t.Fatalf("%s rollback/re-upgrade recreated split credentials: %q, %q", provider, firstConnection, secondConnection)
		}
	}
}

func TestMigration187RollbackRestoresSharedOAuthConnectionState(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "shared-oauth-connections-rollback.db"))
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 186); err != nil {
		t.Fatalf("migrate to 186: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO agent_configs (id, name, provider, model, auth_method, oauth_access_token, oauth_refresh_token, oauth_expires_at, oauth_account_id, oauth_needs_reauth, oauth_config_revision)
		VALUES
			('rollback-one', 'Rollback One', 'openai', 'gpt-one', 'oauth', 'old-one', 'old-refresh-one', 111, 'old-account-one', 0, 2),
			('rollback-two', 'Rollback Two', 'openai', 'gpt-two', 'oauth', 'old-two', 'old-refresh-two', 222, 'old-account-two', 0, 3),
			('rollback-three', 'Rollback Three', 'openai', 'gpt-three', 'oauth', 'old-four', 'old-refresh-four', 444, 'old-account-four', 0, 5),
			('rollback-anthropic', 'Rollback Anthropic', 'anthropic', 'claude', 'oauth', 'old-three', 'old-refresh-three', 333, 'old-account-three', 0, 4);`); err != nil {
		t.Fatalf("seed pre-187 OAuth configs: %v", err)
	}
	if err := goose.UpTo(db, ".", 187); err != nil {
		t.Fatalf("migrate to 187: %v", err)
	}
	if _, err := db.Exec(`
		UPDATE agent_configs SET oauth_connection_id = 'rollback-one' WHERE id = 'rollback-two';
		UPDATE agent_configs SET oauth_connection_id = 'rollback-three' WHERE id = 'rollback-one';
		UPDATE oauth_connections
		SET oauth_access_token = 'shared-access', oauth_refresh_token = 'shared-refresh', oauth_expires_at = 999,
			oauth_account_id = '', oauth_needs_reauth = 1, oauth_revision = 12
		WHERE id = 'rollback-one';
		UPDATE oauth_connections
		SET oauth_access_token = 'moved-access', oauth_refresh_token = 'moved-refresh', oauth_expires_at = 555,
			oauth_account_id = '', oauth_needs_reauth = 0, oauth_revision = 12
		WHERE id = 'rollback-three';
		UPDATE oauth_connections
		SET oauth_access_token = 'anthropic-access', oauth_refresh_token = 'anthropic-refresh', oauth_expires_at = 777,
			oauth_account_id = 'anthropic-account', oauth_needs_reauth = 0, oauth_revision = 8
		WHERE id = 'rollback-anthropic';
		INSERT INTO account_usage_snapshots (id, provider, account_id, agent_config_id, oauth_connection_id, oauth_config_revision, raw_json)
		VALUES
			('moved-origin-snapshot', 'openai', 'rollback-one', 'rollback-one', 'rollback-one', 12, '{}'),
			('orphaned-connection-snapshot', 'openai', 'rollback-two', 'rollback-two', 'rollback-two', 3, '{}');`); err != nil {
		t.Fatalf("prepare shared connection state: %v", err)
	}
	if err := goose.DownTo(db, ".", 186); err != nil {
		t.Fatalf("roll back migration 187: %v", err)
	}

	rows, err := db.Query(`
		SELECT id, oauth_access_token, oauth_refresh_token, oauth_expires_at, oauth_account_id, oauth_needs_reauth, oauth_config_revision
		FROM agent_configs WHERE id IN ('rollback-one', 'rollback-two', 'rollback-three', 'rollback-anthropic') ORDER BY id`)
	if err != nil {
		t.Fatalf("query rolled-back OAuth state: %v", err)
	}
	defer rows.Close()
	seen := map[string]string{}
	for rows.Next() {
		var id, access, refresh, account string
		var expires, revision int64
		var needsReauth bool
		if err := rows.Scan(&id, &access, &refresh, &expires, &account, &needsReauth, &revision); err != nil {
			t.Fatalf("scan rolled-back OAuth state: %v", err)
		}
		seen[id] = fmt.Sprintf("%s|%s|%d|%s|%t|%d", access, refresh, expires, account, needsReauth, revision)
	}
	shared := "shared-access|shared-refresh|999||true|12"
	if seen["rollback-two"] != shared {
		t.Fatalf("shared OpenAI state not restored to remaining model: %+v", seen)
	}
	moved := "moved-access|moved-refresh|555||false|12"
	if seen["rollback-one"] != moved || seen["rollback-three"] != moved {
		t.Fatalf("moved OpenAI state not restored to both linked models: %+v", seen)
	}
	if seen["rollback-anthropic"] != "anthropic-access|anthropic-refresh|777|anthropic-account|false|8" {
		t.Fatalf("Anthropic state not restored: %+v", seen)
	}
	var reboundOwner string
	var reboundAccount sql.NullString
	var reboundRevision int64
	if err := db.QueryRow(`SELECT agent_config_id, account_id, oauth_config_revision FROM account_usage_snapshots WHERE id = 'moved-origin-snapshot'`).Scan(&reboundOwner, &reboundAccount, &reboundRevision); err != nil {
		t.Fatalf("query rebound snapshot: %v", err)
	}
	if reboundOwner != "rollback-two" || reboundAccount.Valid || reboundRevision != 12 {
		t.Fatalf("moved-origin snapshot rollback = owner %q account %+v revision %d, want rollback-two/null/12", reboundOwner, reboundAccount, reboundRevision)
	}
	var orphanOwner sql.NullString
	var orphanRevision int64
	if err := db.QueryRow(`SELECT agent_config_id, oauth_config_revision FROM account_usage_snapshots WHERE id = 'orphaned-connection-snapshot'`).Scan(&orphanOwner, &orphanRevision); err != nil {
		t.Fatalf("query orphaned snapshot: %v", err)
	}
	if orphanOwner.Valid || orphanRevision != -1 {
		t.Fatalf("orphaned snapshot rollback = owner %+v revision %d, want null/-1", orphanOwner, orphanRevision)
	}
	if testColumnExists(t, db, "agent_configs", "oauth_connection_id") {
		t.Fatal("agent_configs.oauth_connection_id remained after rollback")
	}
	var connectionTableCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'oauth_connections'`).Scan(&connectionTableCount); err != nil {
		t.Fatalf("check rolled-back OAuth connection table: %v", err)
	}
	if connectionTableCount != 0 {
		t.Fatal("oauth_connections remained after rollback")
	}

	if err := goose.UpTo(db, ".", 187); err != nil {
		t.Fatalf("re-upgrade migration 187 after rollback: %v", err)
	}
	var reboundConnectionID string
	if err := db.QueryRow(`SELECT oauth_connection_id FROM account_usage_snapshots WHERE id = 'moved-origin-snapshot'`).Scan(&reboundConnectionID); err != nil {
		t.Fatalf("query re-upgraded rebound snapshot: %v", err)
	}
	if reboundConnectionID != "rollback-two" {
		t.Fatalf("re-upgraded rebound snapshot connection = %q, want rollback-two", reboundConnectionID)
	}
	var orphanConnectionID sql.NullString
	if err := db.QueryRow(`SELECT oauth_connection_id FROM account_usage_snapshots WHERE id = 'orphaned-connection-snapshot'`).Scan(&orphanConnectionID); err != nil {
		t.Fatalf("query re-upgraded orphan snapshot: %v", err)
	}
	if orphanConnectionID.Valid {
		t.Fatalf("re-upgraded orphan snapshot connection = %+v, want null", orphanConnectionID)
	}
}

func TestMigration186MarksExistingAccountSnapshotsAsUnbound(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "account-snapshot-revision.db"))
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 185); err != nil {
		t.Fatalf("migrate to 185: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO agent_configs (id, name, provider, model, auth_method)
		VALUES ('oauth-generation-config', 'OAuth generation', 'openai', 'gpt-test', 'oauth');
		INSERT INTO account_usage_snapshots (id, provider, account_id, agent_config_id, raw_json)
		VALUES ('legacy-oauth-snapshot', 'openai', 'principal-a', 'oauth-generation-config', '{}');
	`); err != nil {
		t.Fatalf("seed pre-186 snapshot: %v", err)
	}
	if err := goose.UpTo(db, ".", 186); err != nil {
		t.Fatalf("migrate to 186: %v", err)
	}
	var revision int64
	if err := db.QueryRow(`SELECT oauth_config_revision FROM account_usage_snapshots WHERE id = 'legacy-oauth-snapshot'`).Scan(&revision); err != nil {
		t.Fatalf("read migrated snapshot revision: %v", err)
	}
	if revision != -1 {
		t.Fatalf("legacy snapshot revision = %d, want -1", revision)
	}
}

func assertUsageTrackingSchema091(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, table := range []string{"llm_usage_events", "account_usage_snapshots", "account_usage_extra_limits"} {
		var tableName string
		if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&tableName); err != nil {
			t.Fatalf("%s table missing: %v", table, err)
		}
	}
	for _, column := range []string{"status", "input_tokens", "output_tokens", "cached_input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens", "reasoning_output_tokens", "total_tokens", "cost_usd", "latency_ms", "raw_usage_json", "occurred_at"} {
		if !testColumnExists(t, db, "llm_usage_events", column) {
			t.Fatalf("expected llm_usage_events.%s column", column)
		}
	}
	for _, column := range []string{"account_display_name", "account_detail", "billing_label", "subscription_status", "extra_usage_label", "extra_usage_monthly_limit_usd", "extra_usage_used_usd"} {
		if !testColumnExists(t, db, "account_usage_snapshots", column) {
			t.Fatalf("expected account_usage_snapshots.%s column", column)
		}
	}
	for _, column := range []string{"snapshot_id", "provider", "account_id", "agent_config_id", "limit_key", "label", "used_percent", "window_minutes", "reset_at", "raw_json"} {
		if !testColumnExists(t, db, "account_usage_extra_limits", column) {
			t.Fatalf("expected account_usage_extra_limits.%s column", column)
		}
	}

	if _, err := db.Exec(`
		INSERT INTO agent_configs (id, name, provider, model, auth_method) VALUES ('agent-schema-091', 'Anthropic', 'anthropic', 'claude-test', 'oauth');
		INSERT INTO account_usage_snapshots (id, provider, account_id, agent_config_id, plan_type, account_display_name, account_detail, billing_label, subscription_status, extra_usage_label, extra_usage_monthly_limit_usd, extra_usage_used_usd, raw_json)
		VALUES ('snapshot-schema-091', 'anthropic', 'organization:org-091', 'agent-schema-091', 'Claude Max (20x)', 'James', 'james@example.com', 'Subscription billing', 'Active', 'Usage credits enabled', 200.0, 0.0, '{}');
		INSERT INTO account_usage_extra_limits (id, snapshot_id, provider, account_id, agent_config_id, limit_key, label, used_percent, raw_json)
		VALUES ('limit-schema-091', 'snapshot-schema-091', 'anthropic', 'organization:org-091', 'agent-schema-091', 'claude-test', 'Claude limit', 12.5, '{}');
	`); err != nil && !strings.Contains(err.Error(), "UNIQUE constraint failed") {
		t.Fatalf("failed to insert usage schema rows: %v", err)
	}
}

func applyPreviouslyUnreleasedUsageSchemaForTest(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE llm_usage_events (
			id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
			provider TEXT NOT NULL,
			account_id TEXT,
			project_id TEXT,
			task_id TEXT,
			execution_id TEXT,
			chat_thread_id TEXT,
			turn_id TEXT,
			agent_config_id TEXT,
			model TEXT NOT NULL DEFAULT '',
			operation TEXT NOT NULL DEFAULT '',
			request_status TEXT NOT NULL DEFAULT '',
			error_message TEXT NOT NULL DEFAULT '',
			stop_reason TEXT NOT NULL DEFAULT '',
			rate_limit_reached_type TEXT NOT NULL DEFAULT '',
			input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			cached_input_tokens INTEGER NOT NULL DEFAULT 0,
			cache_creation_input_tokens INTEGER NOT NULL DEFAULT 0,
			cache_read_input_tokens INTEGER NOT NULL DEFAULT 0,
			reasoning_output_tokens INTEGER NOT NULL DEFAULT 0,
			total_tokens INTEGER NOT NULL DEFAULT 0,
			cost_usd REAL,
			latency_ms INTEGER NOT NULL DEFAULT 0,
			context_window INTEGER,
			max_output_tokens INTEGER,
			provider_response_id TEXT,
			raw_usage_json TEXT NOT NULL DEFAULT '{}',
			occurred_at TEXT NOT NULL DEFAULT (datetime('now')),
			created_at TEXT NOT NULL DEFAULT (datetime('now'))
		);
		CREATE TABLE account_usage_snapshots (
			id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
			provider TEXT NOT NULL,
			account_id TEXT,
			agent_config_id TEXT,
			plan_type TEXT NOT NULL DEFAULT '',
			credits_remaining REAL,
			primary_label TEXT NOT NULL DEFAULT '',
			primary_used_percent REAL,
			primary_window_minutes INTEGER,
			primary_resets_at TEXT,
			secondary_label TEXT NOT NULL DEFAULT '',
			secondary_used_percent REAL,
			secondary_window_minutes INTEGER,
			secondary_resets_at TEXT,
			model_limit_label TEXT NOT NULL DEFAULT '',
			model_limit_used_percent REAL,
			model_limit_window_minutes INTEGER,
			model_limit_resets_at TEXT,
			rate_limit_reached_type TEXT NOT NULL DEFAULT '',
			raw_json TEXT NOT NULL DEFAULT '{}',
			fetched_at TEXT NOT NULL DEFAULT (datetime('now')),
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			account_display_name TEXT NOT NULL DEFAULT '',
			account_detail TEXT NOT NULL DEFAULT '',
			billing_label TEXT NOT NULL DEFAULT '',
			subscription_status TEXT NOT NULL DEFAULT '',
			extra_usage_label TEXT NOT NULL DEFAULT '',
			extra_usage_monthly_limit_usd REAL,
			extra_usage_used_usd REAL
		);
		CREATE TABLE account_usage_extra_limits (
			id TEXT PRIMARY KEY,
			snapshot_id TEXT NOT NULL,
			provider TEXT NOT NULL,
			account_id TEXT,
			agent_config_id TEXT,
			limit_key TEXT NOT NULL,
			label TEXT NOT NULL DEFAULT '',
			used_percent REAL,
			window_minutes INTEGER,
			reset_at TEXT,
			raw_json TEXT NOT NULL DEFAULT '{}',
			created_at TEXT NOT NULL DEFAULT (datetime('now'))
		);
	`)
	return err
}

func TestMain(m *testing.M) {
	// Setup
	code := m.Run()
	// Teardown
	os.Exit(code)
}

func TestMigration110_GitHubAuthorizationAndProjectInbox(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "github-auth-110.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("failed to set dialect: %v", err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("failed to run migrations: %v", err)
	}
	for _, table := range []string{"github_authorized_actors", "github_project_inboxes"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count); err != nil {
			t.Fatalf("failed to inspect table %s: %v", table, err)
		}
		if count != 1 {
			t.Fatalf("expected table %s to exist", table)
		}
	}
	if _, err := db.Exec(`INSERT INTO github_authorized_actors (github_login, permission) VALUES ('Alice', 'approve')`); err != nil {
		t.Fatalf("expected github authorized actor insert: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO github_authorized_actors (github_login, permission) VALUES ('alice', 'approve')`); err == nil {
		t.Fatal("expected mixed-case duplicate github actor login to be rejected")
	}
	if _, err := db.Exec(`INSERT INTO github_authorized_actors (github_login, permission) VALUES ('bob', 'owner')`); err == nil {
		t.Fatal("expected invalid github actor permission to be rejected")
	}
	for _, id := range []string{"github-inbox-project-one", "github-inbox-project-two"} {
		if _, err := db.Exec(`INSERT INTO projects (id, name, description, repo_path) VALUES (?, ?, '', '')`, id, id); err != nil {
			t.Fatalf("failed to insert project %s: %v", id, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO github_project_inboxes (project_id, github_login) VALUES ('github-inbox-project-one', 'dev-bot')`); err != nil {
		t.Fatalf("expected first project inbox insert: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO github_project_inboxes (project_id, github_login) VALUES ('github-inbox-project-two', 'DEV-BOT')`); err != nil {
		t.Fatalf("same GitHub inbox login should be reusable by another project: %v", err)
	}
}

func TestMigration113AutomationDefinitionsUpAndDown(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "automations-113.db")
	db := openMigrationTestDB(t, dbPath)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 113); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"automations", "automation_versions", "automation_nodes", "automation_edges", "automation_definition_resources", "automation_trigger_owners"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("expected table %s after migration up", table)
		}
	}
	if err := goose.DownTo(db, ".", 112); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"automation_trigger_owners", "automation_definition_resources", "automation_edges", "automation_nodes", "automation_versions", "automations"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("expected table %s removed after migration down", table)
		}
	}
}

func TestMigration121And122LeaveOnlyAtomicAutomationSaveSchema(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "automations-atomic-save.db")
	db := openMigrationTestDB(t, dbPath)

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 119); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('atomic-project', 'Atomic', '', '');
		INSERT INTO automations (id, project_id, stable_key, name, lifecycle_state)
			VALUES ('atomic-automation', 'atomic-project', 'atomic/test', 'Atomic', 'draft');
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key)
			VALUES ('atomic-version', 'atomic-project', 'atomic-automation', 1, 'draft', 'manual', 'vision_driver');
		INSERT INTO automation_publication_attempts (id, project_id, automation_id, version_id, plan_revision, status)
			VALUES ('atomic-attempt', 'atomic-project', 'atomic-automation', 'atomic-version', 'obsolete-revision', 'completed');
		INSERT INTO automation_chat_confirmation_receipts
			(token_id, project_id, automation_id, version_id, plan_revision, principal_id, thread_id,
			 plan_message_id, automation_name, source, candidate_json, expires_at, consumed_attempt_id,
			 confirming_user_input_id, confirmation_method, consumed_at)
			VALUES ('atomic-token', 'atomic-project', 'atomic-automation', 'atomic-version', 'obsolete-revision',
			 'principal', 'thread', 'plan-message', 'Atomic', 'manual', '{"schema_version":1}',
			 datetime('now', '+30 minutes'), 'atomic-attempt', 'confirmation-input', 'button', CURRENT_TIMESTAMP);
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatal(err)
	}

	var confirmationMethod string
	if err := db.QueryRow(`SELECT confirmation_method FROM automation_chat_confirmation_receipts WHERE token_id = 'atomic-token'`).Scan(&confirmationMethod); err != nil {
		t.Fatal(err)
	}
	if confirmationMethod != "command" {
		t.Fatalf("migrated confirmation method = %q, want command", confirmationMethod)
	}

	for _, table := range []string{"automation_graph_metadata", "automation_chat_confirmation_receipts", "automation_chat_confirmation_inputs"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count); err != nil || count != 1 {
			t.Fatalf("expected atomic Save table %s: count=%d err=%v", table, count, err)
		}
	}
	for _, table := range []string{"automation_draft_metadata", "automation_publication_attempts", "automation_publication_steps"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("obsolete Save table %s still exists: count=%d err=%v", table, count, err)
		}
	}
	for _, column := range []string{"automation_id", "version_id", "plan_revision", "consumed_attempt_id"} {
		if tableHasColumn(t, db, "automation_chat_confirmation_receipts", column) {
			t.Fatalf("obsolete confirmation column automation_chat_confirmation_receipts.%s still exists", column)
		}
	}
	for _, column := range []string{"automation_id", "version_id"} {
		if tableHasColumn(t, db, "automation_chat_confirmation_inputs", column) {
			t.Fatalf("obsolete confirmation column automation_chat_confirmation_inputs.%s still exists", column)
		}
	}
}

func TestMigration115AutomationPublicationUpAndDown(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "automations-115.db")
	db := openMigrationTestDB(t, dbPath)
	if _, err := db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 115); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"automation_draft_metadata", "automation_publication_attempts", "automation_publication_steps", "automation_chat_confirmation_receipts", "automation_chat_confirmation_inputs"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count); err != nil || count != 1 {
			t.Fatalf("expected publication table %s after up migration: count=%d err=%v", table, count, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO projects (id, name, description, repo_path) VALUES ('publication-project', 'Publication', '', '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO automations (id, project_id, stable_key, name, lifecycle_state) VALUES ('publication-automation', 'publication-project', 'draft/test', 'Draft', 'draft')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key) VALUES ('publication-version', 'publication-project', 'publication-automation', 1, 'draft', 'manual', 'native_sdlc')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO automation_draft_metadata (version_id, project_id, automation_id, candidate_json) VALUES ('publication-version', 'publication-project', 'publication-automation', '{"schema_version":1}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO automation_publication_attempts (id, project_id, automation_id, version_id, plan_revision, status) VALUES ('publication-attempt', 'publication-project', 'publication-automation', 'publication-version', 'revision', 'publishing')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO automation_publication_steps (attempt_id, step_key, operation, target_key, status) VALUES ('publication-attempt', 'task:one', 'create', 'task:one', 'pending')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO automation_chat_confirmation_receipts (token_id, project_id, automation_id, version_id, plan_revision, principal_id, thread_id, plan_message_id, expires_at) VALUES ('token', 'publication-project', 'publication-automation', 'publication-version', 'revision', 'principal', 'thread', 'plan-message', datetime('now', '+30 minutes'))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO automation_chat_confirmation_receipts (token_id, project_id, automation_id, version_id, plan_revision, principal_id, thread_id, plan_message_id, expires_at, consumed_at) VALUES ('invalid-token', 'publication-project', 'publication-automation', 'publication-version', 'revision', 'principal', 'thread', 'plan-message', datetime('now', '+30 minutes'), CURRENT_TIMESTAMP)`); err == nil {
		t.Fatal("expected partial consumed confirmation state to be rejected")
	}
	if _, err := db.Exec(`DELETE FROM projects WHERE id = 'publication-project'`); err != nil {
		t.Fatalf("project deletion must cascade publication metadata: %v", err)
	}
	for _, table := range []string{"automation_draft_metadata", "automation_publication_attempts", "automation_publication_steps", "automation_chat_confirmation_receipts", "automation_chat_confirmation_inputs"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("expected project cascade to clear %s: count=%d err=%v", table, count, err)
		}
	}
	if err := goose.DownTo(db, ".", 114); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"automation_draft_metadata", "automation_publication_attempts", "automation_publication_steps", "automation_chat_confirmation_receipts", "automation_chat_confirmation_inputs"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("expected publication table %s removed after down migration: count=%d err=%v", table, count, err)
		}
	}
	var definitions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='automations'`).Scan(&definitions); err != nil || definitions != 1 {
		t.Fatalf("definition tables must remain after migration 115 down: count=%d err=%v", definitions, err)
	}
}

func TestMigration114AutomationRuntimeUpAndDown(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "automations-114.db")
	db := openMigrationTestDB(t, dbPath)
	if _, err := db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 114); err != nil {
		t.Fatal(err)
	}
	tables := []string{"automation_invocations", "automation_dispatch_outbox", "automation_task_run_reservations", "automation_work_items", "automation_work_item_positions", "automation_thread_input_bindings", "automation_activities", "automation_activity_resources", "automation_transitions"}
	for _, table := range tables {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count); err != nil || count != 1 {
			t.Fatalf("expected runtime table %s after up migration: count=%d err=%v", table, count, err)
		}
	}
	var dispatchColumn int
	rows, err := db.Query(`PRAGMA table_info(executions)`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var cid, notNull, pk int
		var name, kind string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &pk); err != nil {
			t.Fatal(err)
		}
		if name == "dispatch_id" {
			dispatchColumn++
		}
	}
	_ = rows.Close()
	if dispatchColumn != 1 {
		t.Fatal("expected executions.dispatch_id after migration 114")
	}
	if err := goose.DownTo(db, ".", 113); err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("expected runtime table %s removed after down migration: count=%d err=%v", table, count, err)
		}
	}
	var definitions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='automations'`).Scan(&definitions); err != nil || definitions != 1 {
		t.Fatalf("phase 1 definition tables must remain after migration 114 down: count=%d err=%v", definitions, err)
	}
}

func TestMigration129PreservesExistingScheduleContextSemantics(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "schedule-context-129.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 128); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-129', 'Migration 129', '', '');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt)
			VALUES ('task-129', 'project-129', 'Existing scheduled task', 'scheduled', 2, 'completed', 'run');
		INSERT INTO schedules (id, task_id, run_at, repeat_type, repeat_interval, enabled, next_run)
			VALUES ('schedule-129', 'task-129', CURRENT_TIMESTAMP, 'daily', 1, 1, CURRENT_TIMESTAMP);
		INSERT INTO executions (id, task_id, status, prompt_sent, output)
			VALUES ('execution-129', 'task-129', 'completed', 'old prompt', 'old output');
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 129); err != nil {
		t.Fatal(err)
	}
	var clearContext, startsNewContext bool
	if err := db.QueryRow(`SELECT clear_context_on_start FROM schedules WHERE id = 'schedule-129'`).Scan(&clearContext); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT starts_new_context FROM executions WHERE id = 'execution-129'`).Scan(&startsNewContext); err != nil {
		t.Fatal(err)
	}
	if clearContext || startsNewContext {
		t.Fatalf("existing rows must preserve prior context semantics: clear=%t boundary=%t", clearContext, startsNewContext)
	}
}

func TestMigration134ArtifactMailboxOwnershipSurvivesGraphReplacementWithoutBackfill(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "automation-artifact-mailbox-134.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 133); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-134', 'Migration 134', '', '');
		INSERT INTO automations (id, project_id, stable_key, name, lifecycle_state, published_version_id)
			VALUES ('automation-134', 'project-134', 'artifact-owner-134', 'Artifact owner', 'active', 'version-134');
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key)
			VALUES ('version-134', 'project-134', 'automation-134', 1, 'published', 'manual', 'custom');
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 134); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM automation_artifact_mailbox_owners`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("migration 134 must not infer or backfill historical ownership: got %d rows", count)
	}
	if _, err := db.Exec(`INSERT INTO automation_artifact_mailbox_owners
		(project_id, automation_id, artifact_type, artifact_id, producer_node_key, action_node_key, gate_node_key, mailbox_node_key)
		VALUES ('project-134', 'automation-134', 'alert', 'alert-134', 'producer', 'notification', 'approval', 'inbox')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM automation_versions WHERE id = 'version-134'`); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM automation_artifact_mailbox_owners WHERE artifact_id = 'alert-134'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("logical mailbox ownership must survive graph replacement: got %d rows", count)
	}
	if _, err := db.Exec(`DELETE FROM automations WHERE id = 'automation-134'`); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM automation_artifact_mailbox_owners`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("logical mailbox ownership must cascade when the stable Automation is deleted: got %d rows", count)
	}
}

func TestMigration145RetiresGitHubIssueMailboxOwnershipOnly(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "retire-github-mailbox-ownership-145.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 144); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-145', 'Migration 145', '', '');
		INSERT INTO automations (id, project_id, stable_key, name, lifecycle_state, published_version_id)
			VALUES ('automation-145', 'project-145', 'retire-github-owner-145', 'Retire GitHub owner', 'active', 'version-145');
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key)
			VALUES ('version-145', 'project-145', 'automation-145', 1, 'published', 'manual', 'custom');
		INSERT INTO automation_artifact_mailbox_owners
			(project_id, automation_id, artifact_type, artifact_id, producer_node_key, action_node_key, gate_node_key, mailbox_node_key)
			VALUES
			('project-145', 'automation-145', 'alert', 'alert-145', 'producer', 'notification', 'approval', 'inbox'),
			('project-145', 'automation-145', 'github_issue', 'github:example/runtime:issue:145', 'producer', 'issue', 'assignment', 'dev_inbox');
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 145); err != nil {
		t.Fatal(err)
	}
	var alertOwners, githubOwners int
	if err := db.QueryRow(`SELECT COUNT(*) FROM automation_artifact_mailbox_owners WHERE artifact_type = 'alert'`).Scan(&alertOwners); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM automation_artifact_mailbox_owners WHERE artifact_type = 'github_issue'`).Scan(&githubOwners); err != nil {
		t.Fatal(err)
	}
	if alertOwners != 1 || githubOwners != 0 {
		t.Fatalf("migration 145 must preserve alert owners and delete GitHub issue owners: alerts=%d github=%d", alertOwners, githubOwners)
	}
}

func TestMigration147SkipsStaleGitHubIssueTaskProvenanceResources(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "github-issue-task-provenance-stale-resource-147.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 146); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-147', 'Migration 147', '', '');
		INSERT INTO automations (id, project_id, stable_key, name, automation_type, lifecycle_state, published_version_id)
			VALUES ('automation-147', 'project-147', 'automation-147', 'Automation 147', 'custom', 'active', 'version-147');
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key)
			VALUES ('version-147', 'project-147', 'automation-147', 1, 'published', 'manual', 'github_sdlc');
		INSERT INTO automation_nodes (id, project_id, automation_id, version_id, node_key, name, node_type, role)
			VALUES ('implementation-node-147', 'project-147', 'automation-147', 'version-147', 'implementation', 'Implementation', 'agent_task', 'implementation');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt)
			VALUES ('live-task-147', 'project-147', 'Live task', 'active', 2, 'pending', 'live');
		INSERT INTO automation_work_items (id, project_id, automation_id, origin_version_id, work_item_key)
			VALUES ('live-work-147', 'project-147', 'automation-147', 'version-147', 'live-work-147'),
				('stale-work-147', 'project-147', 'automation-147', 'version-147', 'stale-work-147');
		INSERT INTO automation_activities (id, project_id, automation_id, version_id, node_id, work_item_id, activity_key, activity_type, status)
			VALUES ('live-activity-147', 'project-147', 'automation-147', 'version-147', 'implementation-node-147', 'live-work-147', 'work-item:live-work-147:implementation-task', 'create_task', 'completed'),
				('stale-activity-147', 'project-147', 'automation-147', 'version-147', 'implementation-node-147', 'stale-work-147', 'work-item:stale-work-147:implementation-task', 'create_task', 'completed');
		INSERT INTO automation_activity_resources (activity_id, resource_type, resource_id, relation)
			VALUES ('live-activity-147', 'task', 'live-task-147', 'child'),
				('live-activity-147', 'github_issue', 'github:openvibely/openvibely:issue:147', 'subject'),
				('stale-activity-147', 'task', 'deleted-task-147', 'child'),
				('stale-activity-147', 'github_issue', 'github:openvibely/openvibely:issue:148', 'subject');
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 147); err != nil {
		t.Fatalf("migration 147 should skip stale deleted task resources: %v", err)
	}
	var live, stale int
	if err := db.QueryRow(`SELECT COUNT(*) FROM automation_github_issue_task_provenance WHERE task_id = 'live-task-147'`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM automation_github_issue_task_provenance WHERE task_id = 'deleted-task-147'`).Scan(&stale); err != nil {
		t.Fatal(err)
	}
	if live != 1 || stale != 0 {
		t.Fatalf("migration 147 provenance counts: live=%d stale=%d, want live=1 stale=0", live, stale)
	}
}

func TestMigration146SimplifiesNativeAlertMailboxOwnership(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "simplify-native-alert-mailbox-ownership-146.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 145); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-146', 'Migration 146', '', '');
		INSERT INTO automations (id, project_id, stable_key, name, lifecycle_state, published_version_id)
			VALUES ('automation-146', 'project-146', 'simplify-native-owner-146', 'Simplify Native owner', 'active', 'version-146');
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key)
			VALUES ('version-146', 'project-146', 'automation-146', 1, 'published', 'manual', 'custom');
		INSERT INTO automation_artifact_mailbox_owners
			(project_id, automation_id, artifact_type, artifact_id, producer_node_key, action_node_key, gate_node_key, mailbox_node_key)
			VALUES
			('project-146', 'automation-146', 'alert', 'alert-146', 'producer', 'notification', 'approval', 'inbox'),
			('project-146', 'automation-146', 'alert', 'alert-146', 'producer2', 'notification2', 'approval2', 'inbox2'),
			('project-146', 'automation-146', 'alert', 'other-alert-146', 'producer', 'notification', 'approval', 'inbox');
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 146); err != nil {
		t.Fatal(err)
	}
	var owners int
	if err := db.QueryRow(`SELECT COUNT(*) FROM automation_artifact_mailbox_owners WHERE artifact_type = 'alert' AND artifact_id = 'alert-146'`).Scan(&owners); err != nil {
		t.Fatal(err)
	}
	if owners != 1 {
		t.Fatalf("migration 146 must collapse duplicate alert topology owner rows: got %d", owners)
	}
	var keyedRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM automation_artifact_mailbox_owners
		WHERE artifact_type = 'alert' AND (producer_node_key <> '' OR action_node_key <> '' OR gate_node_key <> '' OR mailbox_node_key <> '')`).Scan(&keyedRows); err != nil {
		t.Fatal(err)
	}
	if keyedRows != 0 {
		t.Fatalf("migration 146 must remove Native alert topology keys: got %d keyed rows", keyedRows)
	}
}

func TestMigration133UsesAutomationLifecycleForScheduleEnablement(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "automation-schedule-lifecycle-133.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 132); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-133', 'Migration 133', '', '');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt) VALUES
			('task-active-133', 'project-133', 'Active schedule', 'scheduled', 2, 'pending', 'run'),
			('task-paused-133', 'project-133', 'Paused schedule', 'scheduled', 2, 'pending', 'run');
		INSERT INTO schedules (id, task_id, run_at, repeat_type, repeat_interval, enabled, next_run) VALUES
			('schedule-active-133', 'task-active-133', CURRENT_TIMESTAMP, 'daily', 1, 0, CURRENT_TIMESTAMP),
			('schedule-paused-133', 'task-paused-133', CURRENT_TIMESTAMP, 'daily', 1, 0, CURRENT_TIMESTAMP);
		INSERT INTO automations (id, project_id, stable_key, name, lifecycle_state, published_version_id) VALUES
			('automation-active-133', 'project-133', 'active-133', 'Active Automation', 'active', 'version-active-133'),
			('automation-paused-133', 'project-133', 'paused-133', 'Paused Automation', 'paused', 'version-paused-133');
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key) VALUES
			('version-active-133', 'project-133', 'automation-active-133', 1, 'published', 'template', 'native_sdlc'),
			('version-paused-133', 'project-133', 'automation-paused-133', 1, 'published', 'template', 'native_sdlc');
		INSERT INTO automation_nodes (id, project_id, automation_id, version_id, node_key, name, node_type, role) VALUES
			('node-active-133', 'project-133', 'automation-active-133', 'version-active-133', 'schedule', 'Schedule', 'trigger', 'fixed_schedule'),
			('node-paused-133', 'project-133', 'automation-paused-133', 'version-paused-133', 'schedule', 'Schedule', 'trigger', 'fixed_schedule');
		INSERT INTO automation_trigger_owners (schedule_id, project_id, automation_id, version_id, node_id, ownership_state) VALUES
			('schedule-active-133', 'project-133', 'automation-active-133', 'version-active-133', 'node-active-133', 'active'),
			('schedule-paused-133', 'project-133', 'automation-paused-133', 'version-paused-133', 'node-paused-133', 'paused');
	`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 133); err != nil {
		t.Fatal(err)
	}
	var activeEnabled, pausedEnabled bool
	if err := db.QueryRow(`SELECT enabled FROM schedules WHERE id = 'schedule-active-133'`).Scan(&activeEnabled); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT enabled FROM schedules WHERE id = 'schedule-paused-133'`).Scan(&pausedEnabled); err != nil {
		t.Fatal(err)
	}
	if !activeEnabled || pausedEnabled {
		t.Fatalf("migration 133 must enable only active Automation schedules: active=%t paused=%t", activeEnabled, pausedEnabled)
	}
}

func TestMigration164DeletesOrphanedSchedules(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "orphaned-schedules-164.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 163); err != nil {
		t.Fatalf("failed to run migrations through 163: %v", err)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	_, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-164', 'Migration 164', '', '');
		INSERT INTO tasks (id, project_id, title, prompt) VALUES ('task-164', 'project-164', 'Kept task', '');
		INSERT INTO schedules (id, task_id, run_at, repeat_type, repeat_interval, enabled, next_run)
			VALUES ('schedule-kept-164', 'task-164', CURRENT_TIMESTAMP, 'once', 1, 1, CURRENT_TIMESTAMP);
		INSERT INTO schedules (id, task_id, run_at, repeat_type, repeat_interval, enabled, next_run)
			VALUES ('schedule-orphan-164', 'missing-task-164', CURRENT_TIMESTAMP, 'once', 1, 1, CURRENT_TIMESTAMP);
	`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 164); err != nil {
		t.Fatalf("failed to run migration 164: %v", err)
	}
	var kept, orphan int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schedules WHERE id = 'schedule-kept-164'`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM schedules WHERE id = 'schedule-orphan-164'`).Scan(&orphan); err != nil {
		t.Fatal(err)
	}
	if kept != 1 || orphan != 0 {
		t.Fatalf("migration 164 schedules: kept=%d orphan=%d, want kept=1 orphan=0", kept, orphan)
	}
}

func TestMigration192AddsCoveringAnalyticsExecutionIndex(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "analytics-covering-index-192.db"))
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 191); err != nil {
		t.Fatal(err)
	}

	executionQuery := `SELECT e.id,e.task_id,e.status,e.started_at,e.history_order,e.agent_config_id,e.completed_at,e.is_followup
		FROM executions e WHERE e.task_id=? AND e.started_at>=?`
	executionBefore := explainQueryPlan(t, db, executionQuery, "task", "2026-01-01 00:00:00")
	if strings.Contains(executionBefore, "USING COVERING INDEX idx_executions_task_analytics") {
		t.Fatalf("migration 191 unexpectedly has Analytics execution covering index: %q", executionBefore)
	}
	usageQuery := `SELECT u.task_id,SUM(u.cost_usd),SUM(u.total_tokens),
		MAX(CASE WHEN u.cost_usd IS NOT NULL THEN 1 ELSE 0 END),COUNT(u.task_id)
		FROM llm_usage_events u WHERE u.task_id=? AND u.project_id=? AND u.occurred_at>=? GROUP BY u.task_id`
	usageBefore := explainQueryPlan(t, db, usageQuery, "task", "project", "2026-01-01 00:00:00")
	if strings.Contains(usageBefore, "USING COVERING INDEX idx_llm_usage_events_task_project_time_cost") {
		t.Fatalf("migration 191 unexpectedly has Analytics usage covering index: %q", usageBefore)
	}
	executionUsageQuery := `SELECT u.cost_usd FROM llm_usage_events u
		WHERE u.execution_id=? AND u.project_id=? AND u.occurred_at>=?`
	executionUsageBefore := explainQueryPlan(t, db, executionUsageQuery, "execution", "project", "2026-01-01 00:00:00")
	if strings.Contains(executionUsageBefore, "USING COVERING INDEX idx_llm_usage_events_execution_project_time_cost") {
		t.Fatalf("migration 191 unexpectedly has execution usage covering index: %q", executionUsageBefore)
	}
	if err := goose.UpTo(db, ".", 192); err != nil {
		t.Fatal(err)
	}
	executionAfter := explainQueryPlan(t, db, executionQuery, "task", "2026-01-01 00:00:00")
	if !strings.Contains(executionAfter, "USING COVERING INDEX idx_executions_task_analytics") {
		t.Fatalf("migration 192 Analytics execution projection plan = %q, want covering index", executionAfter)
	}
	usageAfter := explainQueryPlan(t, db, usageQuery, "task", "project", "2026-01-01 00:00:00")
	if !strings.Contains(usageAfter, "USING COVERING INDEX idx_llm_usage_events_task_project_time_cost") {
		t.Fatalf("migration 192 Analytics usage projection plan = %q, want covering index", usageAfter)
	}
	executionUsageAfter := explainQueryPlan(t, db, executionUsageQuery, "execution", "project", "2026-01-01 00:00:00")
	if !strings.Contains(executionUsageAfter, "USING COVERING INDEX idx_llm_usage_events_execution_project_time_cost") {
		t.Fatalf("migration 192 execution usage projection plan = %q, want covering index", executionUsageAfter)
	}
}

func TestMigration165DeletesTerminalizedAutomationPositions(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "terminalized-positions-165.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 164); err != nil {
		t.Fatalf("failed to run migrations through 164: %v", err)
	}
	_, err := db.Exec(`
		INSERT INTO projects (id, name, description, repo_path) VALUES ('project-165', 'Migration 165', '', '');
		INSERT INTO automations (id, project_id, stable_key, name, lifecycle_state)
			VALUES ('automation-165', 'project-165', 'automation-165', 'Automation 165', 'active');
		INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key)
			VALUES ('version-165', 'project-165', 'automation-165', 1, 'published', 'manual', 'native_sdlc');
		INSERT INTO automation_nodes (id, project_id, automation_id, version_id, node_key, name, node_type, role)
			VALUES ('node-165', 'project-165', 'automation-165', 'version-165', 'implementation', 'Implementation', 'agent_task', 'agent');
		INSERT INTO automation_work_items (id, project_id, automation_id, origin_version_id, work_item_key, status)
			VALUES ('item-165-terminal', 'project-165', 'automation-165', 'version-165', 'item-165-terminal', 'completed'),
				('item-165-failed', 'project-165', 'automation-165', 'version-165', 'item-165-failed', 'failed'),
				('item-165-newer', 'project-165', 'automation-165', 'version-165', 'item-165-newer', 'active');
		INSERT INTO automation_work_item_positions (work_item_id, project_id, automation_id, version_id, node_id, state, entered_at, updated_at)
			VALUES ('item-165-terminal', 'project-165', 'automation-165', 'version-165', 'node-165', 'waiting', '2026-08-15 10:00:00', '2026-08-15 10:00:00'),
				('item-165-failed', 'project-165', 'automation-165', 'version-165', 'node-165', 'failed', '2026-08-15 10:00:00', '2026-08-15 10:00:00'),
				('item-165-newer', 'project-165', 'automation-165', 'version-165', 'node-165', 'active', '2026-08-15 12:00:00', '2026-08-15 12:00:00');
		INSERT INTO automation_transitions (id, project_id, automation_id, version_id, work_item_id, from_node_id, to_node_id, event_key, state, occurred_at)
			VALUES ('transition-165-completed', 'project-165', 'automation-165', 'version-165', 'item-165-terminal', 'node-165', 'node-165', 'execution:terminal-165:terminal:completed', 'completed', '2026-08-15 11:00:00'),
				('transition-165-failed', 'project-165', 'automation-165', 'version-165', 'item-165-failed', 'node-165', 'node-165', 'execution:failed-165:terminal:failed', 'failed', '2026-08-15 11:00:00'),
				('transition-165-older', 'project-165', 'automation-165', 'version-165', 'item-165-newer', 'node-165', 'node-165', 'execution:older-165:terminal:completed', 'completed', '2026-08-15 11:00:00');
	`)
	if err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 165); err != nil {
		t.Fatalf("failed to run migration 165: %v", err)
	}
	var remaining int
	if err := db.QueryRow(`SELECT COUNT(*) FROM automation_work_item_positions WHERE work_item_id = 'item-165-terminal'`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("terminalized completed position count = %d, want 0", remaining)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM automation_work_item_positions WHERE work_item_id IN ('item-165-failed', 'item-165-newer')`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 2 {
		t.Fatalf("preserved position count = %d, want 2", remaining)
	}
}

func TestMigration210CalendarRoundTrip(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "calendar.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 209); err != nil {
		t.Fatal(err)
	}
	for cycle := 0; cycle < 2; cycle++ {
		if err := goose.UpTo(db, ".", 210); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"schedule_skips", "schedule_project_pauses", "schedule_dispatch_admissions", "schedule_skips_delete_schedule", "schedule_admission_deleted", "schedule_admission_execution_started", "schedule_admission_task_withdrawn", "schedule_delete_withdraw_pending"} {
			var count int
			if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = ?`, name).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatalf("migration cycle %d: missing %s", cycle, name)
			}
		}
		if err := goose.DownTo(db, ".", 209); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('schedule_skips', 'schedule_project_pauses', 'schedule_dispatch_admissions', 'schedule_skips_delete_schedule', 'schedule_admission_deleted', 'schedule_admission_execution_started', 'schedule_admission_task_withdrawn', 'schedule_delete_withdraw_pending')`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("rollback left %d calendar schema objects", count)
		}
	}
}

func TestMigration212GeneratedFilesAfterHistoryMetadataUpdate(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "generated-files.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 211); err != nil {
		t.Fatal(err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"generated_files", "executions_history_metadata_task_update", "idx_generated_files_project_execution"} {
		var count int
		if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name = ?", name).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("schema object %s count = %d, want 1", name, count)
		}
	}
	version, err := goose.GetDBVersion(db)
	if err != nil {
		t.Fatal(err)
	}
	if version != latestMigrationVersion {
		t.Fatalf("migration version = %d, want %d", version, latestMigrationVersion)
	}
}

func TestMigration212PreservesExistingGeneratedFiles(t *testing.T) {
	for _, existingIndex := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing_index_%t", existingIndex), func(t *testing.T) {
			db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "existing-generated-files.db"))
			goose.SetBaseFS(migrations.FS)
			if err := goose.SetDialect("sqlite3"); err != nil {
				t.Fatal(err)
			}
			if err := goose.UpTo(db, ".", 212); err != nil {
				t.Fatal(err)
			}
			// Reproduce an existing table whose migration version is unrecorded.
			if _, err := db.Exec(`
				INSERT INTO projects (id, name) VALUES ('project-212', 'Generated files');
				INSERT INTO tasks (id, project_id, title, category, priority, status, prompt)
					VALUES ('task-212', 'project-212', 'Generate file', 'backlog', 2, 'completed', 'generate');
				INSERT INTO executions (id, task_id, status) VALUES ('execution-212', 'task-212', 'completed');
				INSERT INTO generated_files (id, project_id, execution_id, file_name, file_path, media_type, file_size, display)
					VALUES ('file-212', 'project-212', 'execution-212', 'report.html', '/files/report.html', 'text/html', 123, 'canvas');
				DELETE FROM goose_db_version WHERE version_id = 212;
			`); err != nil {
				t.Fatal(err)
			}
			if !existingIndex {
				if _, err := db.Exec(`DROP INDEX idx_generated_files_project_execution`); err != nil {
					t.Fatal(err)
				}
			}
			// Exercise the startup migration path, including a subsequent restart.
			for attempt := 0; attempt < 2; attempt++ {
				if err := initializeSQLite(db); err != nil {
					t.Fatal(err)
				}
			}
			var count int
			if err := db.QueryRow(`SELECT COUNT(*) FROM generated_files WHERE id = 'file-212'
				AND project_id = 'project-212' AND execution_id = 'execution-212'
				AND file_name = 'report.html' AND file_path = '/files/report.html'
				AND media_type = 'text/html' AND file_size = 123 AND display = 'canvas'`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatal("existing generated file was not preserved")
			}
			if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_generated_files_project_execution'`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatal("generated files index is missing")
			}
			version, err := goose.GetDBVersion(db)
			if err != nil {
				t.Fatal(err)
			}
			if version != latestMigrationVersion {
				t.Fatalf("migration version = %d, want %d", version, latestMigrationVersion)
			}
		})
	}
}

func TestMigration226CustomPagesFromMain(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "custom-pages.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 225); err != nil {
		t.Fatal(err)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO projects(id,name) VALUES('p','Pages');
 INSERT INTO tasks(id,project_id,title,category,chat_owner_user_id,title_explicitly_set) VALUES('chat','p','Existing chat','chat','local-owner',1);
 INSERT INTO tasks(id,project_id,title,category,parent_task_id) VALUES('child','p','Existing task','backlog','chat');
 INSERT INTO task_run_identities(task_id,user_id) VALUES('chat','local-owner');
 INSERT INTO executions(id,task_id,task_project_id,status) VALUES('existing-exec','chat','p','completed');
 INSERT INTO execution_run_identities(execution_id,user_id) VALUES('existing-exec','local-owner');`)
	checkExisting := func() {
		t.Helper()
		var owner, parent, runUser string
		var explicit int
		if err := db.QueryRow(`SELECT chat_owner_user_id,title_explicitly_set FROM tasks WHERE id='chat'`).Scan(&owner, &explicit); err != nil {
			t.Fatal(err)
		}
		if owner != "local-owner" || explicit != 1 {
			t.Fatalf("existing chat changed: owner=%q explicit=%d", owner, explicit)
		}
		if err := db.QueryRow(`SELECT parent_task_id FROM tasks WHERE id='child'`).Scan(&parent); err != nil || parent != "chat" {
			t.Fatalf("parent lost: %q %v", parent, err)
		}
		if err := db.QueryRow(`SELECT user_id FROM execution_run_identities WHERE execution_id='existing-exec'`).Scan(&runUser); err != nil || runUser != "local-owner" {
			t.Fatalf("execution identity lost: %q %v", runUser, err)
		}
		for _, name := range []string{"idx_tasks_chat_owner", "schedule_admission_task_withdrawn", "executions_history_metadata_task_update", "all_projects_chat_only_insert", "all_projects_chat_only_update", "task_checkpoint_cleanup"} {
			var n int
			if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name=?`, name).Scan(&n); err != nil || n != 1 {
				t.Fatalf("schema object %s: %d %v", name, n, err)
			}
		}
		rows, err := db.Query(`PRAGMA foreign_key_check`)
		if err != nil {
			t.Fatal(err)
		}
		bad := rows.Next()
		rows.Close()
		if bad {
			t.Fatal("foreign key violation")
		}
		var enabled int
		if err := db.QueryRow(`PRAGMA foreign_keys`).Scan(&enabled); err != nil || enabled != 1 {
			t.Fatalf("foreign keys disabled: %d %v", enabled, err)
		}
	}
	for pass := 0; pass < 2; pass++ {
		if err := goose.UpTo(db, ".", 227); err != nil {
			t.Fatal(err)
		}
		checkExisting()
		for _, column := range []string{"head_repo_url", "base_branch"} {
			if !tableHasColumn(t, db, "task_pull_requests", column) {
				t.Fatalf("missing fork pull request column %s", column)
			}
		}
		for _, table := range []string{"page_plugin_packages", "page_plugin_instances", "page_conversations", "page_turn_contexts", "page_plugin_replacements", "page_queued_contexts"} {
			var n int
			if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil || n != 1 {
				t.Fatalf("missing final table %s: %v", table, err)
			}
		}
		exec(`INSERT INTO tasks(id,project_id,title,category) VALUES('page','p','Page chat','page_chat');
   INSERT INTO page_conversations(project_id,kind,instance_id,page_id,task_id) VALUES('p','builtin','','analytics','page');
   INSERT INTO executions(id,task_id,task_project_id,status) VALUES('page-exec','page','p','completed');
   INSERT INTO page_turn_contexts(execution_id,snapshot_json) VALUES('page-exec','{}');
   DELETE FROM tasks WHERE id='page';`)
		var n int
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM page_conversations)+(SELECT count(*) FROM page_turn_contexts)`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("page cascade failed: %d %v", n, err)
		}
		if err := goose.DownTo(db, ".", 225); err != nil {
			t.Fatal(err)
		}
		checkExisting()
		if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name LIKE 'page_%'`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("page tables remain after rollback: %d %v", n, err)
		}
	}
}

func TestComputerMigrationsUpgradeFromMain232(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "computer-upgrade.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 232); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO projects(id,name) VALUES('p','Existing project');
INSERT INTO tasks(id,project_id,title,tag) VALUES('t','p','Existing task','custom/computer');`); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		if err := goose.Up(db, "."); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO project_computers(project_id,provider) VALUES('p','hosted')`); err != nil {
			t.Fatal(err)
		}
		var enabled, idle int
		var zone, tag string
		if err := db.QueryRow(`SELECT enabled,idle_minutes,time_zone FROM project_computers WHERE project_id='p'`).Scan(&enabled, &idle, &zone); err != nil {
			t.Fatal(err)
		}
		if enabled != 1 || idle != 30 || zone != "UTC" {
			t.Fatalf("computer defaults: enabled=%d idle=%d zone=%q", enabled, idle, zone)
		}
		if err := goose.DownTo(db, ".", 232); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT tag FROM tasks WHERE id='t'`).Scan(&tag); err != nil || tag != "custom/computer" {
			t.Fatalf("existing task changed: tag=%q err=%v", tag, err)
		}
	}
}

func TestComputerTaskOptInUpgradeFrom233(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "task-opt-in.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 233); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO projects(id,name) VALUES('p','Existing project');
INSERT INTO tasks(id,project_id,title) VALUES('t','p','Existing task');
INSERT INTO project_computers(project_id,provider) VALUES('p','local');
INSERT INTO task_computer_sessions(project_id,task_id) VALUES('p','t');`); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		if err := goose.Up(db, "."); err != nil {
			t.Fatal(err)
		}
		var enabled int
		if err := db.QueryRow(`SELECT enabled FROM task_computer_sessions WHERE task_id='t'`).Scan(&enabled); err != nil {
			t.Fatal(err)
		}
		if enabled != 0 {
			t.Fatal("existing task must require opt-in")
		}
		if _, err := db.Exec(`UPDATE task_computer_sessions SET enabled=1 WHERE task_id='t'`); err != nil {
			t.Fatal(err)
		}
		if err := goose.DownTo(db, ".", 233); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigration244PreservesManagedOAuth(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "managed-oauth.db"))
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, ".", 243); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO agent_configs(id,name,provider,preset_slug,base_url,auth_method,oauth_access_token,oauth_refresh_token,oauth_account_id,oauth_config_revision) VALUES('managed','Managed','openai_compatible','openvibely','https://openvibely.ai/inference/v1','oauth','access','refresh','account',7)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO oauth_connections(id,provider,name,oauth_access_token) VALUES('existing','openai','Existing','existing-token'); INSERT INTO agent_configs(id,name,provider,auth_method,oauth_connection_id) VALUES('standard','Standard','openai','oauth','existing')`); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		if err := goose.UpTo(db, ".", 244); err != nil {
			t.Fatal(err)
		}
		var access, refresh, account, legacy string
		var revision int
		if err := db.QueryRow(`SELECT c.oauth_access_token,c.oauth_refresh_token,c.oauth_account_id,c.oauth_revision,a.oauth_access_token FROM agent_configs a JOIN oauth_connections c ON c.id=a.oauth_connection_id WHERE a.id='managed'`).Scan(&access, &refresh, &account, &revision, &legacy); err != nil {
			t.Fatal(err)
		}
		if access != "access" || refresh != "refresh" || account != "account" || revision != 7 || legacy != "" {
			t.Fatal("migration lost credentials or retained legacy token")
		}
		var existing string
		if err := db.QueryRow(`SELECT c.oauth_access_token FROM agent_configs a JOIN oauth_connections c ON c.id=a.oauth_connection_id WHERE a.id='standard'`).Scan(&existing); err != nil || existing != "existing-token" {
			t.Fatalf("existing connection changed: %q %v", existing, err)
		}
		rows, err := db.Query(`PRAGMA foreign_key_check`)
		if err != nil {
			t.Fatal(err)
		}
		bad := rows.Next()
		rows.Close()
		if bad {
			t.Fatal("foreign key violation")
		}
		if err := goose.DownTo(db, ".", 243); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT oauth_access_token FROM agent_configs WHERE id='managed'`).Scan(&access); err != nil || access != "access" {
			t.Fatalf("rollback: %q %v", access, err)
		}
	}
}

func TestMigration252TaskPRPublication(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{246, 249, 250, 251} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			db := openMigrationTestDB(t, ":memory:")
			if err := goose.UpTo(db, ".", int64(min(version, 249))); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`
				INSERT INTO projects(id,name) VALUES ('p','project');
				INSERT INTO tasks(id,project_id,title,prompt) VALUES ('t','p','task','prompt');
				INSERT INTO task_pull_requests(task_id,pr_number,pr_url) VALUES ('t',42,'https://github.com/org/repo/pull/42');
			`); err != nil {
				t.Fatal(err)
			}
			var want [3]string
			if version >= 250 {
				if _, err := db.Exec(`
					ALTER TABLE task_pull_requests ADD COLUMN published_local_head_sha TEXT NOT NULL DEFAULT '';
					UPDATE task_pull_requests SET published_local_head_sha='published';
					INSERT INTO goose_db_version(version_id,is_applied) VALUES(250,1);
				`); err != nil {
					t.Fatal(err)
				}
				want[0] = "published"
			}
			if version == 251 {
				if _, err := db.Exec(`
					ALTER TABLE task_pull_requests ADD COLUMN pending_head_sha TEXT NOT NULL DEFAULT '';
					ALTER TABLE task_pull_requests ADD COLUMN pending_local_head_sha TEXT NOT NULL DEFAULT '';
					UPDATE task_pull_requests SET pending_head_sha='remote',pending_local_head_sha='local';
					INSERT INTO goose_db_version(version_id,is_applied) VALUES(251,1);
				`); err != nil {
					t.Fatal(err)
				}
				want[1], want[2] = "remote", "local"
			}
			if err := goose.UpTo(db, ".", 252); err != nil {
				t.Fatal(err)
			}
			var got [3]string
			if err := db.QueryRow(`SELECT published_local_head_sha,pending_head_sha,pending_local_head_sha FROM task_pull_requests WHERE task_id='t'`).Scan(&got[0], &got[1], &got[2]); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("publication history = %q, want %q", got, want)
			}
			if version == 249 {
				if err := goose.Down(db, "."); err != nil {
					t.Fatal(err)
				}
				for _, column := range []string{"published_local_head_sha", "pending_head_sha", "pending_local_head_sha"} {
					if tableHasColumn(t, db, "task_pull_requests", column) {
						t.Fatalf("rollback left column %s", column)
					}
				}
			}
		})
	}
}
