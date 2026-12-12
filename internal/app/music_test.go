package app

import (
	"testing"

	"xiaoya-ai/internal/music"
)

func TestStoppedQueueIndex(t *testing.T) {
	cases := []struct {
		name string
		st   music.Status
		idx  int
		ok   bool
	}{
		{"stopped with queue restarts current", music.Status{State: "stopped", QueueIndex: 4, QueueLen: 6}, 4, true},
		{"paused resumes normally", music.Status{State: "paused", QueueIndex: 4, QueueLen: 6}, 0, false},
		{"playing resumes normally", music.Status{State: "playing", QueueIndex: 4, QueueLen: 6}, 0, false},
		{"stopped empty queue", music.Status{State: "stopped", QueueIndex: 0, QueueLen: 0}, 0, false},
		{"index clamped high", music.Status{State: "stopped", QueueIndex: 9, QueueLen: 6}, 5, true},
		{"index clamped low", music.Status{State: "stopped", QueueIndex: -1, QueueLen: 6}, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx, ok := stoppedQueueIndex(tc.st)
			if idx != tc.idx || ok != tc.ok {
				t.Fatalf("stoppedQueueIndex(%+v) = %d,%v want %d,%v", tc.st, idx, ok, tc.idx, tc.ok)
			}
		})
	}
}
