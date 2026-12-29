package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// ScheduleActionErrorKind identifies failures that chat surfaces format differently.
type ScheduleActionErrorKind string

const (
	ScheduleActionReferenceError ScheduleActionErrorKind = "reference"
	ScheduleActionTimeError      ScheduleActionErrorKind = "time"
	ScheduleActionRepeatError    ScheduleActionErrorKind = "repeat"
	ScheduleActionDaysError      ScheduleActionErrorKind = "days"
	ScheduleActionIntervalError  ScheduleActionErrorKind = "interval"
	ScheduleActionPersistError   ScheduleActionErrorKind = "persist"
)

// ScheduleActionError preserves structured failure details for surface wrappers.
type ScheduleActionError struct {
	Kind  ScheduleActionErrorKind
	Value string
	Err   error
}

func (e *ScheduleActionError) Unwrap() error { return e.Err }

func (e *ScheduleActionError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Value
}

// ScheduleActionResult is the shared mutation outcome formatted by each chat surface.
type ScheduleActionResult struct {
	Task     *models.Task
	Schedule *models.Schedule
	Changes  []string
	Warnings []error
}

// ScheduleActionService owns schedule mutation semantics shared by runtime
// tools and browser forms. Transports parse and render their own shapes; this
// service persists schedules and applies linked task lifecycle side effects.
type ScheduleActionService struct {
	taskRepo     persistence.TaskStore
	scheduleRepo persistence.ScheduleStore
	workerSvc    *WorkerService
}

// CreateScheduleForTaskRequest is the normalized low-level schedule creation
// contract used after each surface has parsed its own input format. It persists
// only the schedule row; higher-level create methods apply linked task effects.
type CreateScheduleForTaskRequest struct {
	LocalTime           string
	Timezone            string
	TaskID              string
	RunAt               time.Time
	RepeatType          models.RepeatType
	RepeatInterval      int
	ClearContextOnStart *bool
}

// CreateAbsoluteScheduleForTaskRequest is the browser-form creation contract:
// the form has already parsed an absolute local datetime into RunAt.
type CreateAbsoluteScheduleForTaskRequest struct {
	LocalTime              string
	Timezone               string
	ProjectID              string
	TaskID                 string
	RunAt                  time.Time
	RepeatType             models.RepeatType
	RepeatInterval         int
	ClearContextOnStart    *bool
	AgentDefinitionPresent bool
	AgentDefinitionID      *string
}

// ModifyAbsoluteScheduleRequest is the browser-form update contract: the form
// replaces the schedule timing with an absolute RunAt value rather than the
// runtime-tool HH:MM grammar.
type ModifyAbsoluteScheduleRequest struct {
	// The form left timing untouched, even if a drag changed it before the service read.
	SettingsOnly               bool
	ExplicitStart              bool
	CadenceOnly                bool
	TimezoneWithUnchangedStart bool
	LocalTime                  string
	Timezone                   string
	ProjectID                  string
	ScheduleID                 string
	RunAt                      time.Time
	RepeatType                 models.RepeatType
	RepeatInterval             int
	ClearContextOnStart        *bool
	AgentDefinitionPresent     bool
	AgentDefinitionID          *string
}

type scheduleTaskLifecycleOptions struct {
	ScheduleCreated        bool
	ResetTerminal          bool
	RequireEnabledSchedule bool
}

func NewScheduleActionService(taskRepo persistence.TaskStore, scheduleRepo persistence.ScheduleStore, workerSvc ...*WorkerService) *ScheduleActionService {
	svc := &ScheduleActionService{taskRepo: taskRepo, scheduleRepo: scheduleRepo}
	if len(workerSvc) > 0 {
		svc.workerSvc = workerSvc[0]
	}
	return svc
}

func (s *ScheduleActionService) CreateForTask(ctx context.Context, req CreateScheduleForTaskRequest) (*models.Schedule, error) {
	if s.scheduleRepo == nil {
		return nil, fmt.Errorf("schedule repository not available")
	}
	if _, err := models.ScheduleLocation(req.Timezone); err != nil {
		return nil, err
	}
	interval := req.RepeatInterval
	if interval == 0 {
		interval = 1
	}
	if err := models.ValidateScheduleRepeatInterval(interval); err != nil {
		return nil, err
	}
	clearContext := true
	if req.ClearContextOnStart != nil {
		clearContext = *req.ClearContextOnStart
	}
	schedule := &models.Schedule{
		TaskID:              req.TaskID,
		Timezone:            req.Timezone,
		LocalTime:           req.LocalTime,
		RunAt:               req.RunAt,
		RepeatType:          req.RepeatType,
		RepeatInterval:      interval,
		Enabled:             true,
		ClearContextOnStart: clearContext,
	}
	// Serialize the queue handoff with Stop and manual admission. A task
	// already claimed by a worker will no longer be pending in the transaction.
	if s.workerSvc != nil {
		unlock := persistence.LockTaskLifecycle(req.TaskID)
		defer unlock()
		if s.workerSvc.hasPendingTask(req.TaskID) {
			task, err := s.taskRepo.GetByID(ctx, req.TaskID)
			if err != nil {
				return nil, err
			}
			if task != nil && task.Category == models.CategoryActive && task.Status == models.StatusPending && !task.LegacySwarmParent() && !task.SharedWorker() {
				runCtx, err := s.workerSvc.runPrincipalContext(persistence.WithServerMaintenance(context.Background()), *task)
				if err != nil {
					return nil, err
				}
				ctx = persistence.WithSchedulePendingRun(ctx, persistence.SchedulePendingRun{TaskID: task.ID, RunContext: runCtx, Submit: s.workerSvc.SubmitReserved})
			}
		}
	}
	// ScheduleRepo.Create owns the lower-level initial NextRun rule: absent
	// NextRun starts at RunAt so past recurring schedules are due immediately.
	if err := s.scheduleRepo.Create(ctx, schedule); err != nil {
		return nil, err
	}
	return schedule, nil
}

func (s *ScheduleActionService) CreateAbsoluteForTask(ctx context.Context, req CreateAbsoluteScheduleForTaskRequest) (*ScheduleActionResult, error) {
	task, err := s.resolveTask(ctx, req.ProjectID, req.TaskID, "")
	if err != nil {
		return nil, actionError(ScheduleActionReferenceError, "", err)
	}
	result := &ScheduleActionResult{Task: task}
	schedule, err := s.CreateForTask(ctx, CreateScheduleForTaskRequest{
		TaskID:              task.ID,
		Timezone:            req.Timezone,
		LocalTime:           req.LocalTime,
		RunAt:               req.RunAt,
		RepeatType:          req.RepeatType,
		RepeatInterval:      req.RepeatInterval,
		ClearContextOnStart: req.ClearContextOnStart,
	})
	if err != nil {
		return result, actionError(ScheduleActionPersistError, "", err)
	}
	result.Schedule = schedule
	if err := s.applyPrimaryAgentAssignment(ctx, task, req.AgentDefinitionPresent, req.AgentDefinitionID); err != nil {
		return result, actionError(ScheduleActionPersistError, "", err)
	}
	s.applyScheduleTaskLifecycle(ctx, result, scheduleTaskLifecycleOptions{
		ScheduleCreated: true, ResetTerminal: schedule.RepeatType == models.RepeatOnce && schedule.NextRun != nil,
	})
	return result, nil
}

func (s *ScheduleActionService) ModifyAbsolute(ctx context.Context, req ModifyAbsoluteScheduleRequest) (*ScheduleActionResult, error) {
	schedule, task, err := s.resolveSchedule(ctx, req.ProjectID, req.ScheduleID, "", "")
	if err != nil {
		return nil, actionError(ScheduleActionReferenceError, "", err)
	}
	result := &ScheduleActionResult{Task: task, Schedule: schedule}

	if err := models.ValidateScheduleRepeatInterval(req.RepeatInterval); err != nil {
		return result, actionError(ScheduleActionIntervalError, fmt.Sprintf("%d", req.RepeatInterval), err)
	}
	if _, err := models.ScheduleLocation(req.Timezone); err != nil {
		return result, actionError(ScheduleActionTimeError, "", fmt.Errorf("Invalid timezone %q", req.Timezone))
	}
	timingChanged := req.ExplicitStart || schedule.LocalTime != req.LocalTime || schedule.Timezone != req.Timezone || !schedule.RunAt.Equal(req.RunAt) || schedule.RepeatType != req.RepeatType
	intervalChanged := schedule.RepeatInterval != req.RepeatInterval
	timingChanged = timingChanged || (req.RepeatType != models.RepeatOnce && intervalChanged)
	if req.ClearContextOnStart != nil {
		schedule.ClearContextOnStart = *req.ClearContextOnStart
	}
	result.Changes = []string{"absolute_form"}
	if req.SettingsOnly || (!timingChanged && !intervalChanged) {
		// A drag may have committed since resolveSchedule. Never write the
		// previously read next run or occurrence moves for a settings edit.
		if req.ClearContextOnStart != nil {
			err = s.scheduleRepo.UpdateClearContextOnStart(ctx, schedule.ID, task.ID, *req.ClearContextOnStart)
		}
	} else {
		now := time.Now()
		proposed := *schedule
		proposed.Timezone, proposed.LocalTime, proposed.RunAt = req.Timezone, req.LocalTime, req.RunAt
		proposed.RepeatType, proposed.RepeatInterval = req.RepeatType, req.RepeatInterval
		if timingChanged {
			startEdited := req.ExplicitStart || !(req.CadenceOnly || req.TimezoneWithUnchangedStart)
			proposed = proposed.ResolveTimingEdit(*schedule, startEdited, now)
			if proposed.RepeatType == models.RepeatOnce {
				if err := validateOneTimeRunAt(proposed.RunAt, now); err != nil {
					return result, err
				}
			}
		}
		*schedule = proposed
		err = s.scheduleRepo.UpdateForTask(ctx, schedule, task.ID)
	}
	if err != nil {
		return result, actionError(ScheduleActionPersistError, "", err)
	}
	if err := s.applyPrimaryAgentAssignment(ctx, task, req.AgentDefinitionPresent, req.AgentDefinitionID); err != nil {
		return result, actionError(ScheduleActionPersistError, "", err)
	}
	s.applyScheduleTaskLifecycle(ctx, result, scheduleTaskLifecycleOptions{
		ResetTerminal: schedule.NextRun != nil,
	})
	return result, nil
}

// Toggle atomically flips a schedule's enabled state within its linked task's
// ownership boundary. Pausing leaves the occurrence untouched; resuming only
// repairs stale recurring occurrences and never calls ComputeNextRun for a
// one-time schedule.
func (s *ScheduleActionService) Toggle(ctx context.Context, projectID, scheduleID string) (*ScheduleActionResult, error) {
	schedule, task, err := s.resolveSchedule(ctx, projectID, scheduleID, "", "")
	if err != nil {
		return nil, actionError(ScheduleActionReferenceError, "", err)
	}
	result := &ScheduleActionResult{Task: task, Schedule: schedule}

	updated, err := s.scheduleRepo.ToggleEnabledForTask(ctx, schedule.ID, task.ID)
	if err != nil {
		return result, actionError(ScheduleActionPersistError, "", err)
	}
	if updated == nil {
		current, lookupErr := s.scheduleRepo.GetByID(ctx, schedule.ID)
		if lookupErr != nil {
			return result, actionError(ScheduleActionPersistError, "", lookupErr)
		}
		if current == nil || current.TaskID != task.ID {
			return result, actionError(ScheduleActionReferenceError, "", fmt.Errorf("schedule %s not found", schedule.ID))
		}
		if !current.Enabled && current.RepeatType == models.RepeatOnce && current.NextRun == nil {
			return result, actionError(ScheduleActionTimeError, "", fmt.Errorf("one-time schedule has already run; supply a new time before resuming"))
		}
		return result, actionError(ScheduleActionPersistError, "", fmt.Errorf("schedule changed while toggling"))
	}
	result.Schedule = updated
	if updated.Enabled {
		if err := s.refreshScheduleNextRun(ctx, updated, task.ID); err != nil {
			return result, actionError(ScheduleActionPersistError, "", err)
		}
		if updated.Enabled && updated.NextRun != nil {
			s.applyScheduleTaskLifecycle(ctx, result, scheduleTaskLifecycleOptions{
				ResetTerminal:          true,
				RequireEnabledSchedule: true,
			})
		}
	}
	return result, nil
}

func (s *ScheduleActionService) refreshScheduleNextRun(ctx context.Context, schedule *models.Schedule, taskID string) error {
	if schedule == nil || !schedule.Enabled || schedule.RepeatType == models.RepeatOnce {
		return nil
	}
	now := time.Now()
	if schedule.NextRun != nil && !schedule.NextRun.Before(now) {
		return nil
	}
	nextRun, err := s.scheduleRepo.AdvanceRecurringIfCurrent(ctx, *schedule, now)
	if err != nil {
		return err
	}
	if nextRun != nil {
		schedule.NextRun = nextRun
		return nil
	}
	current, err := s.scheduleRepo.GetByID(ctx, schedule.ID)
	if err != nil {
		return err
	}
	if current == nil || current.TaskID != taskID {
		return fmt.Errorf("schedule %s no longer belongs to task %s", schedule.ID, taskID)
	}
	*schedule = *current
	return nil
}

func (s *ScheduleActionService) Create(ctx context.Context, projectID string, req ScheduleTaskRequest) (*ScheduleActionResult, error) {
	task, err := s.resolveTask(ctx, projectID, req.TaskID, req.Title)
	if err != nil {
		return nil, actionError(ScheduleActionReferenceError, "", err)
	}
	result := &ScheduleActionResult{Task: task}
	hour, minute, err := parseScheduleActionTime(req.Time)
	if err != nil {
		return result, actionError(ScheduleActionTimeError, req.Time, err)
	}
	repeatType, known := scheduleActionRepeatType(req.Repeat, true)
	if !known {
		return result, actionError(ScheduleActionRepeatError, req.Repeat, fmt.Errorf("unknown repeat type %q", req.Repeat))
	}
	if repeatType == models.RepeatWeekly && len(req.Days) > 0 {
		if err := validateScheduleActionWeekdays(req.Days); err != nil {
			return result, actionError(ScheduleActionDaysError, strings.Join(req.Days, ","), err)
		}
	}
	interval := 1
	if req.Interval > 0 {
		interval = req.Interval
	}
	if err := models.ValidateScheduleRepeatInterval(interval); err != nil {
		return result, actionError(ScheduleActionIntervalError, fmt.Sprintf("%d", interval), err)
	}
	loc, err := models.ScheduleLocation(req.Timezone)
	if err != nil {
		return result, actionError(ScheduleActionTimeError, "", fmt.Errorf("Invalid timezone %q", req.Timezone))
	}
	now := time.Now().In(loc)
	runAt, err := scheduleActionRunAt(now, hour, minute, repeatType, interval, req)
	if err != nil {
		return result, err
	}
	schedule, err := s.CreateForTask(ctx, CreateScheduleForTaskRequest{
		TaskID:              task.ID,
		Timezone:            req.Timezone,
		LocalTime:           models.ScheduleLocalTime(repeatType, fmt.Sprintf("%02d:%02d", hour, minute), runAt.In(loc)),
		RunAt:               runAt.UTC(),
		RepeatType:          repeatType,
		RepeatInterval:      interval,
		ClearContextOnStart: req.ClearContextOnStart,
	})
	if err != nil {
		return result, actionError(ScheduleActionPersistError, "", err)
	}
	result.Schedule = schedule
	s.applyScheduleTaskLifecycle(ctx, result, scheduleTaskLifecycleOptions{
		ScheduleCreated: true, ResetTerminal: repeatType == models.RepeatOnce,
	})
	return result, nil
}

func validateOneTimeRunAt(runAt, now time.Time) error {
	if !runAt.After(now) {
		return actionError(ScheduleActionTimeError, "", fmt.Errorf("Run at must be in the future. Check the date and AM/PM."))
	}
	return nil
}

func (s *ScheduleActionService) Modify(ctx context.Context, projectID string, req ModifyScheduleRequest) (*ScheduleActionResult, error) {
	schedule, task, err := s.resolveSchedule(ctx, projectID, req.ScheduleID, req.TaskID, req.Title)
	if err != nil {
		return nil, actionError(ScheduleActionReferenceError, "", err)
	}
	result := &ScheduleActionResult{Task: task, Schedule: schedule}

	original := *schedule
	changes := make([]string, 0, 6)
	timeChanged := false
	var hour, minute int
	if req.Time != "" {
		hour, minute, err = parseScheduleActionTime(req.Time)
		if err != nil {
			return result, actionError(ScheduleActionTimeError, req.Time, err)
		}
	}
	repeatType := schedule.RepeatType
	if req.Repeat != "" {
		var known bool
		repeatType, known = scheduleActionRepeatType(req.Repeat, false)
		if !known {
			return result, actionError(ScheduleActionRepeatError, req.Repeat, fmt.Errorf("unknown repeat type %q", req.Repeat))
		}
	}
	if req.Interval != nil {
		if err := models.ValidateScheduleRepeatInterval(*req.Interval); err != nil {
			return result, actionError(ScheduleActionIntervalError, fmt.Sprintf("%d", *req.Interval), err)
		}
	}
	weekdayChanged := len(req.Days) > 0 && repeatType == models.RepeatWeekly
	if weekdayChanged {
		if err := validateScheduleActionWeekdays(req.Days); err != nil {
			return result, actionError(ScheduleActionDaysError, strings.Join(req.Days, ","), err)
		}
	}

	timezoneChanged := req.Timezone != "" && req.Timezone != schedule.Timezone
	convertingToOnce := repeatType == models.RepeatOnce && original.RepeatType != models.RepeatOnce
	if convertingToOnce && req.Time == "" && original.NextRun == nil {
		return result, actionError(ScheduleActionTimeError, "", fmt.Errorf("recurring schedule has no upcoming run; supply a time when converting to once"))
	}
	now := time.Now()
	if timezoneChanged {
		if _, err := models.ScheduleLocation(req.Timezone); err != nil {
			return result, actionError(ScheduleActionTimeError, "", fmt.Errorf("Invalid timezone %q", req.Timezone))
		}
		schedule.Timezone = req.Timezone
		changes = append(changes, "timezone→"+req.Timezone)
		timeChanged = true
	}
	if req.Time != "" || weekdayChanged || (timezoneChanged && original.RepeatType == models.RepeatOnce && repeatType != models.RepeatOnce) {
		oldLocal := original.WallAnchor()
		// Convert the upcoming occurrence in its original zone. The series
		// anchor can be historical, and the new zone may be on another date.
		useUpcomingDate := req.Time != "" && !weekdayChanged && repeatType != models.RepeatOnce &&
			((repeatType.IsCalendarRepeat() && original.RepeatType != repeatType) || len(original.OccurrenceMoves) > 0)
		if original.NextRun != nil && convertingToOnce {
			oldLocal = original.NextRun.In(original.Location())
		} else if original.NextRun != nil && useUpcomingDate {
			// An explicit time resets the pending move. Use its original
			// recurrence date, including when the move crossed midnight.
			unmoved := original.WithCadence(original.RepeatType, original.RepeatInterval, now)
			oldLocal = unmoved.RunAt.In(original.Location())
		}
		if req.Time == "" {
			hour, minute = oldLocal.Hour(), oldLocal.Minute()
		}
		// Resolve only the final date. The original date may have a different DST gap.
		loc := schedule.Location()
		if weekdayChanged {
			target, _ := scheduleActionWeekday(req.Days[0]) // validated above
			if req.Time == "" && timezoneChanged && original.RepeatType != models.RepeatOnce {
				schedule.OccurrenceMoves = original.WithRecurringTimezone(schedule.Timezone, now).OccurrenceMoves
			}
			pending := schedule.OccurrenceMoves
			if req.Time != "" {
				pending = nil // An explicit time replaces the pending move on the chosen day.
			}
			schedule.RunAt = nextScheduleActionWeekday(now.In(loc), oldLocal, target, hour, minute, pending).UTC()
			changes = append(changes, "days→"+req.Days[0])
		} else {
			wall := time.Date(oldLocal.Year(), oldLocal.Month(), oldLocal.Day(), hour, minute, 0, 0, time.UTC)
			schedule.RunAt = models.ResolveScheduleWallTime(wall, loc).UTC()
		}
		schedule.LocalTime = models.ScheduleLocalTime(repeatType, fmt.Sprintf("%02d:%02d", hour, minute), schedule.RunAt.In(loc))
		if req.Time != "" {
			changes = append(changes, "time→"+req.Time)
		}
		timeChanged = true
	}
	if req.Repeat != "" {
		schedule.RepeatType = repeatType
		changes = append(changes, fmt.Sprintf("repeat→%s", req.Repeat))
		timeChanged = true
	}
	if req.Interval != nil {
		schedule.RepeatInterval = *req.Interval
		changes = append(changes, fmt.Sprintf("interval→%d", *req.Interval))
		timeChanged = true
	}
	if timeChanged {
		if weekdayChanged && req.Time == "" {
			// The named weekday supplies a new anchor without resetting its move.
			*schedule = schedule.WithMatchingMoves(schedule.OccurrenceMoves, now)
		} else if req.Time != "" && original.RepeatType == models.RepeatMonthly && repeatType == models.RepeatMonthly {
			*schedule = schedule.WithMonthlyClock(original, now)
		} else {
			*schedule = schedule.ResolveTimingEdit(original, req.Time != "", now)
		}
		if repeatType == models.RepeatOnce {
			if err := validateOneTimeRunAt(schedule.RunAt, now); err != nil {
				return result, err
			}
		}
	}
	if req.Enabled != nil {
		schedule.Enabled = *req.Enabled
		changes = append(changes, fmt.Sprintf("enabled→%t", *req.Enabled))
	}
	if req.ClearContextOnStart != nil {
		schedule.ClearContextOnStart = *req.ClearContextOnStart
		changes = append(changes, fmt.Sprintf("clear_context_on_start→%t", *req.ClearContextOnStart))
	}
	result.Changes = changes
	if len(changes) == 0 {
		return result, nil
	}
	applyEnabled := func() error {
		updated, err := s.scheduleRepo.SetEnabledForTask(ctx, schedule.ID, task.ID, *req.Enabled)
		if err != nil {
			return actionError(ScheduleActionPersistError, "", err)
		}
		if updated == nil {
			current, lookupErr := s.scheduleRepo.GetByID(ctx, schedule.ID)
			if lookupErr != nil {
				return actionError(ScheduleActionPersistError, "", lookupErr)
			}
			if current == nil || current.TaskID != task.ID {
				return actionError(ScheduleActionReferenceError, "", fmt.Errorf("schedule %s not found", schedule.ID))
			}
			if *req.Enabled && current.RepeatType == models.RepeatOnce && current.NextRun == nil {
				return actionError(ScheduleActionTimeError, "", fmt.Errorf("one-time schedule has already run; supply a new time before resuming"))
			}
			return actionError(ScheduleActionPersistError, "", fmt.Errorf("schedule changed while updating enabled state"))
		}
		schedule = updated
		result.Schedule = schedule
		if schedule.Enabled {
			if err := s.refreshScheduleNextRun(ctx, schedule, task.ID); err != nil {
				return actionError(ScheduleActionPersistError, "", err)
			}
		}
		return nil
	}
	if timeChanged {
		if err := s.scheduleRepo.UpdateForTask(ctx, schedule, task.ID); err != nil {
			return result, actionError(ScheduleActionPersistError, "", err)
		}
		if req.Enabled != nil {
			if err := applyEnabled(); err != nil {
				return result, err
			}
		}
	} else if req.Enabled != nil {
		if err := applyEnabled(); err != nil {
			return result, err
		}
		if req.ClearContextOnStart != nil {
			if err := s.scheduleRepo.UpdateClearContextOnStart(ctx, schedule.ID, task.ID, *req.ClearContextOnStart); err != nil {
				return result, actionError(ScheduleActionPersistError, "", err)
			}
			schedule.ClearContextOnStart = *req.ClearContextOnStart
		}
	} else if req.ClearContextOnStart != nil {
		if err := s.scheduleRepo.UpdateClearContextOnStart(ctx, schedule.ID, task.ID, *req.ClearContextOnStart); err != nil {
			return result, actionError(ScheduleActionPersistError, "", err)
		}
		schedule.ClearContextOnStart = *req.ClearContextOnStart
	}
	if schedule.NextRun != nil && (timeChanged || (req.Enabled != nil && *req.Enabled) || (task.Category == models.CategoryChat && schedule.Enabled)) {
		lifecycleOptions := scheduleTaskLifecycleOptions{ResetTerminal: true}
		if req.Enabled != nil && *req.Enabled {
			lifecycleOptions.RequireEnabledSchedule = true
		}
		s.applyScheduleTaskLifecycle(ctx, result, lifecycleOptions)
	}
	return result, nil
}

func (s *ScheduleActionService) Delete(ctx context.Context, projectID string, req DeleteScheduleRequest) (*ScheduleActionResult, error) {
	schedule, task, err := s.resolveSchedule(ctx, projectID, req.ScheduleID, req.TaskID, req.Title)
	if err != nil {
		return nil, actionError(ScheduleActionReferenceError, "", err)
	}
	result := &ScheduleActionResult{Task: task, Schedule: schedule}
	if err := s.scheduleRepo.Delete(ctx, schedule.ID); err != nil {
		return result, actionError(ScheduleActionPersistError, "", err)
	}
	// Deletion decides the destination atomically with the outstanding run.
	current, err := s.taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		result.Warnings = append(result.Warnings, err)
	} else if current != nil {
		result.Task = current
	}
	return result, nil
}

func (s *ScheduleActionService) applyPrimaryAgentAssignment(ctx context.Context, task *models.Task, present bool, agentDefinitionID *string) error {
	if !present {
		return nil
	}
	if s.taskRepo == nil {
		return fmt.Errorf("task repository not configured")
	}
	if err := s.taskRepo.UpdateAgentDefinition(ctx, task.ID, agentDefinitionID); err != nil {
		return err
	}
	task.AgentDefinitionID = agentDefinitionID
	return nil
}

func (s *ScheduleActionService) applyScheduleTaskLifecycle(ctx context.Context, result *ScheduleActionResult, opts scheduleTaskLifecycleOptions) {
	if result == nil || result.Task == nil || s.taskRepo == nil {
		return
	}
	task := result.Task
	if task.Category == models.CategoryChat && (result.Schedule == nil || !result.Schedule.Enabled) {
		return
	}
	categoryChanged := false
	// Scheduling a conversation opts it into the ordinary worker execution path.
	if task.Category == models.CategoryChat {
		// Check schedule presence in the same transaction as the conversion.
		if err := s.taskRepo.UpdateCategory(persistence.WithTaskVisibilitySelection(ctx, task), task.ID, models.CategoryScheduled); err != nil {
			result.Warnings = append(result.Warnings, err)
		} else {
			task.Category = models.CategoryScheduled
			categoryChanged = true
		}
	} else if opts.ScheduleCreated {
		// The schedule insert owns the category. A second write here could
		// undo a concurrent deletion of the last schedule.
		current, err := s.taskRepo.GetByID(ctx, task.ID)
		if err != nil {
			result.Warnings = append(result.Warnings, err)
			return
		}
		if current == nil {
			return
		}
		categoryChanged = task.Category != current.Category
		result.Task, task = current, current
		if task.Category != models.CategoryScheduled {
			return
		}
	}
	// Attaching or editing a schedule must not reset an outstanding run.
	if task.Status == models.StatusRunning || task.Status == models.StatusQueued {
		return
	}
	shouldResetStatus := task.Status != models.StatusPending && (opts.ResetTerminal || categoryChanged)
	if opts.ScheduleCreated && shouldResetStatus {
		opts.RequireEnabledSchedule = true
	}
	scheduleEligible := false
	if opts.RequireEnabledSchedule {
		scheduleID := ""
		if result.Schedule != nil {
			scheduleID = result.Schedule.ID
		}
		if scheduleID == "" {
			result.Warnings = append(result.Warnings, fmt.Errorf("scheduled lifecycle reset requires a schedule"))
		} else {
			// Run the schedule guard even when the task is already pending. A
			// successful resume must clear stale cancellation intent without
			// allowing a paused schedule to do so.
			updated, err := s.taskRepo.SetPendingIfNotRunningOrQueuedForEnabledSchedule(ctx, task.ID, scheduleID)
			if err != nil {
				result.Warnings = append(result.Warnings, err)
			} else if updated {
				scheduleEligible = true
				if task.Status != models.StatusPending {
					task.Status = models.StatusPending
				}
			}
		}
	} else if shouldResetStatus {
		// A follow-up may have queued since the initial task read.
		updated, err := s.taskRepo.SetPendingIfNotRunningOrQueued(ctx, task.ID)
		if err != nil {
			result.Warnings = append(result.Warnings, err)
		} else if updated {
			task.Status = models.StatusPending
		}
	}
	if task.Category == models.CategoryScheduled && task.Status == models.StatusPending && s.workerSvc != nil {
		if !opts.RequireEnabledSchedule || scheduleEligible {
			s.workerSvc.ClearCancellationRequested(task.ID)
		}
	}
}

func (s *ScheduleActionService) resolveTask(ctx context.Context, projectID, taskID, title string) (*models.Task, error) {
	return ResolveTaskReference(ctx, s.taskRepo, projectID, taskID, title, TaskReferenceResolutionOptions{
		AllowUnscopedProject: true,
	})
}

func (s *ScheduleActionService) resolveSchedule(ctx context.Context, projectID, scheduleID, taskID, title string) (*models.Schedule, *models.Task, error) {
	if s.scheduleRepo == nil {
		return nil, nil, fmt.Errorf("schedule repository not available")
	}
	if scheduleID = strings.TrimSpace(scheduleID); scheduleID != "" {
		schedule, err := s.scheduleRepo.GetByID(ctx, scheduleID)
		if err != nil {
			return nil, nil, fmt.Errorf("error looking up schedule %s: %w", scheduleID, err)
		}
		if schedule == nil {
			return nil, nil, fmt.Errorf("schedule %s not found", scheduleID)
		}
		if s.taskRepo == nil {
			return nil, nil, fmt.Errorf("task repository not configured")
		}
		task, err := s.taskRepo.GetByID(ctx, schedule.TaskID)
		if err != nil || task == nil {
			return nil, nil, fmt.Errorf("task for schedule %s not found", scheduleID)
		}
		if projectID != "" && task.ProjectID != projectID {
			return nil, nil, fmt.Errorf("schedule %s belongs to a different project", scheduleID)
		}
		return schedule, task, nil
	}
	task, err := s.resolveTask(ctx, projectID, taskID, title)
	if err != nil {
		return nil, nil, err
	}
	schedules, err := s.scheduleRepo.ListByTask(ctx, task.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("error listing schedules for task %s: %w", task.ID, err)
	}
	if len(schedules) == 0 {
		return nil, nil, fmt.Errorf("no schedules found for task %q", task.Title)
	}
	return &schedules[0], task, nil
}

func parseScheduleActionTime(raw string) (int, int, error) {
	if len(raw) != 5 || raw[2] != ':' || raw[0] < '0' || raw[0] > '9' || raw[1] < '0' || raw[1] > '9' || raw[3] < '0' || raw[3] > '9' || raw[4] < '0' || raw[4] > '9' {
		return 0, 0, fmt.Errorf("invalid time %q: expected HH:MM (00:00-23:59)", raw)
	}
	hour := int(raw[0]-'0')*10 + int(raw[1]-'0')
	minute := int(raw[3]-'0')*10 + int(raw[4]-'0')
	if hour > 23 || minute > 59 {
		return 0, 0, fmt.Errorf("invalid time %q: expected HH:MM (00:00-23:59)", raw)
	}
	return hour, minute, nil
}

func scheduleActionRepeatType(raw string, allowDefault bool) (models.RepeatType, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "once":
		return models.RepeatOnce, true
	case "daily":
		return models.RepeatDaily, true
	case "weekly":
		return models.RepeatWeekly, true
	case "monthly":
		return models.RepeatMonthly, true
	case "hours", "hourly":
		return models.RepeatHours, true
	case "minutes":
		return models.RepeatMinutes, true
	case "seconds":
		return models.RepeatSeconds, true
	case "":
		return models.RepeatOnce, allowDefault
	default:
		return models.RepeatDaily, false
	}
}

func validateScheduleActionWeekdays(days []string) error {
	if len(days) > 1 {
		return fmt.Errorf("weekly schedules support only one weekly day; create separate weekly schedules for multiple days")
	}
	for _, day := range days {
		if _, ok := scheduleActionWeekday(day); !ok {
			return fmt.Errorf("unknown weekly day %q: expected sun, mon, tue, wed, thu, fri, or sat", day)
		}
	}
	return nil
}

func scheduleActionWeekday(day string) (time.Weekday, bool) {
	switch strings.ToLower(strings.TrimSpace(day)) {
	case "sun":
		return time.Sunday, true
	case "mon":
		return time.Monday, true
	case "tue":
		return time.Tuesday, true
	case "wed":
		return time.Wednesday, true
	case "thu":
		return time.Thursday, true
	case "fri":
		return time.Friday, true
	case "sat":
		return time.Saturday, true
	default:
		return 0, false
	}
}

func scheduleActionRunAt(now time.Time, hour, minute int, repeatType models.RepeatType, interval int, req ScheduleTaskRequest) (time.Time, error) {
	// Do calendar arithmetic before resolving the wall time so DST gaps move forward.
	date := strings.ToLower(strings.TrimSpace(req.Date))
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	switch date {
	case "", "today":
	case "tomorrow":
		day = day.AddDate(0, 0, 1)
	case "yesterday":
		day = day.AddDate(0, 0, -1)
	default:
		parsed, err := time.Parse(time.DateOnly, date)
		if err != nil {
			return time.Time{}, actionError(ScheduleActionTimeError, "", fmt.Errorf("Expected a date in YYYY-MM-DD format, today, tomorrow or yesterday."))
		}
		day = parsed
	}
	if repeatType == models.RepeatWeekly && len(req.Days) > 0 {
		target, _ := scheduleActionWeekday(req.Days[0])
		if date != "" && day.Weekday() != target {
			return time.Time{}, actionError(ScheduleActionTimeError, "", fmt.Errorf("Start date must match the selected weekday."))
		}
		day = day.AddDate(0, 0, (int(target-day.Weekday())+7)%7)
	}
	wall := day.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
	runAt := models.ResolveScheduleWallTime(wall, now.Location())
	if date != "" || runAt.After(now) {
		return runAt, validateOneTimeRunAt(runAt, now)
	}
	if repeatType == models.RepeatOnce {
		return models.ResolveScheduleWallTime(wall.AddDate(0, 0, 1), now.Location()), nil
	}
	anchor := models.Schedule{RunAt: runAt, LocalTime: models.ScheduleLocalTime(repeatType, wall.Format("15:04"), runAt), Timezone: req.Timezone, RepeatType: repeatType, RepeatInterval: interval}
	next := anchor.ComputeNextRun(now)
	if next == nil {
		return time.Time{}, actionError(ScheduleActionTimeError, "", fmt.Errorf("Cannot calculate the next run."))
	}
	return *next, nil
}

func (r *ScheduleActionResult) CreationMessage(days []string) string {
	repeat := FormatRepeatPattern(r.Schedule.RepeatType, r.Schedule.RepeatInterval)
	if r.Schedule.RepeatType == models.RepeatWeekly && len(days) > 0 {
		repeat += " on " + strings.Join(days, ", ")
	}
	when := r.Schedule.RunAt.In(r.Schedule.Location())
	zone := r.Schedule.Timezone
	if zone == "" {
		zone = "server local"
	}
	return fmt.Sprintf("Scheduled task %q [TASK_ID:%s] at %s (%s). First run %s (%s).",
		r.Task.Title, r.Task.ID, r.Schedule.WallAnchor().Format("15:04"), repeat, when.Format("2006-01-02 15:04:05 MST"), zone)
}

func nextScheduleActionWeekday(now, start time.Time, target time.Weekday, hour, minute int, moves map[int64]int64) time.Time {
	// Compare calendar dates so a timezone edit preserves the original start day.
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	first := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	if first.After(day) {
		day = first
	}
	offset := int(target-day.Weekday()+7) % 7
	wall := time.Date(day.Year(), day.Month(), day.Day()+offset, hour, minute, 0, 0, time.UTC)
	next := models.ResolveScheduleWallTime(wall, now.Location())
	if !next.After(now) {
		next = models.ResolveScheduleWallTime(wall.AddDate(0, 0, 7), now.Location())
	}
	// Keep the earliest matching slot whose replacement is still pending,
	// even when the drag crossed a date boundary. WithMatchingMoves then
	// filters the series and calculates the next actual execution.
	for original, moved := range moves {
		if moved <= now.Unix() || original >= next.Unix() {
			continue
		}
		slot := time.Unix(original, 0).In(now.Location())
		if slot.Weekday() != target {
			continue
		}
		date := time.Date(slot.Year(), slot.Month(), slot.Day(), hour, minute, 0, 0, time.UTC)
		if !date.Before(first) && models.ResolveScheduleWallTime(date, now.Location()).Equal(slot) {
			next = slot
		}
	}
	return next
}

func actionError(kind ScheduleActionErrorKind, value string, err error) error {
	return &ScheduleActionError{Kind: kind, Value: value, Err: err}
}
