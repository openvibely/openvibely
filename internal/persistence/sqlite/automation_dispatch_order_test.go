package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence/sqlite/database"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

var dispatchOrderNow = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// Use the complete migrated schema, with foreign keys and all other indexes.
func seedDispatchOrderRows(t testing.TB, db *sql.DB, n int) {
	t.Helper()
	f := seedAutomationLiveCountsDefinition(t, db, map[string]string{"trigger": "trigger"})
	tx, err := db.Begin()
	require.NoError(t, err)
	defer tx.Rollback()
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("dispatch-%06d", i)
		_, err = tx.Exec(`INSERT INTO tasks(id,project_id,title) VALUES(?,?,?)`, id, f.ProjectID, id)
		require.NoError(t, err)
		_, err = tx.Exec(`INSERT INTO automation_invocations(id,project_id,automation_id,version_id,trigger_node_id,trigger_resource_type,trigger_resource_id,occurrence_key) VALUES(?,?,?,?,?,'schedule',?,?)`, id, f.ProjectID, f.AutomationID, f.VersionID, f.Nodes["trigger"], id, id)
		require.NoError(t, err)
		// Deliberately scramble timestamps relative to IDs, with many ties.
		_, err = tx.Exec(`INSERT INTO automation_dispatch_outbox(id,invocation_id,task_id,next_attempt_at,created_at) VALUES(?,?,?,?,?)`, id, id, id, dispatchOrderNow.Add(-time.Duration(i%17)*time.Second), dispatchOrderNow.Add(-time.Duration(i%7)*time.Hour))
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
}

func dispatchOrderPlan(t testing.TB, db *sql.DB, query string) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, dispatchOrderNow, dispatchOrderNow)
	require.NoError(t, err)
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	return strings.Join(details, "\n")
}

func TestAutomationDispatchOrderAndEligibility(t *testing.T) {
	db := testutil.NewTestDB(t)
	seedDispatchOrderRows(t, db, 120)
	// Include expired leases at the exact boundary, live leases, future retries,
	// and terminal history; preserve pending rows with all ordering ties.
	_, err := db.Exec(`UPDATE automation_dispatch_outbox SET status='processing', claimed_by='old', claim_expires_at=? WHERE rowid%4=0`, dispatchOrderNow)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE automation_dispatch_outbox SET claim_expires_at=? WHERE status='processing' AND rowid%8=0`, dispatchOrderNow.Add(time.Hour))
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE automation_dispatch_outbox SET next_attempt_at=? WHERE rowid%5=0`, dispatchOrderNow.Add(time.Minute))
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE automation_dispatch_outbox SET status='completed',claimed_by='',claim_expires_at=NULL WHERE rowid%9=0`)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE automation_dispatch_outbox SET next_attempt_at=?,created_at=? WHERE id IN ('dispatch-000000','dispatch-000001','dispatch-000002')`, dispatchOrderNow.Add(-time.Hour), dispatchOrderNow)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE automation_dispatch_outbox SET status='processing',claimed_by='crashed',claim_expires_at=? WHERE id='dispatch-000001'`, dispatchOrderNow)
	require.NoError(t, err)
	plan := dispatchOrderPlan(t, db, nextAutomationDispatchSQL)
	require.Contains(t, plan, "idx_automation_dispatch_order")
	require.NotContains(t, plan, "TEMP B-TREE")
	t.Log(plan)
	_, err = db.Exec(`ANALYZE`)
	require.NoError(t, err)
	require.NotContains(t, dispatchOrderPlan(t, db, nextAutomationDispatchSQL), "TEMP B-TREE")
	// Independent oracle: the original eligibility and global ordering.
	rows, err := db.Query(`SELECT id FROM automation_dispatch_outbox WHERE next_attempt_at<=? AND (status='pending' OR (status='processing' AND claim_expires_at<=?)) ORDER BY next_attempt_at,created_at,id`, dispatchOrderNow, dispatchOrderNow)
	require.NoError(t, err)
	var want []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		want = append(want, id)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Equal(t, []string{"dispatch-000000", "dispatch-000001", "dispatch-000002"}, want[:3])
	repo := NewAutomationRepo(db)
	for _, id := range want {
		d, err := repo.LeaseNextDispatch(t.Context(), "new", dispatchOrderNow, time.Minute)
		require.NoError(t, err)
		require.NotNil(t, d)
		require.Equal(t, id, d.ID)
		require.Equal(t, 1, d.Attempts)
		require.Equal(t, "new", d.ClaimedBy)
	}
	d, err := repo.LeaseNextDispatch(t.Context(), "new", dispatchOrderNow, time.Minute)
	require.NoError(t, err)
	require.Nil(t, d)
	// A crashed claimant's oldest lease becomes eligible at the expiry boundary.
	d, err = repo.LeaseNextDispatch(t.Context(), "recovery", dispatchOrderNow.Add(time.Minute), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, d)
	require.Equal(t, want[0], d.ID)
	require.Equal(t, 2, d.Attempts)
}

func TestAutomationDispatchConcurrentMixedLeases(t *testing.T) {
	const n = 80
	path := filepath.Join(t.TempDir(), "dispatch.db")
	first, err := database.New(path)
	require.NoError(t, err)
	defer first.Close()
	seedDispatchOrderRows(t, first, n)
	_, err = first.Exec(`UPDATE automation_dispatch_outbox SET status='processing', claimed_by='crashed', claim_expires_at=?, attempts=1 WHERE rowid%2=0`, dispatchOrderNow)
	require.NoError(t, err)
	second, err := database.New(path)
	require.NoError(t, err)
	defer second.Close()
	repos := []*AutomationRepo{NewAutomationRepo(first), NewAutomationRepo(second)}
	start := make(chan struct{})
	claims := make(chan *models.AutomationDispatch, n)
	errs := make(chan error, 8)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			for {
				d, err := repos[worker%2].LeaseNextDispatch(t.Context(), fmt.Sprintf("worker-%d", worker), dispatchOrderNow, time.Minute)
				if err != nil {
					errs <- err
					return
				}
				if d == nil {
					return
				}
				claims <- d
			}
		}(worker)
	}
	close(start)
	wg.Wait()
	close(claims)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	seen := map[string]bool{}
	for d := range claims {
		require.False(t, seen[d.ID], "duplicate claim: %s", d.ID)
		seen[d.ID] = true
		require.True(t, d.Attempts == 1 || d.Attempts == 2)
	}
	require.Len(t, seen, n)
}

// Opt-in reproducible before/after measurement. Each claim uses the same bound
// connection and RETURNING decoder as production, without telemetry in either
// variant. MarkDispatchQueued removes it from the eligible queue, as drain does.
func TestAutomationDispatchDrainMeasurement(t *testing.T) {
	if os.Getenv("OV_DISPATCH_MEASURE") != "1" {
		t.Skip("set OV_DISPATCH_MEASURE=1 for 20-run before/after drain measurements")
	}
	const oldSelector = `SELECT id FROM automation_dispatch_outbox
 WHERE next_attempt_at <= ? AND (status = 'pending' OR (status = 'processing' AND claim_expires_at <= ?))
 ORDER BY next_attempt_at, created_at, id LIMIT 1`
	for _, baseline := range []bool{true, false} {
		for _, n := range []int{1000, 10000} {
			t.Run(fmt.Sprintf("baseline=%v/rows=%d", baseline, n), func(t *testing.T) {
				db := testutil.NewTestDB(t)
				seedDispatchOrderRows(t, db, n+200)
				selector, leaseSQL := nextAutomationDispatchSQL, leaseAutomationDispatchSQL
				if baseline {
					_, err := db.Exec(`DROP INDEX idx_automation_dispatch_order`)
					require.NoError(t, err)
					selector = oldSelector
					leaseSQL = strings.Replace(leaseSQL, nextAutomationDispatchSQL, oldSelector, 1)
				}
				var version string
				require.NoError(t, db.QueryRow(`SELECT sqlite_version()`).Scan(&version))
				repo := NewAutomationRepo(db)
				var drains, p95s []time.Duration
				for run := 0; run < 20; run++ {
					// 80% pending, 20% expired; plus 50 live leases, 50 future
					// retries and 100 terminal rows outside the measured queue.
					_, err := db.Exec(`UPDATE automation_dispatch_outbox SET status='pending',claimed_by='',claim_expires_at=NULL,attempts=0`)
					require.NoError(t, err)
					_, err = db.Exec(`UPDATE automation_dispatch_outbox SET status='processing',claimed_by='old',claim_expires_at=? WHERE rowid%5=0`, dispatchOrderNow.Add(-time.Second))
					require.NoError(t, err)
					_, err = db.Exec(`UPDATE automation_dispatch_outbox SET status='processing',claimed_by='live',claim_expires_at=? WHERE rowid>? AND rowid<=?`, dispatchOrderNow.Add(time.Hour), n, n+50)
					require.NoError(t, err)
					_, err = db.Exec(`UPDATE automation_dispatch_outbox SET status='pending',claimed_by='',claim_expires_at=NULL,next_attempt_at=? WHERE rowid>? AND rowid<=?`, dispatchOrderNow.Add(time.Hour), n+50, n+100)
					require.NoError(t, err)
					_, err = db.Exec(`UPDATE automation_dispatch_outbox SET status='completed',claimed_by='',claim_expires_at=NULL WHERE rowid>?`, n+100)
					require.NoError(t, err)
					if run == 0 {
						plan := dispatchOrderPlan(t, db, selector)
						t.Logf("SQLite %s; plan:\n%s", version, plan)
						if !baseline {
							require.NotContains(t, plan, "TEMP B-TREE")
						}
					}
					latencies := make([]time.Duration, 0, n)
					start := time.Now()
					for i := 0; i < n; i++ {
						claimStart := time.Now()
						var d *models.AutomationDispatch
						err := withBoundSQLiteConn(context.Background(), db, func(conn *sql.Conn) error {
							var err error
							d, err = scanAutomationDispatch(conn.QueryRowContext(context.Background(), leaseSQL, "measure", dispatchOrderNow.Add(time.Minute), dispatchOrderNow, dispatchOrderNow))
							return err
						})
						latencies = append(latencies, time.Since(claimStart))
						require.NoError(t, err)
						require.NotNil(t, d)
						require.NoError(t, repo.MarkDispatchQueued(context.Background(), d.ID, "measure"))
					}
					drains = append(drains, time.Since(start))
					sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
					p95s = append(p95s, latencies[(n*95+99)/100-1])
					t.Logf("run %02d: drain=%s claim_p95=%s", run+1, drains[run], p95s[run])
				}
				sort.Slice(drains, func(i, j int) bool { return drains[i] < drains[j] })
				sort.Slice(p95s, func(i, j int) bool { return p95s[i] < p95s[j] })
				t.Logf("20 runs: median drain=%s median per-run claim p95=%s", (drains[9]+drains[10])/2, (p95s[9]+p95s[10])/2)
			})
		}
	}
}
