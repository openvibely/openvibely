package persistence

import (
	"context"
	"sync"

	"github.com/openvibely/openvibely/internal/models"
)

// taskLifecycleLock serializes in-process user admission with task cancellation.
// Database transactions protect the durable state; this lock also covers the
// task-ID-only process callback and worker queue operations between transactions.
var taskLifecycleLocks = struct {
	sync.Mutex
	entries map[string]*taskLifecycleLockEntry
}{entries: make(map[string]*taskLifecycleLockEntry)}

type taskLifecycleLockEntry struct {
	sync.Mutex
	users int
}

// LockTaskLifecycle returns a release function for the task's admission gate.
// Entries are removed when no caller holds or waits for the lock.
func LockTaskLifecycle(taskID string) func() {
	taskLifecycleLocks.Lock()
	entry := taskLifecycleLocks.entries[taskID]
	if entry == nil {
		entry = &taskLifecycleLockEntry{}
		taskLifecycleLocks.entries[taskID] = entry
	}
	entry.users++
	taskLifecycleLocks.Unlock()

	entry.Lock()
	return func() {
		entry.Unlock()
		taskLifecycleLocks.Lock()
		entry.users--
		if entry.users == 0 {
			delete(taskLifecycleLocks.entries, taskID)
		}
		taskLifecycleLocks.Unlock()
	}
}

// WithTaskActivationCheck carries the runtime admission check to repositories
// that own the lifecycle lock. The callback must not acquire that lock itself.
func WithTaskActivationCheck(ctx context.Context, check func(string) error) context.Context {
	return context.WithValue(ctx, taskActivationCheckKey{}, check)
}

type taskActivationCheckKey struct{}

// CheckTaskActivation must be called while holding the task lifecycle lock,
// before changing board state or admitting an execution.
func CheckTaskActivation(ctx context.Context, taskID string) error {
	if check, ok := ctx.Value(taskActivationCheckKey{}).(func(string) error); ok {
		return check(taskID)
	}
	return nil
}

// WithTaskAdmissionCallback carries the runtime completion of admission to the
// repository that owns the task lifecycle lock. It must not acquire that lock.
func WithTaskAdmissionCallback(ctx context.Context, admitted func(string)) context.Context {
	return context.WithValue(ctx, taskAdmissionCallbackKey{}, admitted)
}

type taskAdmissionCallbackKey struct{}

// NotifyTaskAdmitted runs after a new execution is committed, before releasing
// the lifecycle lock. Queuing input behind an existing execution is not admission.
func NotifyTaskAdmitted(ctx context.Context, taskID string) {
	if admitted, ok := ctx.Value(taskAdmissionCallbackKey{}).(func(string)); ok {
		admitted(taskID)
	}
}

// SchedulePendingRun preserves the original worker principal when a different
// user attaches a schedule. Submit only after the schedule transaction commits.
type SchedulePendingRun struct {
	TaskID     string
	RunContext context.Context
	Submit     func(models.Task, string)
}
type schedulePendingRunKey struct{}

func WithSchedulePendingRun(ctx context.Context, run SchedulePendingRun) context.Context {
	return context.WithValue(ctx, schedulePendingRunKey{}, run)
}
func PendingRunForSchedule(ctx context.Context, id string) (SchedulePendingRun, bool) {
	run, ok := ctx.Value(schedulePendingRunKey{}).(SchedulePendingRun)
	return run, ok && run.TaskID == id
}
