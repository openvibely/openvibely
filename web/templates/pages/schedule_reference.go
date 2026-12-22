package pages

import (
	"context"
	"time"
)

type scheduleTodayKey struct{}

// WithScheduleToday anchors calendar navigation to the browser's civil date.
// Retain the server location so this does not change schedule execution times.
func WithScheduleToday(ctx context.Context, date string) context.Context {
	today, err := time.ParseInLocation("2006-01-02", date, time.Local)
	if err != nil {
		return ctx
	}
	return context.WithValue(ctx, scheduleTodayKey{}, today)
}

func scheduleReferenceDate(ctx context.Context) time.Time {
	if today, ok := ctx.Value(scheduleTodayKey{}).(time.Time); ok {
		return today
	}
	return time.Now()
}
