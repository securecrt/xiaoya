package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	"xiaoya-ai/internal/config"
	"xiaoya-ai/internal/gemini"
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

// The banner must not outlive the condition it describes: saving
// config clears it even when no session is active to reconnect
// (the reported "错误消不掉" case).
func TestNoteConfigSavedClearsBanner(t *testing.T) {
	c := &Controller{}
	c.setLastErrorLocked("所选音色不适用于当前模型", "wait setupComplete: websocket: close 1007 ...")

	oldCfg := config.DefaultConfig()
	newCfg := oldCfg
	newCfg.Gemini.Model = "gemini-4-live"
	c.noteConfigSavedLocked(oldCfg, newCfg)

	if c.lastError != "" || c.lastErrorDetail != "" {
		t.Fatalf("banner not cleared on config save: %q / %q", c.lastError, c.lastErrorDetail)
	}
}

// A remembered incompatible (model, voice) pair substitutes the
// classic fallback immediately; any other pair dials as configured;
// changing model or voice in config forgets the pair, unrelated
// saves keep it.
func TestVoiceFallbackMemory(t *testing.T) {
	c := &Controller{}
	const model = "gemini-2.5-flash-native-audio-latest"
	const voice = "zh-cn-techagent-1"

	if got, sub := c.effectiveVoiceLocked(model, voice); got != voice || sub {
		t.Fatalf("before discovery: effectiveVoice = %q,%v; want %q,false", got, sub, voice)
	}

	c.rememberVoiceFallbackLocked(model, voice, "raw server text")
	if got, sub := c.effectiveVoiceLocked(model, voice); got != classicFallbackVoice || !sub {
		t.Fatalf("remembered pair: effectiveVoice = %q,%v; want %q,true", got, sub, classicFallbackVoice)
	}
	if got, sub := c.effectiveVoiceLocked("gemini-4-live", voice); got != voice || sub {
		t.Fatalf("different model: effectiveVoice = %q,%v; want %q,false", got, sub, voice)
	}
	if got, sub := c.effectiveVoiceLocked(model, "zh-cn-concierge-1"); got != "zh-cn-concierge-1" || sub {
		t.Fatalf("different voice: effectiveVoice = %q,%v; want configured,false", got, sub)
	}
	// The fallback voice itself never "substitutes" for itself.
	if got, sub := c.effectiveVoiceLocked(model, classicFallbackVoice); got != classicFallbackVoice || sub {
		t.Fatalf("classic voice: effectiveVoice = %q,%v; want %q,false", got, sub, classicFallbackVoice)
	}

	// Unrelated config save keeps the memory.
	oldCfg := config.DefaultConfig()
	oldCfg.Gemini.Model = model
	oldCfg.Gemini.Voice = voice
	newCfg := oldCfg
	newCfg.Audio.Volume++
	c.noteConfigSavedLocked(oldCfg, newCfg)
	if _, sub := c.effectiveVoiceLocked(model, voice); !sub {
		t.Fatal("unrelated config save forgot the incompatible pair")
	}

	// Changing the model forgets it: the new pair gets a fair trial.
	newCfg = oldCfg
	newCfg.Gemini.Model = "gemini-4-live"
	c.noteConfigSavedLocked(oldCfg, newCfg)
	if got, sub := c.effectiveVoiceLocked(model, voice); got != voice || sub {
		t.Fatalf("after model change: effectiveVoice = %q,%v; want %q,false", got, sub, voice)
	}
	if c.voiceFallbackDetail != "" {
		t.Fatalf("fallback detail not forgotten: %q", c.voiceFallbackDetail)
	}

	// Changing the voice forgets it too.
	c.rememberVoiceFallbackLocked(model, voice, "raw")
	newCfg = oldCfg
	newCfg.Gemini.Voice = "Leda"
	c.noteConfigSavedLocked(oldCfg, newCfg)
	if _, sub := c.effectiveVoiceLocked(model, voice); sub {
		t.Fatal("voice change did not forget the incompatible pair")
	}
}

func TestUserFacingError(t *testing.T) {
	voiceErr := &gemini.Error{Kind: gemini.ErrKindVoiceUnavailable, Op: "wait setupComplete",
		Err: errors.New("websocket: close 1007: Requested voice api_name 'zh-cn-techagent-1' is not available")}
	if got := userFacingError(voiceErr); !strings.Contains(got, "音色") || strings.Contains(got, "1007") {
		t.Fatalf("voice error banner = %q, want plain Chinese without raw codes", got)
	}

	authErr := &gemini.Error{Kind: gemini.ErrKindAuth, HTTPStatus: 401, Err: errors.New("bad handshake")}
	if got := userFacingError(authErr); !strings.Contains(got, "API Key") {
		t.Fatalf("auth error banner = %q, want API Key guidance", got)
	}

	// Unknown errors keep their raw text.
	raw := errors.New("something entirely new broke")
	if got := userFacingError(raw); got != raw.Error() {
		t.Fatalf("unknown error banner = %q, want raw %q", got, raw.Error())
	}
	invalid := &gemini.Error{Kind: gemini.ErrKindInvalidRequest, Op: "wait setupComplete",
		Err: errors.New("websocket: close 1007: invalid setup")}
	if got := userFacingError(invalid); got != invalid.Error() {
		t.Fatalf("invalid-request banner = %q, want raw %q", got, invalid.Error())
	}
}
