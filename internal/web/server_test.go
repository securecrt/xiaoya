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
