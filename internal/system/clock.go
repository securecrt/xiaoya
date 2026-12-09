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

// WaitClockTrusted polls until the wall clock becomes trusted, stop is closed,
// or maxWait elapses (measured on the monotonic clock). Returns whether the
// clock is trusted upon return.
func WaitClockTrusted(stop <-chan struct{}, poll, maxWait time.Duration) bool {
	deadline := time.Now().Add(maxWait)
	for !ClockTrusted(time.Now()) {
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-stop:
			return ClockTrusted(time.Now())
		case <-time.After(poll):
		}
	}
	return true
}
