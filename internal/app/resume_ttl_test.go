package app

import (
	"testing"
	"time"
)

func TestFreshResumeHandleTTL(t *testing.T) {
	c := &Controller{}
	if got := c.freshResumeHandleLocked(); got != "" {
		t.Fatalf("empty handle: got %q", got)
	}
	c.resumeHandle = "h1"
	c.resumeHandleAt = time.Now()
	if got := c.freshResumeHandleLocked(); got != "h1" {
		t.Fatalf("fresh handle dropped: %q", got)
	}
	c.resumeHandleAt = time.Now().Add(-resumeHandleTTL - time.Second)
	if got := c.freshResumeHandleLocked(); got != "" {
		t.Fatalf("stale handle kept: %q", got)
	}
	if c.resumeHandle != "" {
		t.Fatalf("stale handle not cleared")
	}
}
