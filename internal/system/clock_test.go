package system

import (
	"testing"
	"time"
)

func TestClockTrusted(t *testing.T) {
	if ClockTrusted(time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("2019 boot clock should not be trusted")
	}
	if !ClockTrusted(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)) {
		t.Fatal("2026 clock should be trusted")
	}
}

func TestWaitClockTrustedReturnsImmediatelyOnTrustedClock(t *testing.T) {
	stop := make(chan struct{})
	if !WaitClockTrusted(stop, 10*time.Millisecond, 50*time.Millisecond) {
		t.Fatal("expected WaitClockTrusted to succeed on host clock")
	}
}
