package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"xiaoya-ai/internal/app"
	"xiaoya-ai/internal/config"
)

func TestWebServerStatusAndConfigMaskPreservation(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfgMgr, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	ctrl := app.NewController(cfgMgr, false)
	ctrl.Start()
	defer ctrl.Stop()

	srv := NewServer(ctrl, cfgMgr)

	// 1. Index HTML returns 200
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / expected 200, got %d", rec.Code)
	}

	// 2. Save config with real API key
	cfg1 := config.DefaultConfig()
	cfg1.Gemini.APIKey = "AIzaSyLiveSecretKey9988"
	body1, _ := json.Marshal(cfg1)
	req = httptest.NewRequest(http.MethodPost, "/api/config", bytes.NewReader(body1))
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/config expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Save again with empty/masked API key -> must preserve existing key
	cfg2 := config.DefaultConfig()
	cfg2.Gemini.APIKey = ""
	cfg2.Gemini.Voice = "Puck"
	body2, _ := json.Marshal(cfg2)
	req = httptest.NewRequest(http.MethodPost, "/api/config", bytes.NewReader(body2))
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/config #2 failed: %d", rec.Code)
	}

	got := cfgMgr.Get()
	if got.Gemini.APIKey != "AIzaSyLiveSecretKey9988" {
		t.Fatalf("API key was overwritten: %q", got.Gemini.APIKey)
	}
	if got.Gemini.Voice != "Puck" {
		t.Fatalf("Voice did not update: %q", got.Gemini.Voice)
	}

	// 4. GET /api/status returns masked key
	req = httptest.NewRequest(http.MethodGet, "/api/status", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/status failed: %d", rec.Code)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("AIzaSyLiveSecretKey9988")) {
		t.Fatal("GET /api/status leaked unmasked API key")
	}
}

// The status snapshot must carry the raw scale
// (volume_min/volume_max, stock 120..220 on every frontend),
// and /api/volume must clamp out-of-range requests and return
// the applied value.
func TestWebVolumeRangeAndClamp(t *testing.T) {
	tests := []struct {
		name        string
		frontend    string
		cfgVolume   int
		wantVolume  int // snapshot volume after startup clamp
		postVolume  int
		wantApplied int
	}{
		{"stock scale", "turen", 170, 170, 999, 220},
		{"wake stock scale", "wake", 120, 120, 220, 220},
		{"wake silence", "wake", 3, 3, -5, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "config.json")
			cfgMgr, err := config.Load(cfgPath)
			if err != nil {
				t.Fatalf("load config: %v", err)
			}
			if _, err := cfgMgr.Update(func(c *config.Config) {
				c.Audio.Frontend = tc.frontend
				c.Audio.Volume = tc.cfgVolume
				// Nonexistent mixer control: SetVolume must not
				// touch the test machine's real sound card.
				c.Audio.MixerControl = "XiaoyaNoSuchControl"
			}); err != nil {
				t.Fatalf("update config: %v", err)
			}
			ctrl := app.NewController(cfgMgr, false)
			srv := NewServer(ctrl, cfgMgr)

			req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /api/status expected 200, got %d", rec.Code)
			}
			var snap struct {
				Volume    int `json:"volume"`
				VolumeMin int `json:"volume_min"`
				VolumeMax int `json:"volume_max"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
				t.Fatalf("decode status: %v", err)
			}
			if snap.VolumeMin != 120 || snap.VolumeMax != 220 {
				t.Errorf("final scale = %d..%d; want 120..220", snap.VolumeMin, snap.VolumeMax)
			}
			if snap.Volume != tc.wantVolume {
				t.Errorf("snapshot volume = %d; want %d", snap.Volume, tc.wantVolume)
			}

			body, _ := json.Marshal(map[string]int{"volume": tc.postVolume})
			req = httptest.NewRequest(http.MethodPost, "/api/volume", bytes.NewReader(body))
			rec = httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("POST /api/volume expected 200, got %d: %s", rec.Code, rec.Body.String())
			}
			var resp struct {
				Volume    int `json:"volume"`
				VolumeMin int `json:"volume_min"`
				VolumeMax int `json:"volume_max"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode volume response: %v", err)
			}
			if resp.Volume != tc.wantApplied {
				t.Errorf("applied volume = %d; want %d (request %d)",
					resp.Volume, tc.wantApplied, tc.postVolume)
			}
			if resp.VolumeMin != 120 || resp.VolumeMax != 220 {
				t.Errorf("response range = %d..%d; want 120..220",
					resp.VolumeMin, resp.VolumeMax)
			}
			if got := cfgMgr.Get().Audio.Volume; got != tc.wantApplied {
				t.Errorf("persisted config volume = %d; want applied %d", got, tc.wantApplied)
			}
		})
	}
}

// A web config save must not wipe deployment-only audio fields
// (frontend/wake_socket/mixer_control/echo_gate/preroll_seed_ms):
// the UI payload omits them, and zero values silently reverted a
// mainline box to the stock frontend on restart.
func TestConfigSavePreservesDeploymentAudioFields(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfgMgr, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if _, err := cfgMgr.Update(func(c *config.Config) {
		c.Audio.Frontend = "wake"
		c.Audio.WakeSocket = "/run/xiaoya-audio.sock"
		c.Audio.MixerControl = "AD82584F Master"
		c.Audio.EchoGate = true
		c.Audio.PrerollSeedMs = 800
	}); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	ctrl := app.NewController(cfgMgr, false)
	srv := NewServer(ctrl, cfgMgr)
	cfg := config.DefaultConfig() // UI-like payload: deployment fields zero/stock
	cfg.Audio.WakeAckEnabled = false
	body, _ := json.Marshal(cfg)
	req := httptest.NewRequest(http.MethodPost, "/api/config", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/config expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	got := cfgMgr.Get().Audio
	if got.Frontend != "wake" || got.MixerControl != "AD82584F Master" ||
		got.WakeSocket != "/run/xiaoya-audio.sock" || !got.EchoGate || got.PrerollSeedMs != 800 {
		t.Fatalf("deployment audio fields wiped: %+v", got)
	}
	if got.WakeAckEnabled {
		t.Fatal("wake_ack_enabled should have saved as false")
	}
}

func TestConfigSaveResumeTTLMinutes(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfgMgr, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	ctrl := app.NewController(cfgMgr, false)
	srv := NewServer(ctrl, cfgMgr)
	zero := 0
	cfg := config.DefaultConfig()
	cfg.Gemini.ResumeTTLMinutes = &zero
	body, _ := json.Marshal(cfg)
	req := httptest.NewRequest(http.MethodPost, "/api/config", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/config expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := cfgMgr.Get().Gemini.ResumeTTLMinutesOrDefault(); got != 0 {
		t.Fatalf("resume_ttl_minutes=0 not saved, got %d", got)
	}
	cfg.Gemini.ResumeTTLMinutes = nil
	body, _ = json.Marshal(cfg)
	req = httptest.NewRequest(http.MethodPost, "/api/config", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/config (omitted) expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := cfgMgr.Get().Gemini.ResumeTTLMinutesOrDefault(); got != 0 {
		t.Fatalf("omitted resume_ttl_minutes reset stored value, got %d", got)
	}
}
