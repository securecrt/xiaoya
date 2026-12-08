package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultsAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	m, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	cfg := m.Get()
	if cfg.Gemini.Model != "gemini-3.8-live" {
		t.Fatalf("unexpected default model: %s", cfg.Gemini.Model)
	}
	if cfg.Audio.Volume != 160 || cfg.Audio.MicChannel != "avg4" || cfg.Audio.EchoMode != "guard" {
		t.Fatalf("unexpected audio defaults: %+v", cfg.Audio)
	}

	updated, err := m.Update(func(c *Config) {
		c.Gemini.APIKey = "AIzaSyTestKey1234567890"
		c.Audio.Volume = 999 // clamped to 255
		c.Audio.MicGain = 0.2 // clamped to 1.0
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.Audio.Volume != 255 {
		t.Fatalf("expected clamped volume 255, got %d", updated.Audio.Volume)
	}
	if updated.Audio.MicGain != 1.0 {
		t.Fatalf("expected clamped mic gain 1.0, got %v", updated.Audio.MicGain)
	}

	masked := updated.Masked()
	if strings.Contains(masked.Gemini.APIKey, "TestKey") {
		t.Fatalf("API key should be masked, got %s", masked.Gemini.APIKey)
	}

	m2, err := Load(path)
	if err != nil {
		t.Fatalf("Reload failed: %v", err)
	}
	if m2.Get().Gemini.APIKey != "AIzaSyTestKey1234567890" {
		t.Fatalf("persisted API key mismatch: %s", m2.Get().Gemini.APIKey)
	}
}
