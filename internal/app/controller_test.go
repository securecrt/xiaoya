package app

import (
	"testing"
	"time"
)

func TestIdleStatusAt(t *testing.T) {
	now := time.Date(2026, 12, 10, 9, 30, 0, 0, time.Local)

	tests := []struct {
		name          string
		connected     bool
		timeoutSec    int
		lastActivity  time.Time
		playing       bool
		wantRemaining int
		wantHeld      bool
	}{
		{
			name:          "no session",
			connected:     false,
			timeoutSec:    90,
			lastActivity:  now.Add(-time.Minute),
			playing:       true,
			wantRemaining: -1,
			wantHeld:      false,
		},
		{
			name:          "configured timeout counts down",
			connected:     true,
			timeoutSec:    90,
			lastActivity:  now.Add(-12200 * time.Millisecond),
			wantRemaining: 78,
		},
		{
			name:          "playback holds timeout",
			connected:     true,
			timeoutSec:    45,
			lastActivity:  now.Add(-time.Minute),
			playing:       true,
			wantRemaining: 0,
			wantHeld:      true,
		},
		{
			name:          "expired clamps at zero",
			connected:     true,
			timeoutSec:    30,
			lastActivity:  now.Add(-time.Minute),
			wantRemaining: 0,
		},
		{
			name:          "non-positive timeout has no countdown",
			connected:     true,
			timeoutSec:    0,
			lastActivity:  now,
			wantRemaining: -1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := idleStatusAt(now, tt.connected, tt.timeoutSec, tt.lastActivity, "mic", tt.playing)
			if got.TimeoutSec != tt.timeoutSec {
				t.Fatalf("TimeoutSec = %d, want %d", got.TimeoutSec, tt.timeoutSec)
			}
			if got.RemainingSec != tt.wantRemaining {
				t.Fatalf("RemainingSec = %d, want %d", got.RemainingSec, tt.wantRemaining)
			}
			if got.HeldByPlayback != tt.wantHeld {
				t.Fatalf("HeldByPlayback = %v, want %v", got.HeldByPlayback, tt.wantHeld)
			}
			if got.LastActivitySource != "mic" {
				t.Fatalf("LastActivitySource = %q, want mic", got.LastActivitySource)
			}
		})
	}
}

func TestBumpActivityLockedRecordsSource(t *testing.T) {
	c := &Controller{}
	before := time.Now()
	c.bumpActivityLocked("transcript-in")
	after := time.Now()

	if c.lastActivityAt.Before(before) || c.lastActivityAt.After(after) {
		t.Fatalf("lastActivityAt = %v, want between %v and %v", c.lastActivityAt, before, after)
	}
	if c.lastActivitySource != "transcript-in" {
		t.Fatalf("lastActivitySource = %q, want transcript-in", c.lastActivitySource)
	}
}
