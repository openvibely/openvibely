package models

import (
	"os"
	"strings"
	"time"
)

// ServerScheduleTimezone returns an IANA name, or empty to keep server-local
// behavior. A current offset or abbreviation cannot identify future DST rules.
func ServerScheduleTimezone() string {
	name := time.Local.String()
	if name == "Local" {
		// Unix and macOS commonly link /etc/localtime to a zoneinfo file.
		name, _ = os.Readlink("/etc/localtime")
	}
	return scheduleZoneName(name)
}

func scheduleZoneName(name string) string {
	if _, zone, ok := strings.Cut(name, "/zoneinfo/"); ok {
		name = zone
	}
	if name == "UTC" || name == "Etc/UTC" {
		return "UTC"
	}
	if !strings.Contains(name, "/") || strings.HasPrefix(name, "posix/") || strings.HasPrefix(name, "right/") {
		return ""
	}
	if _, err := time.LoadLocation(name); err != nil {
		return ""
	}
	return name
}
