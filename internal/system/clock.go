package system

import "time"

// minTrustedYear is the earliest wall-clock year considered NTP-synced on
// RTC-less embedded boards whose factory clock boots in 2019.
const minTrustedYear = 2025

// ClockTrusted reports whether t reflects a sane, NTP-synced wall clock rather
// than an uninitialized RTC-less boot timestamp.
func ClockTrusted(t time.Time) bool {
	return t.Year() >= minTrustedYear
}
