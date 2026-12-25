package pages

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
)

func TestScheduleBrowserDateAnchorsWeekAndNavigation(t *testing.T) {
	// The browser is still Saturday while a UTC host is already Sunday.
	ctx := WithScheduleToday(context.Background(), "2026-12-26")
	reference := scheduleReferenceDate(ctx)
	if reference.Location() != time.Local {
		t.Fatal("calendar reference changed schedule location")
	}
	for _, tc := range []struct {
		offset int
		start  string
	}{{-1, "2026-12-13"}, {0, "2026-12-20"}, {1, "2026-12-27"}} {
		days := buildWeekTimeline(tc.offset, reference)
		if got := days[0].Date.Format("2006-01-02"); got != tc.start {
			t.Fatalf("offset %d: got %s, want %s", tc.offset, got, tc.start)
		}
		if got := getStartOfWeek(tc.offset, reference).Format("2006-01-02"); got != tc.start {
			t.Fatalf("occurrence range starts at %s, want %s", got, tc.start)
		}
	}
	var out bytes.Buffer
	if err := ScheduleContent(&models.Project{ID: "test"}, nil, 0, nil, nil).Render(ctx, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`data-calendar-today="2026-12-26"`, `data-calendar-day="2026-12-20"`, `data-calendar-day="2026-12-26"`, `week=-1&amp;calendar_today=2026-12-26`, `week=1&amp;calendar_today=2026-12-26`, `project_id=test&amp;calendar_today=2026-12-26`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing browser-relative calendar markup %s", want)
		}
	}
	sunday := scheduleReferenceDate(WithScheduleToday(context.Background(), "2026-12-27"))
	if got := getStartOfWeek(0, sunday).Format("2006-01-02"); got != "2026-12-27" {
		t.Fatalf("Sunday rollover: %s", got)
	}
}

func TestScheduleBrowserDateRejectsInvalidValues(t *testing.T) {
	for _, date := range []string{"", "2026-02-30", "not-a-date", "2026-12-26<script>"} {
		ctx := context.Background()
		if got := WithScheduleToday(ctx, date); got != ctx {
			t.Errorf("accepted invalid date %q", date)
		}
	}
}
