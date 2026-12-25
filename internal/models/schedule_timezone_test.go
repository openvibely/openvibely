package models

import "testing"

func TestScheduleZoneName(t *testing.T) {
	for name, want := range map[string]string{
		"/var/db/timezone/zoneinfo/America/New_York": "America/New_York",
		"../usr/share/zoneinfo/Etc/UTC":              "UTC",
		"Europe/London":                              "Europe/London",
		"EST":                                        "", "Local": "", "/etc/localtime": "", "Unknown/Zone": "",
	} {
		if got := scheduleZoneName(name); got != want {
			t.Errorf("scheduleZoneName(%q) = %q, want %q", name, got, want)
		}
	}
}
