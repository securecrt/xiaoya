package app

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xiaoya-ai/internal/config"
	"xiaoya-ai/internal/gemini"
)

func frameWithIndex(i int) []byte {
	f := make([]byte, 1280) // 40 ms of 16 kHz s16 mono
	binary.LittleEndian.PutUint32(f, uint32(i))
	return f
}

func TestPrerollBufferOrderingAndCap(t *testing.T) {
	var b prerollBuffer
	for i := 0; i < 200; i++ { // 8 s into a 5 s cap
		b.push(frameWithIndex(i))
	}
	if b.bytes > prerollMaxBytes {
		t.Fatalf("bytes = %d, cap %d", b.bytes, prerollMaxBytes)
	}
	if b.dropped != 75 {
		t.Fatalf("dropped = %d, want 75", b.dropped)
	}
	frames := b.drain()
	if len(frames) != 125 {
		t.Fatalf("frames = %d, want 125", len(frames))
	}
	for i, f := range frames {
		if got := int(binary.LittleEndian.Uint32(f)); got != i+75 {
			t.Fatalf("frame %d index = %d, want %d (order/oldest-drop broken)", i, got, i+75)
		}
	}
	if b.len() != 0 || b.bytes != 0 {
		t.Fatal("drain did not empty the buffer")
	}
}

func TestPrerollFlushRecordsLatencyAndDisarms(t *testing.T) {
	c := &Controller{preroll: &prerollBuffer{}}
	c.mu.Lock()
	tr := c.beginLatencyTraceLocked("wake", time.Now().Add(-2*time.Second))
	_ = tr
	c.mu.Unlock()
	for i := 0; i < 25; i++ { // 1 s
		c.preroll.push(frameWithIndex(i))
	}
	c.mu.Lock()
	c.flushPrerollLocked(nil)
	c.mu.Unlock()
	if c.preroll != nil {
		t.Fatal("flush did not disarm pre-roll")
	}
	if c.lastLatency.BufferedMs != 1000 || c.lastLatency.BufferedFrames != 25 {
		t.Fatalf("buffered = %dms/%df, want 1000ms/25f", c.lastLatency.BufferedMs, c.lastLatency.BufferedFrames)
	}
	if c.lastLatency.PrerollFlushMs < 1900 || c.lastLatency.MicOpenMs != c.lastLatency.PrerollFlushMs {
		t.Fatalf("flush/mic-open = %d/%d, want ~2000 and equal", c.lastLatency.PrerollFlushMs, c.lastLatency.MicOpenMs)
	}
}

func TestPrerollDiscardOnFailure(t *testing.T) {
	c := &Controller{preroll: &prerollBuffer{}}
	c.mu.Lock()
	c.beginLatencyTraceLocked("wake", time.Now())
	c.mu.Unlock()
	c.preroll.push(frameWithIndex(0))
	c.mu.Lock()
	c.discardPrerollLocked()
	c.mu.Unlock()
	if c.preroll != nil {
		t.Fatal("discard did not disarm pre-roll")
	}
	if c.lastLatency.BufferedFrames != 1 || c.lastLatency.PrerollFlushMs != -1 {
		t.Fatalf("discard latency = %+v, want 1 frame and no flush", c.lastLatency)
	}
}

func TestFormatSessionLatency(t *testing.T) {
	l := newSessionLatency("wake", time.Now())
	l.PreconnectMs = 3
	l.ConnectMs = 812
	l.DialMs = 430
	l.SetupMs = 370
	l.SetupBytes = 24123
	l.ConnectAttempts = 1
	l.SetupCompleteMs = 815
	l.BufferedMs = 1200
	l.BufferedFrames = 30
	line := formatSessionLatency(l, "")
	for _, want := range []string{"source=wake", "connect=812ms", "dial=430ms", "setup=370ms", "setup_bytes=24123", "buffered=1200ms/30f", "transcript=n/a"} {
		if !strings.Contains(line, want) {
			t.Fatalf("line %q missing %q", line, want)
		}
	}
	if got := formatSessionLatency(l, "connect-error"); !strings.HasSuffix(got, "incomplete=connect-error") {
		t.Fatalf("incomplete line = %q", got)
	}
}

// The direct-mode setup payload (system prompt + all action-tool
// declarations + search) is what every cold wake uploads before
// setupComplete; pin its size so growth is visible.
func TestDirectSetupPayloadSize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg := config.DefaultConfig()
	cfg.Gemini.AgentMode = "direct"
	cfg.Gemini.Model = "gemini-4-live"
	cfg.Gemini.Voice = "zh-cn-techagent-1"
	cfg.Gemini.GoogleSearch = true
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	mgr, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	c := &Controller{cfgMgr: mgr}
	decls := c.toolDeclarations()
	// Built-in Google Search is on, so self-hosted web_search
	// must not be declared alongside it.
	if len(decls) != 10 {
		t.Fatalf("direct declarations = %d, want 10", len(decls))
	}
	for _, d := range decls {
		if d.Name == "web_search" {
			t.Fatal("web_search declared despite built-in search")
		}
	}
	msg := gemini.BuildSetupMessage(gemini.SetupOptions{
		Model:         cfg.Gemini.Model,
		Voice:         cfg.Gemini.Voice,
		SystemPrompt:  cfg.Gemini.SystemPrompt,
		GoogleSearch:  true,
		ThinkingLevel: "low",
		Functions:     decls,
	})
	out, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("direct setup payload: %d bytes (%d declarations, prompt %d bytes)", len(out), len(decls), len(cfg.Gemini.SystemPrompt))
	if len(out) < 10000 || len(out) > 100000 {
		t.Fatalf("setup payload = %d bytes, outside expected range", len(out))
	}
	// thinking=low must not leak into a non-extended-thinking model.
	if strings.Contains(string(out), "thinkingConfig") {
		t.Fatal("thinkingConfig present for gemini-4-live")
	}
}
