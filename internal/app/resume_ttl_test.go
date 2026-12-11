package app

import (
	"path/filepath"
	"testing"
	"time"

	"xiaoya-ai/internal/config"
)

func controllerWithResumeTTL(t *testing.T, minutes *int) *Controller {
	t.Helper()
	cfgMgr, err := config.Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if _, err := cfgMgr.Update(func(c *config.Config) {
		c.Gemini.ResumeTTLMinutes = minutes
	}); err != nil {
		t.Fatalf("update config: %v", err)
	}
	return &Controller{cfgMgr: cfgMgr}
}

func intPtr(v int) *int { return &v }

func TestFreshResumeHandleTTL(t *testing.T) {
	c := controllerWithResumeTTL(t, nil)
	if got := c.freshResumeHandleLocked(); got != "" {
		t.Fatalf("empty handle: got %q", got)
	}
	c.resumeHandle = "h1"
	c.resumeHandleAt = time.Now()
	if got := c.freshResumeHandleLocked(); got != "h1" {
		t.Fatalf("fresh handle dropped: %q", got)
	}
	c.resumeHandleAt = time.Now().Add(-11 * time.Minute)
	if got := c.freshResumeHandleLocked(); got != "" {
		t.Fatalf("stale handle kept: %q", got)
	}
	if c.resumeHandle != "" {
		t.Fatalf("stale handle not cleared")
	}
	c = controllerWithResumeTTL(t, intPtr(0))
	c.resumeHandle = "h2"
	c.resumeHandleAt = time.Now()
	if got := c.freshResumeHandleLocked(); got != "" {
		t.Fatalf("handle kept with retention disabled: %q", got)
	}
	c = controllerWithResumeTTL(t, intPtr(30))
	c.resumeHandle = "h3"
	c.resumeHandleAt = time.Now().Add(-20 * time.Minute)
	if got := c.freshResumeHandleLocked(); got != "h3" {
		t.Fatalf("handle within configured window dropped: %q", got)
	}
}
