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
	if cfg.Audio.Volume != 170 {
		t.Fatalf("unexpected audio defaults: %+v", cfg.Audio)
	}
	if !cfg.WakeWord.Enabled {
		t.Fatalf("wake word should default to enabled")
	}

	updated, err := m.Update(func(c *Config) {
		c.Gemini.APIKey = "AIzaSyTestKey1234567890"
		c.Audio.Volume = 999 // clamped to 255
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.Audio.Volume != 255 {
		t.Fatalf("expected clamped volume 255, got %d", updated.Audio.Volume)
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

func TestAudioNormalize(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Audio.WakeSocket == "" ||
		cfg.Audio.MixerControl != "AD82584F Master" || cfg.Audio.PrerollSeedMs != 800 {
		t.Fatalf("defaults %+v", cfg.Audio)
	}
	cfg.Audio.MixerControl = "Master" // stock-era name migrates
	cfg.Audio.PrerollSeedMs = 5000
	cfg.normalize()
	if cfg.Audio.MixerControl != "AD82584F Master" || cfg.Audio.PrerollSeedMs != 1000 {
		t.Fatalf("normalize %+v", cfg.Audio)
	}
}

func TestResumeTTLMinutesDefaultZeroAndClamp(t *testing.T) {
	cfg := DefaultConfig()
	if got := cfg.Gemini.ResumeTTLMinutesOrDefault(); got != 10 {
		t.Fatalf("default resume TTL = %d, want 10", got)
	}
	zero := 0
	cfg.Gemini.ResumeTTLMinutes = &zero
	cfg.normalize()
	if got := cfg.Gemini.ResumeTTLMinutesOrDefault(); got != 0 {
		t.Fatalf("explicit zero resume TTL = %d, want 0 (disabled)", got)
	}
	cfg.Gemini.ResumeTTLMinutes = nil
	cfg.normalize()
	if got := cfg.Gemini.ResumeTTLMinutesOrDefault(); got != 10 {
		t.Fatalf("unset resume TTL = %d, want default 10", got)
	}
	over := 999
	cfg.Gemini.ResumeTTLMinutes = &over
	cfg.normalize()
	if got := cfg.Gemini.ResumeTTLMinutesOrDefault(); got != 120 {
		t.Fatalf("over-range resume TTL = %d, want clamp 120", got)
	}
}

func TestBluetoothDefaultsOffAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	m, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if m.Get().Bluetooth.Enabled {
		t.Fatalf("bluetooth should default to off")
	}
	if _, err := m.Update(func(c *Config) {
		c.Bluetooth.Enabled = true
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	reloaded, err := Load(path)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if !reloaded.Get().Bluetooth.Enabled {
		t.Fatalf("bluetooth enabled should persist across reload")
	}
}
