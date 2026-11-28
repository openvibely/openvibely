package models

import "fmt"

// FormatRepeatPattern returns a human-readable string for a schedule's repeat configuration.
func FormatRepeatPattern(repeatType RepeatType, interval int) string {
	switch repeatType {
	case RepeatOnce:
		return "once"
	case RepeatSeconds:
		if interval == 1 {
			return "every second"
		}
		return fmt.Sprintf("every %d seconds", interval)
	case RepeatMinutes:
		if interval == 1 {
			return "every minute"
		}
		return fmt.Sprintf("every %d minutes", interval)
	case RepeatHours:
		if interval == 1 {
			return "every hour"
		}
		return fmt.Sprintf("every %d hours", interval)
	case RepeatDaily:
		if interval == 1 {
			return "daily"
		}
		return fmt.Sprintf("every %d days", interval)
	case RepeatWeekly:
		if interval == 1 {
			return "weekly"
		}
		return fmt.Sprintf("every %d weeks", interval)
	case RepeatMonthly:
		if interval == 1 {
			return "monthly"
		}
		return fmt.Sprintf("every %d months", interval)
	default:
		return string(repeatType)
	}
}
