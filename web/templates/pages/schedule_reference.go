package pages

import (
	"context"
	"time"

	"github.com/openvibely/openvibely/internal/models"
)

type scheduleTodayKey struct{}
type scheduleZoneKey struct{}

func scheduleRequestedZone(ctx context.Context) string {
	z, _ := ctx.Value(scheduleZoneKey{}).(string)
	return z
}

// WithScheduleToday anchors calendar navigation to the browser's civil date.
func WithScheduleToday(ctx context.Context, date string, zone ...string) context.Context {
	loc := time.Local
	if len(zone) > 0 && zone[0] != "" {
		ctx = context.WithValue(ctx, scheduleZoneKey{}, zone[0])
		if parsed, err := models.ScheduleLocation(zone[0]); err == nil {
			loc = parsed
		}
	}
	today, err := time.ParseInLocation("2006-01-02", date, loc)
	if err != nil {
		if loc == time.Local {
			return ctx
		}
		today = time.Now().In(loc)
	}
	return context.WithValue(ctx, scheduleTodayKey{}, today)
}

func scheduleReferenceDate(ctx context.Context) time.Time {
	if today, ok := ctx.Value(scheduleTodayKey{}).(time.Time); ok {
		return today
	}
	return time.Now()
}
