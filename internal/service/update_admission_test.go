package service

import (
	"context"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/update"
)

func TestUpdateDrainGatesSchedulerAutomationAndRecoveryPaths(t *testing.T) {
	tracker := update.NewWorkTracker()
	tracker.Close()
	scheduler := &SchedulerService{updateTracker: tracker}
	scheduler.checkDueTasks(context.Background())
	dispatcher := &AutomationDispatcher{updateTracker: tracker}
	if dispatched, err := dispatcher.DispatchOne(context.Background()); err != nil || dispatched {
		t.Fatalf("dispatcher = %v, %v", dispatched, err)
	}
	reconciler := &AutomationReconciler{updateTracker: tracker}
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("reconciler = %v", err)
	}
	if got := tracker.Active(); got.Total() != 0 {
		t.Fatalf("active = %#v", got)
	}
}

func TestUpdateDrainLeavesWorkerTaskDurablyQueuedUntilAdmissionReopens(t *testing.T) {
	tracker := update.NewWorkTracker()
	tracker.Close()
	worker := NewWorkerService(nil, 1, nil)
	worker.SetUpdateWorkTracker(tracker)
	worker.SetAdmissionGate(tracker.Admit)
	worker.Start(context.Background())
	defer worker.Stop()
	task := models.Task{ID: "task-1", ProjectID: "project-1", Title: "queued", Category: models.CategoryActive, Status: models.StatusPending}
	worker.Submit(task)
	time.Sleep(10 * time.Millisecond)
	worker.mu.Lock()
	queued := len(worker.queue)
	pending := worker.pending[task.ID]
	worker.mu.Unlock()
	if queued != 1 || !pending || worker.TotalRunning() != 0 {
		t.Fatalf("queued=%d pending=%v running=%d", queued, pending, worker.TotalRunning())
	}
}

func TestAdmittedFollowupAcquiresCapacityAfterLocalPause(t *testing.T) {
	tracker := update.NewWorkTracker()
	worker := NewWorkerService(nil, 1, nil)
	worker.SetUpdateWorkTracker(tracker)
	worker.SetAdmissionGate(tracker.Admit)
	ctx := context.Background()
	if err := worker.AcquireWorkerSlots(ctx, "busy-project", "busy-model"); err != nil {
		t.Fatal(err)
	}
	done, err := tracker.Start(update.WorkTask)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	// The HTTP send has reserved admission, but has not acquired a worker yet.
	tracker.SetAdmissionGate(func() bool { return false })
	waitCtx, cancel := context.WithTimeout(tracker.AdmittedContext(ctx), 3*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		err := worker.AcquireWorkerSlots(waitCtx, "followup-project", "followup-model")
		if err == nil {
			worker.ReleaseWorkerSlots("followup-project", "followup-model")
		}
		done()
		finished <- err
	}()
	select {
	case err := <-finished:
		t.Fatalf("accepted follow-up bypassed occupied capacity: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	worker.ReleaseWorkerSlots("busy-project", "busy-model")
	if err := <-finished; err != nil {
		t.Fatalf("accepted follow-up could not drain after Local was disabled: %v", err)
	}
	if tracker.Active().Total() != 0 || worker.TotalRunning() != 0 {
		t.Fatalf("drain leaked work or capacity: active=%v running=%d", tracker.Active(), worker.TotalRunning())
	}
	if _, err := tracker.Start(update.WorkTask); err == nil {
		t.Fatal("new work admitted while Local is disabled")
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"new work", ctx},
		{"other tracker", update.NewWorkTracker().AdmittedContext(ctx)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blockedCtx, stop := context.WithTimeout(tc.ctx, 25*time.Millisecond)
			defer stop()
			if err := worker.AcquireWorkerSlots(blockedCtx, "new-project", "new-model"); err != context.DeadlineExceeded {
				t.Fatalf("unadmitted acquisition = %v", err)
			}
		})
	}
}
