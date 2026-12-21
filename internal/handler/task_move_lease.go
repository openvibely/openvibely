package handler

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
)

const taskMoveTTL = 90 * time.Second

// Each server reserves its own task ID in the same map used by explicit Delete.
// A retry can reuse a transfer ID, so each attempt gets a separate token.
type taskMoveLease struct {
	token         string
	importProject string
	mu            sync.Mutex
	timer         *time.Timer
	active        int
	closed        bool
}

func (h *Handler) acquireMove(id, importProject string, ttl time.Duration) (string, error) {
	l := &taskMoveLease{token: generateSessionID(), importProject: importProject}
	if _, busy := h.taskTransfers.LoadOrStore(id, l); busy {
		return "", statusErr(http.StatusConflict, "A task transfer or deletion is in progress")
	}
	if ttl > 0 {
		l.mu.Lock()
		l.arm(h, id, ttl)
		l.mu.Unlock()
	}
	return l.token, nil
}

// A timer that was already firing when renewed cannot close its replacement.
func (l *taskMoveLease) arm(h *Handler, id string, ttl time.Duration) {
	if l.timer != nil {
		l.timer.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(ttl, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.timer == timer {
			l.close(h, id)
		}
	})
	l.timer = timer
}

func (l *taskMoveLease) close(h *Handler, id string) {
	l.closed = true
	if l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
	if l.active == 0 {
		h.taskTransfers.CompareAndDelete(id, l)
	}
}

func (h *Handler) lockMoveLease(a taskMoveArgs) (*taskMoveLease, error) {
	v, _ := h.taskTransfers.Load(a.TaskID)
	l, ok := v.(*taskMoveLease)
	if !ok || l.token != a.Lease {
		return nil, statusErr(http.StatusConflict, "Transfer expired. Retry the server switch.")
	}
	l.mu.Lock()
	if l.closed || l.importProject != a.ImportProjectID {
		l.mu.Unlock()
		return nil, statusErr(http.StatusConflict, "Transfer expired. Retry the server switch.")
	}
	return l, nil
}

// Keep the task reserved until an in-flight owner operation unwinds even
// if its coordinator disconnects or cancels the request in the meantime.
func (h *Handler) pinMove(a taskMoveArgs) (func(), error) {
	l, err := h.lockMoveLease(a)
	if err != nil {
		return nil, err
	}
	l.active++
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.active--
		if l.closed && l.active == 0 {
			h.taskTransfers.CompareAndDelete(a.TaskID, l)
		}
	}, nil
}

type moveGrant struct {
	ConversationMoves bool   `json:",omitempty"`
	LeaseID           string `remote:"raw"`
	ProjectID         string `json:",omitempty"`
}

// On retry the destination task may already exist. Reserve it by task ID
// before resolving the repository, then bind the lease to its stored project.
var actReserveMoveRetry = defineAction("task.move.reserve_retry", taskMoveOwner, func(h *Handler, ctx context.Context, a taskMoveArgs) (moveGrant, error) {
	token, err := h.acquireMove(a.TaskID, "", taskMoveTTL)
	if err != nil {
		return moveGrant{}, err
	}
	l, err := h.lockMoveLease(taskMoveArgs{TaskID: a.TaskID, Lease: token})
	if err != nil {
		return moveGrant{}, err
	}
	defer l.mu.Unlock()
	task, err := h.taskRepo.GetThreadRenderMetadata(ctx, a.TaskID)
	if err != nil || task == nil {
		l.close(h, a.TaskID)
		if err != nil {
			return moveGrant{}, err
		}
		return moveGrant{}, statusErr(http.StatusConflict, "Destination task changed during retry")
	}
	if err := h.requireActionProject(ctx, task.ProjectID, authz.Edit); err != nil {
		l.close(h, a.TaskID)
		return moveGrant{}, err
	}
	l.importProject = task.ProjectID
	return moveGrant{ConversationMoves: true, LeaseID: token, ProjectID: task.ProjectID}, nil
})

// An incoming task may not exist yet. Authorize its destination project and
// reject a collision with a task belonging to a different project.
func moveLeaseOwner(h *Handler, ctx context.Context, a taskMoveArgs) (string, authz.Permission, error) {
	if a.ImportProjectID == "" {
		return taskMoveOwner(h, ctx, a)
	}
	if !remoteid.IsEntityID(a.TaskID) {
		return "", "", statusErr(http.StatusBadRequest, "Invalid incoming task ID")
	}
	return editProject(h, ctx, a.ImportProjectID)
}

var actAcquireMove = defineAction("task.move.acquire", moveLeaseOwner, func(h *Handler, ctx context.Context, a taskMoveArgs) (moveGrant, error) {
	if a.ImportProjectID != "" {
		task, err := h.taskRepo.GetByID(ctx, a.TaskID)
		if err != nil {
			return moveGrant{}, err
		}
		// Reject a stale checkout before freezing the source. The importer
		// repeats this check against the actual snapshot before writing the task.
		if task == nil && a.ConversationOnly {
			project, err := h.projectRepo.GetByID(ctx, a.ImportProjectID)
			if err != nil {
				return moveGrant{}, err
			}
			if project == nil || project.RepoPath == "" {
				return moveGrant{}, statusErr(http.StatusConflict, "Destination has no repository checkout")
			}
			branch := service.TaskWorktreeBranch(&models.Task{ID: a.TaskID, Title: a.ConversationTitle})
			if err := checkConversationDestination(ctx, project.RepoPath, service.TaskWorktreePath(project.RepoPath, a.TaskID), branch); err != nil {
				return moveGrant{}, statusErr(http.StatusConflict, err.Error())
			}
		}
		if task != nil && task.ProjectID != a.ImportProjectID {
			return moveGrant{}, statusErr(http.StatusConflict, "Task belongs to a different project")
		}
	}
	token, err := h.acquireMove(a.TaskID, a.ImportProjectID, taskMoveTTL)
	return moveGrant{ConversationMoves: true, LeaseID: token}, err
})
var actRenewMove = defineAction("task.move.renew", moveLeaseOwner, func(h *Handler, ctx context.Context, a taskMoveArgs) (struct{}, error) {
	l, err := h.lockMoveLease(a)
	if err != nil {
		return struct{}{}, err
	}
	defer l.mu.Unlock()
	l.arm(h, a.TaskID, taskMoveTTL)
	return struct{}{}, nil
})
var actReleaseMove = defineAction("task.move.release", moveLeaseOwner, func(h *Handler, ctx context.Context, a taskMoveArgs) (struct{}, error) {
	l, err := h.lockMoveLease(a)
	if err != nil {
		return struct{}{}, err
	}
	defer l.mu.Unlock()
	l.close(h, a.TaskID)
	return struct{}{}, nil
})

func (h *Handler) reserveMove(ctx context.Context, id string, remoteSource bool) (context.Context, moveGrant, func(), error) {
	a := taskMoveArgs{TaskID: id}
	if !remoteSource {
		token, err := h.acquireMove(id, "", 0)
		if err != nil {
			return ctx, moveGrant{}, nil, err
		}
		a.Lease = token
		return ctx, moveGrant{ConversationMoves: true, LeaseID: token}, func() {
			if l, e := h.lockMoveLease(a); e == nil {
				l.close(h, id)
				l.mu.Unlock()
			}
		}, nil
	}
	return h.reserveExpiringMove(ctx, a)
}

func (h *Handler) reserveExpiringMove(ctx context.Context, a taskMoveArgs) (context.Context, moveGrant, func(), error) {
	grant, err := actAcquireMove(h, ctx, a)
	if err != nil {
		return ctx, moveGrant{}, nil, err
	}
	a.Lease = grant.LeaseID
	run, release := h.maintainMove(ctx, a)
	return run, grant, release, nil
}

func (h *Handler) maintainMove(ctx context.Context, a taskMoveArgs) (context.Context, func()) {
	run, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(taskMoveTTL / 3)
		defer ticker.Stop()
		for {
			select {
			case <-run.Done():
				return
			case <-ticker.C:
				check, stop := context.WithTimeout(run, taskMoveTTL/3)
				_, err := actRenewMove(h, check, a)
				stop()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	return run, func() {
		cancel()
		<-done
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		_, _ = actReleaseMove(h, cleanup, a) // Unreachable owners expire the reservation.
	}
}
