package service

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

type dispatchWakeStore struct {
	persistence.AutomationStore
	polls  atomic.Int32
	resume chan struct{}
}

func (s *dispatchWakeStore) LeaseNextDispatch(ctx context.Context, _ string, _ time.Time, _ time.Duration) (*models.AutomationDispatch, error) {
	if s.polls.Add(1) == 1 {
		select {
		case <-s.resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, nil
}

func (s *dispatchWakeStore) ClaimManualAutomationRun(_ context.Context, _, id string, _ time.Time) ([]models.AutomationInvocation, []models.AutomationDispatch, error) {
	switch id {
	case "failed":
		return nil, nil, persistence.ErrAutomationNotActive
	case "skipped":
		return nil, nil, nil
	}
	return nil, []models.AutomationDispatch{{ID: id}}, nil
}

func TestAutomationManualRunWakesDispatcher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		store := &dispatchWakeStore{resume: make(chan struct{})}
		dispatcher := NewAutomationDispatcher(store, nil, nil)
		svc := NewAutomationLifecycleService(store, nil)
		svc.SetDispatchWake(dispatcher.Wake)
		go dispatcher.run(ctx)
		synctest.Wait()
		require.Equal(t, 1, int(store.polls.Load()))

		// New rows may commit while the dispatcher finishes a previous poll.
		for _, id := range []string{"first", "second"} {
			_, _, err := svc.RunNow(ctx, "project", id)
			require.NoError(t, err)
		}
		close(store.resume)
		synctest.Wait()
		require.Equal(t, 2, int(store.polls.Load()), "burst should trigger one more drain without waiting a second")

		_, _, err := svc.RunNow(ctx, "project", "skipped")
		require.NoError(t, err)
		_, _, err = svc.RunNow(ctx, "project", "failed")
		require.ErrorIs(t, err, persistence.ErrAutomationNotActive)
		synctest.Wait()
		require.Equal(t, 2, int(store.polls.Load()))
		time.Sleep(dispatcher.interval)
		synctest.Wait()
		require.Equal(t, 3, int(store.polls.Load()), "work from other processes still needs periodic polling")
		cancel()
		synctest.Wait()
		dispatcher.Wake()
		synctest.Wait()
		require.Equal(t, 3, int(store.polls.Load()))
	})
}
