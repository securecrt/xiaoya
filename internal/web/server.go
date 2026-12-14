// Package web serves the embedded management UI and REST/SSE APIs.
package web

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	"xiaoya-ai/internal/app"
	"xiaoya-ai/internal/catalog"
	"xiaoya-ai/internal/config"
	"xiaoya-ai/internal/netutil"
)

//go:embed static/*
var staticFiles embed.FS

type Server struct {
	ctrl    *app.Controller
	cfgMgr  *config.Manager
	catalog *catalog.Store
	mux     *http.ServeMux
	// configMu serializes config saves end to end (read old, update,
	// apply) so concurrent saves cannot pair one request's oldCfg
	// with another's newCfg in ApplyConfig.
	configMu sync.Mutex
}

func NewServer(ctrl *app.Controller, cfgMgr *config.Manager) *Server {
	s := &Server{
		ctrl:    ctrl,
		cfgMgr:  cfgMgr,
		catalog: catalog.NewStore(filepath.Dir(cfgMgr.Path())),
		mux:     http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) routes() {
	sub, _ := fs.Sub(staticFiles, "static")
	fileServer := http.FileServer(http.FS(sub))
	s.mux.Handle("/", fileServer)

	s.mux.HandleFunc("/api/status", s.handleStatus)
	s.mux.HandleFunc("/api/events", s.handleEvents)
	s.mux.HandleFunc("/api/config", s.handleConfig)
	s.mux.HandleFunc("/api/catalog", s.handleCatalog)
	s.mux.HandleFunc("/api/catalog/refresh", s.handleCatalogRefresh)
	s.mux.HandleFunc("/api/action/start", s.handleStart)
	s.mux.HandleFunc("/api/action/stop", s.handleStop)
	s.mux.HandleFunc("/api/action/mute", s.handleMute)
	s.mux.HandleFunc("/api/action/speak", s.handleSpeak)
	s.mux.HandleFunc("/api/action/clear", s.handleClear)
	s.mux.HandleFunc("/api/volume", s.handleVolume)
	s.mux.HandleFunc("/api/bluetooth", s.handleBluetooth)
	s.mux.HandleFunc("/api/led/demo", s.handleLEDDemo)
	s.mux.HandleFunc("/api/audio/chime", s.handleChime)
	s.mux.HandleFunc("/api/music/status", s.handleMusicStatus)
	s.mux.HandleFunc("/api/music/login/qr", s.handleMusicLoginQR)
	s.mux.HandleFunc("/api/music/login/status", s.handleMusicLoginStatus)
	s.mux.HandleFunc("/api/music/search", s.handleMusicSearch)
	s.mux.HandleFunc("/api/music/play", s.handleMusicPlay)
	s.mux.HandleFunc("/api/music/control", s.handleMusicControl)
	s.mux.HandleFunc("/api/music/modes", s.handleMusicModes)
	s.mux.HandleFunc("/api/music/play_mode", s.handleMusicPlayMode)
	s.mux.HandleFunc("/api/music/lyrics", s.handleMusicLyrics)
	s.mux.HandleFunc("/api/music/seek", s.handleMusicSeek)
	s.mux.HandleFunc("/api/music/play_index", s.handleMusicPlayIndex)
	s.mux.HandleFunc("/api/tasks", s.handleTasks)
	s.mux.HandleFunc("/api/tasks/toggle", s.handleTaskToggle)
	s.mux.HandleFunc("/api/tasks/run", s.handleTaskRun)
	s.mux.HandleFunc("/api/tasks/dismiss", s.handleTaskDismiss)
	s.mux.HandleFunc("/api/alarm/sounds", s.handleAlarmSounds)
	s.mux.HandleFunc("/api/alarm/preview", s.handleAlarmPreview)
	s.mux.HandleFunc("/api/alarm/upload", s.handleAlarmUpload)
	s.mux.HandleFunc("/api/tts", s.handleTTS)
	s.mux.HandleFunc("/api/mcp/status", s.handleMCPStatus)
	s.mux.HandleFunc("/api/mcp/refresh", s.handleMCPRefresh)
	s.mux.HandleFunc("/api/mcp/clients", s.handleMCPClients)
	s.mux.HandleFunc("/api/mcp/test", s.handleMCPTest)
	if h := s.ctrl.MCPHandler(); h != nil {
		s.mux.Handle("/mcp", h)
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, s.ctrl.Snapshot())
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := s.ctrl.Subscribe()
	defer s.ctrl.Unsubscribe(ch)
	s.ctrl.RefreshSystemStatus()

	// Send initial full snapshot.
	if b, err := json.Marshal(s.ctrl.Snapshot()); err == nil {
		_, _ = fmt.Fprintf(w, "event: status\ndata: %s\n\n", b)
		flusher.Flush()
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			b := ev.Payload
			if b == nil {
				var err error
				if b, err = json.Marshal(ev.Data); err != nil {
					continue
				}
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, b); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	var incoming config.Config
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&incoming); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	if strings.TrimSpace(incoming.Gemini.ProxyURL) != "" {
		if _, _, err := netutil.ResolveProxy(incoming.Gemini.ProxyURL, nil); err != nil {
			writeError(w, http.StatusBadRequest, "代理地址格式无效: "+err.Error())
			return
		}
	}

	oldCfg := s.cfgMgr.Get()
	newCfg, err := s.cfgMgr.Update(func(c *config.Config) {
		key := strings.TrimSpace(incoming.Gemini.APIKey)
		// Preserve existing API key when the UI sends back the masked sentinel or empty placeholder.
		if key == "__CLEAR__" {
			c.Gemini.APIKey = ""
		} else if key != "" && key != "***" && !strings.Contains(key, "...") {
			c.Gemini.APIKey = key
		}
		c.Gemini.APIBaseURL = incoming.Gemini.APIBaseURL
		c.Gemini.ProxyURL = incoming.Gemini.ProxyURL
		c.Gemini.Model = incoming.Gemini.Model
		c.Gemini.Voice = incoming.Gemini.Voice
		c.Gemini.SystemPrompt = incoming.Gemini.SystemPrompt
		c.Gemini.PresetID = incoming.Gemini.PresetID
		c.Gemini.GoogleSearch = incoming.Gemini.GoogleSearch
		c.Gemini.ThinkingLevel = incoming.Gemini.ThinkingLevel
		c.Gemini.SessionIdleTimeoutSec = incoming.Gemini.SessionIdleTimeoutSec
		if incoming.Gemini.ResumeTTLMinutes != nil {
			c.Gemini.ResumeTTLMinutes = incoming.Gemini.ResumeTTLMinutes
		}
		c.Gemini.AgentMode = incoming.Gemini.AgentMode
		c.Gemini.AgentModel = incoming.Gemini.AgentModel
		c.Gemini.AgentFallbackModels = incoming.Gemini.AgentFallbackModels
		c.Gemini.SearchCooldownSec = incoming.Gemini.SearchCooldownSec
		c.Gemini.SearchURL = strings.TrimSpace(incoming.Gemini.SearchURL)

		// Deployment fields are not editable in the web UI and
		// must survive a save: overwriting them with zero values
		// would break volume control on the next restart.
		wakeSocket, mixer := c.Audio.WakeSocket, c.Audio.MixerControl
		seedMs := c.Audio.PrerollSeedMs
		c.Audio = incoming.Audio
		c.Audio.WakeSocket, c.Audio.MixerControl = wakeSocket, mixer
		c.Audio.PrerollSeedMs = seedMs
		c.LED = incoming.LED
		c.WakeWord = incoming.WakeWord
		c.Bluetooth = incoming.Bluetooth
		c.Music.URL = strings.TrimSpace(incoming.Music.URL)

		// TTS config (preserve masked API key).
		prevTTSKey := c.TTS.APIKey
		c.TTS = incoming.TTS
		ttsKey := strings.TrimSpace(incoming.TTS.APIKey)
		if ttsKey == "__CLEAR__" {
			c.TTS.APIKey = ""
		} else if ttsKey == "" || ttsKey == "***" || strings.Contains(ttsKey, "...") {
			c.TTS.APIKey = prevTTSKey
		} else {
			c.TTS.APIKey = ttsKey
		}

		// MCP config (preserve masked server token and per-client tokens).
		prevMCPTok := c.MCP.ServerToken
		prevClientToks := make(map[string]string, len(c.MCP.Clients))
		for _, cl := range c.MCP.Clients {
			prevClientToks[cl.Name] = cl.Token
		}
		c.MCP = incoming.MCP
		srvTok := strings.TrimSpace(incoming.MCP.ServerToken)
		if srvTok == "__CLEAR__" {
			c.MCP.ServerToken = ""
		} else if srvTok == "" || srvTok == "***" || strings.Contains(srvTok, "...") {
			c.MCP.ServerToken = prevMCPTok
		} else {
			c.MCP.ServerToken = srvTok
		}
		for i := range c.MCP.Clients {
			tok := strings.TrimSpace(c.MCP.Clients[i].Token)
			if tok == "__CLEAR__" {
				c.MCP.Clients[i].Token = ""
			} else if tok == "" || tok == "***" || strings.Contains(tok, "...") {
				c.MCP.Clients[i].Token = prevClientToks[c.MCP.Clients[i].Name]
			} else {
				c.MCP.Clients[i].Token = tok
			}
		}
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	s.ctrl.ApplyConfig(oldCfg, newCfg)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"config": newCfg.Masked(),
	})
}

// handleCatalog serves the model/voice catalog for the admin UI's
// dropdowns: the on-disk cache when a refresh has happened, otherwise
// the built-in seed lists (with fetched=false so the UI can say so).
func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, s.catalog.Get())
}

// handleCatalogRefresh fetches the latest model lists from the Gemini
// API with the configured (saved) API key and rewrites the cache.
func (s *Server) handleCatalogRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	cfg := s.cfgMgr.Get()
	if strings.TrimSpace(cfg.Gemini.APIKey) == "" {
		writeError(w, http.StatusBadRequest, "尚未配置 Gemini API Key：请先填入 API Key 并保存配置，再更新模型列表")
		return
	}
	fresh, err := s.catalog.Refresh(r.Context(), cfg.Gemini.APIKey, cfg.Gemini.APIBaseURL, cfg.Gemini.ProxyURL)
	if err != nil {
		writeError(w, http.StatusBadGateway, "更新模型列表失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, fresh)
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if err := s.ctrl.StartConversation(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.ctrl.StopConversation()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Muted *bool `json:"muted"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Muted != nil {
		s.ctrl.SetMute(*req.Muted)
	} else {
		s.ctrl.ToggleMute()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSpeak(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if err := s.ctrl.SpeakText(req.Text); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.ctrl.ClearHistory()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleVolume(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Volume int `json:"volume"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	vol, err := s.ctrl.SetVolume(req.Volume, true)
	volMin, volMax := s.ctrl.VolumeRange()
	resp := map[string]any{
		"ok": true, "volume": vol,
		"volume_min": volMin, "volume_max": volMax,
	}
	if err != nil {
		// SetVolume still applied (and persisted) the clamped
		// value; a hardware/persist leg failure is reported as a
		// warning alongside the applied volume, not as a failed
		// request the UI would roll back.
		resp["warning"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleBluetooth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if err := s.ctrl.SetBluetooth(req.Enabled); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "enabled": req.Enabled})
}

func (s *Server) handleLEDDemo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.ctrl.TriggerLEDDemo()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleChime(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.ctrl.PlayTestChime()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": msg})
}
