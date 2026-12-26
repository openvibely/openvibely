package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

func TestProjectComputerReadLocks(t *testing.T) {
	for _, tc := range []string{"desktop", "lifecycle", "startup", "cancel", "available"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var gate sync.RWMutex
				var desktop sync.Mutex
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc == "lifecycle" {
					gate.Lock()
				} else {
					desktop.Lock()
				}
				switch tc {
				case "cancel":
					time.AfterFunc(time.Second, cancel)
				case "available":
					time.AfterFunc(time.Second, desktop.Unlock)
				}
				start := time.Now()
				tryGate, release := gate.TryRLock, gate.RUnlock
				if tc == "startup" {
					tryGate, release = gate.TryLock, gate.Unlock
				}
				err := lockComputerRead(ctx, tryGate, release, &desktop)
				switch tc {
				case "available":
					require.NoError(t, err)
					desktop.Unlock()
					gate.RUnlock()
				case "cancel":
					require.ErrorIs(t, err, context.Canceled)
					require.Equal(t, time.Second, time.Since(start))
					desktop.Unlock()
				default:
					require.ErrorIs(t, err, persistence.ErrComputerBusy)
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.Equal(t, 30*time.Second, time.Since(start))
					if tc == "lifecycle" {
						gate.Unlock()
					} else {
						desktop.Unlock()
					}
				}
				require.True(t, gate.TryLock())
				gate.Unlock()
				require.True(t, desktop.TryLock())
				desktop.Unlock()
			})
		})
	}
}

type readSetupStore struct {
	persistence.ProjectComputerStore
	released bool
}

func (s *readSetupStore) Reserve(ctx context.Context, id, owner string) error {
	time.Sleep(10 * time.Second)
	return ctx.Err()
}
func (s *readSetupStore) Get(ctx context.Context, id string) (*models.ProjectComputer, error) {
	return &models.ProjectComputer{Enabled: true, Provider: "local"}, nil
}
func (s *readSetupStore) Release(ctx context.Context, id, owner string) error {
	s.released = true
	return ctx.Err()
}

type stalledReadProvisioner struct{ fakeComputerProvisioner }

func (*stalledReadProvisioner) Resolve(ctx context.Context, id string) (ComputerConnection, error) {
	<-ctx.Done()
	return ComputerConnection{}, ctx.Err()
}

func TestProjectComputerReadConnectionCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &readSetupStore{}
		svc := ProjectComputerService{repo: store, provisioner: &stalledReadProvisioner{}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		time.AfterFunc(12*time.Second, cancel)
		_, err := svc.prepareComputerRead(ctx, "project", "owner", false)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 12*time.Second, time.Since(start))
		require.True(t, store.released)
	})
}

func TestProjectComputerReadConnectionTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, reserved := range []bool{false, true} {
			store := &readSetupStore{}
			svc := ProjectComputerService{repo: store, provisioner: &stalledReadProvisioner{}}
			start := time.Now()
			_, err := svc.prepareComputerRead(t.Context(), "project", "owner", reserved)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorContains(t, err, "connection setup timed out")
			require.Equal(t, 30*time.Second, time.Since(start))
			require.Equal(t, !reserved, store.released)
		}
	})
}

func TestProjectComputerReadRoutes(t *testing.T) {
	var probes atomic.Int32
	_, svc, p, task := computerParityFixture(t, func(w http.ResponseWriter, r *http.Request) {
		// Force the first read through startup, then serve the second warm.
		if r.URL.Path == "/health" && probes.Add(1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/native-files") {
			io.WriteString(w, "1\tcontents\n")
			return
		}
		io.WriteString(w, "{}")
	})
	ctx := testOrgContext(t)
	require.NoError(t, svc.SetToolTarget(ctx, p.ID, "computer"))
	tools := svc.runtimeTools(ctx, p.ID, task.ID)
	require.NotNil(t, tools)
	for _, tc := range []struct{ name, input string }{
		{"read_file", `{"file_path":"note"}`},
		{"computer_files", `{"operation":"read_file","input":{"file_path":"note"}}`},
	} {
		out, handled, bad, err := tools.Executor(ctx, tc.name, json.RawMessage(tc.input))
		require.NoError(t, err)
		require.True(t, handled)
		require.False(t, bad)
		require.Equal(t, "1\tcontents\n", out)
	}
}
