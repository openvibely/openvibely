package models

// ScheduleSkip excludes a half-open interval of Unix seconds. An empty ScheduleID
// applies to every schedule in the project, including schedules created later.
type ScheduleSkip struct {
	ScheduleID string `json:"schedule_id"`
	StartAt    int64  `json:"start_at"`
	EndAt      int64  `json:"end_at"`
	Restored   bool   `json:"restored,omitempty"`
	// Aggregate calendars map project blackouts to each visible schedule ID.
	ProjectWide bool `json:"project_wide,omitempty"`
}

type ScheduleSkipChange struct {
	Skip    ScheduleSkip `json:"skip"`
	Present bool         `json:"present"`
}

type ScheduleCalendarState struct {
	// ProjectSkips preserves project-wide intervals for every editable project in
	// an aggregate calendar, including projects with no schedules or exclusions.
	// Card status continues to use the schedule-scoped Skips entries.
	ProjectSkips map[string][]ScheduleSkip `json:"project_skips,omitempty"`
	// ProjectPauses maps schedule IDs to the owning project pause start (Unix seconds).
	// It is populated for aggregate calendars; Paused remains the all-project flag.
	ProjectPauses map[string]int64 `json:"project_pauses,omitempty"`
	Paused        bool             `json:"paused"`
	Skips         []ScheduleSkip   `json:"skips"`
}

type ScheduleCalendarAction struct {
	ProjectActions map[string]ScheduleCalendarAction `json:"project_actions,omitempty"`
	Action         string                            `json:"action"`
	ScheduleIDs    []string                          `json:"schedule_ids,omitempty"`
	Skips          []ScheduleSkip                    `json:"skips,omitempty"`
	Changes        []ScheduleSkipChange              `json:"changes,omitempty"`
}
