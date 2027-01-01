// Package teststores opens the persistence backend for tests, selected by
// TEST_DATABASE_DRIVER the same way DATABASE_DRIVER selects it at startup.
package teststores

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/config"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/internal/testutil/sqlitefixtures"
	"github.com/openvibely/openvibely/internal/testutil/storefixture"
)

// DriverEnv selects the backend tests run against. Defaults to sqlite.
const DriverEnv = "TEST_DATABASE_DRIVER"

// Driver returns the normalized backend name selected by TEST_DATABASE_DRIVER.
func Driver() string {
	driver := strings.ToLower(strings.TrimSpace(os.Getenv(DriverEnv)))
	if driver == "" {
		return config.DatabaseDriverSQLite
	}
	return driver
}

type options struct {
	productionTopology bool
	countIO            bool
	broadcaster        *events.Broadcaster
}

type Option func(*options)

// WithProductionTopology uses isolated durable storage and the backend's normal
// reader/writer routing, for contention and I/O performance tests.
func WithProductionTopology() Option { return func(o *options) { o.productionTopology = true } }

// WithIOCounting instruments real backend requests and data read by the driver.
func WithIOCounting() Option {
	return func(o *options) { o.countIO = true }
}

// WithBroadcaster wires b into stores that publish events.
func WithBroadcaster(b *events.Broadcaster) Option {
	return func(o *options) { o.broadcaster = b }
}

// Env is a fresh test database and the stores built on it.
type Env struct {
	observeSettingsReads func(func(), func())
	holdProjectRead      func(context.Context) (func() error, error)

	contention   func() storefixture.BackendContention
	closeBackend func() error
	suspendIO    func(context.Context) (func() error, error)
	IO           storefixture.IOCounter
	Fixtures     storefixture.Fixtures
	persistence.Stores
}

// GitHubChannelStore exposes the credential operations used by channel fixtures.
type GitHubChannelStore interface {
	persistence.ChannelStore
	SaveGitHubCredential(context.Context, persistence.GitHubCredential) error
	GitHubCredential(context.Context, string) (persistence.GitHubCredential, error)
}

func (e *Env) GitHubChannels() GitHubChannelStore {
	return e.ChannelConnections.(GitHubChannelStore)
}

func (e *Env) RequireGitHubCredentialMissing(t testing.TB, ctx context.Context, id string) {
	t.Helper()
	_, err := e.GitHubChannels().GitHubCredential(ctx, id)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected missing GitHub credential %q, got %v", id, err)
	}
}

// ObserveSettingsReads installs backend request/acquisition observers for settings reads.
func (e *Env) ObserveSettingsReads(requested, acquired func()) {
	e.observeSettingsReads(requested, acquired)
}

// HoldProjectRead leaves a physical read in progress until released for contention tests.
func (e *Env) HoldProjectRead(ctx context.Context) (func() error, error) {
	return e.holdProjectRead(ctx)
}

// Contention reports actual backend capacity usage and waits.
func (e *Env) Contention() storefixture.BackendContention { return e.contention() }

// SuspendIO prevents backend I/O until the returned idempotent release is called.
// Stores still perform real requests, allowing tests to exercise cancellation while blocked.
func (e *Env) SuspendIO(ctx context.Context) (func() error, error) { return e.suspendIO(ctx) }

// Close makes the backend unavailable for failure-path tests without exposing handles.
func (e *Env) Close() error { return e.closeBackend() }

// New opens a fresh database for the selected backend and builds its stores.
func New(tb testing.TB, opts ...Option) *Env {
	tb.Helper()
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	switch driver := Driver(); driver {
	case config.DatabaseDriverSQLite:
		var db *sql.DB
		var counter storefixture.IOCounter
		if o.productionTopology {
			reader, writer, sqliteCounter := testutil.NewFileBackedSplitStatementCountingTestDB(tb)
			if reader.Stats().MaxOpenConnections != 1 || writer.Stats().MaxOpenConnections != 1 {
				tb.Fatal("expected production 1W + 1R topology")
			}
			var readerQueryOnly, writerQueryOnly int
			if err := reader.QueryRow(`PRAGMA query_only`).Scan(&readerQueryOnly); err != nil {
				tb.Fatal(err)
			}
			if err := writer.QueryRow(`PRAGMA query_only`).Scan(&writerQueryOnly); err != nil {
				tb.Fatal(err)
			}
			if readerQueryOnly != 1 || writerQueryOnly != 0 {
				tb.Fatalf("query_only reader=%d writer=%d, want 1/0", readerQueryOnly, writerQueryOnly)
			}

			tb.Cleanup(sqlite.RegisterDedicatedWriter(reader, writer))
			if o.countIO {
				counter = sqlitefixtures.NewIOCounter(sqliteCounter)
			}
			stores := sqlite.NewStores(reader, o.broadcaster)
			return &Env{holdProjectRead: sqlitefixtures.HoldProjectRead(reader), observeSettingsReads: sqlitefixtures.SettingsReadObservers(stores.Settings), contention: sqlitefixtures.Contention(reader, writer), suspendIO: sqlitefixtures.SuspendIO(reader, writer), closeBackend: func() error { return errors.Join(reader.Close(), writer.Close()) }, Fixtures: sqlitefixtures.New(writer), Stores: stores, IO: counter}
		} else if o.countIO {
			var sqliteCounter *testutil.SQLStatementCounter
			db, sqliteCounter = testutil.NewStatementCountingTestDB(tb)
			counter = sqlitefixtures.NewIOCounter(sqliteCounter)
		} else {
			db = testutil.NewTestDB(tb)
		}
		stores := sqlite.NewStores(db, o.broadcaster)
		return &Env{holdProjectRead: sqlitefixtures.HoldProjectRead(db), observeSettingsReads: sqlitefixtures.SettingsReadObservers(stores.Settings), contention: sqlitefixtures.Contention(db, db), suspendIO: sqlitefixtures.SuspendIO(db), closeBackend: db.Close, Fixtures: sqlitefixtures.New(db), Stores: stores, IO: counter}
	default:
		tb.Fatalf("unsupported %s %q (supported: %s)", DriverEnv, driver, config.DatabaseDriverSQLite)
		return nil
	}
}

// ClearLLMConfigs deletes every model config through the store.
func ClearLLMConfigs(tb testing.TB, s persistence.LLMConfigStore) {
	tb.Helper()
	ctx := persistence.WithMaintenanceOrg(tb.Context(), models.DefaultOrgID)
	configs, err := s.List(ctx)
	if err != nil {
		tb.Fatalf("list model configs: %v", err)
	}
	for _, c := range configs {
		if err := s.Delete(ctx, c.ID); err != nil {
			tb.Fatalf("delete model config %s: %v", c.ID, err)
		}
	}
}

// ClearAgents deletes every unprotected agent definition, including archived ones, through the store.
func ClearAgents(tb testing.TB, s persistence.AgentStore) {
	tb.Helper()
	ctx := persistence.WithMaintenanceOrg(tb.Context(), models.DefaultOrgID)
	agents, err := s.ListIncludingArchived(ctx)
	if err != nil {
		tb.Fatalf("list agents: %v", err)
	}
	for _, a := range agents {
		if a.GeneratedStatus == models.AgentStatusProtected {
			continue
		}
		if err := s.Delete(ctx, a.ID); err != nil {
			tb.Fatalf("delete agent %s: %v", a.ID, err)
		}
	}
}

// OpenBackend opens isolated persistent test storage for startup/restart tests.
// Callers supply a path under testing.TB.TempDir; no connection handles escape.
func OpenBackend(tb testing.TB, path string, broadcaster *events.Broadcaster) persistence.Backend {
	tb.Helper()
	switch driver := Driver(); driver {
	case config.DatabaseDriverSQLite:
		backend, err := sqlite.Open(path, broadcaster)
		if err != nil {
			tb.Fatalf("open test backend: %v", err)
		}
		tb.Cleanup(func() { _ = backend.Close() })
		return backend
	default:
		tb.Fatalf("unsupported %s %q (supported: %s)", DriverEnv, driver, config.DatabaseDriverSQLite)
		return nil
	}
}
