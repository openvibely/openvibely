package models

import "testing"

func TestFormatRepeatPattern(t *testing.T) {
	tests := []struct {
		repeatType RepeatType
		interval   int
		expected   string
	}{
		{RepeatOnce, 1, "once"},
		{RepeatOnce, 3, "once"},
		{RepeatType("unknown"), 1, "unknown"},
		{RepeatSeconds, 1, "every second"},
		{RepeatSeconds, 30, "every 30 seconds"},
		{RepeatMinutes, 1, "every minute"},
		{RepeatMinutes, 5, "every 5 minutes"},
		{RepeatHours, 1, "every hour"},
		{RepeatHours, 2, "every 2 hours"},
		{RepeatDaily, 1, "daily"},
		{RepeatDaily, 3, "every 3 days"},
		{RepeatWeekly, 1, "weekly"},
		{RepeatWeekly, 2, "every 2 weeks"},
		{RepeatMonthly, 1, "monthly"},
		{RepeatMonthly, 6, "every 6 months"},
	}

	for _, tc := range tests {
		result := FormatRepeatPattern(tc.repeatType, tc.interval)
		if result != tc.expected {
			t.Errorf("FormatRepeatPattern(%s, %d) = %q, expected %q", tc.repeatType, tc.interval, result, tc.expected)
		}
	}
}
