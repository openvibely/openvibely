package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
)

func (h *Handler) validateDetailCategory(ctx context.Context, task *models.Task, dest models.TaskCategory) error {
	if task.Location() == dest {
		return nil
	}
	switch dest {
	case models.CategoryActive:
		return h.requireModels(ctx)
	case models.CategoryScheduled:
		schedules, err := h.scheduleRepo.ListByTask(ctx, task.ID)
		if err != nil {
			return err
		}
		if len(schedules) == 0 {
			return statusErr(http.StatusBadRequest, "Add a schedule first")
		}
	case models.CategoryBacklog, models.CategoryCompleted, models.LocationArchive, models.LocationTrash:
	default:
		return statusErr(http.StatusBadRequest, "invalid category")
	}
	return nil
}

func (h *Handler) moveDetailCategory(ctx context.Context, task *models.Task, dest models.TaskCategory) error {
	ctx = persistence.WithTaskVisibilitySelection(ctx, task)
	var err error
	switch {
	case task.Location() == dest:
		return nil
	case dest == models.CategoryActive:
		err = h.taskSvc.QueueTaskFromDetails(ctx, task)
	case dest == models.LocationTrash:
		err = h.taskSvc.TrashTask(ctx, task.ID)
	case task.Hidden():
		err = h.taskSvc.MoveHiddenTask(ctx, task.ID, dest)
	case dest == models.LocationArchive:
		err = h.taskSvc.ArchiveTask(ctx, task.ID)
	default:
		err = h.taskSvc.UpdateCategory(ctx, task.ID, dest)
	}
	if errors.Is(err, service.ErrTaskVisibilityChanged) || errors.Is(err, persistence.ErrTaskEditConflict) ||
		errors.Is(err, persistence.ErrActiveLaneTaskChanged) || errors.Is(err, service.ErrTaskHidden) || errors.Is(err, persistence.ErrActiveLaneLifecycleOwned) {
		return statusErr(http.StatusConflict, persistence.ErrTaskEditConflict.Error())
	}
	return err
}
