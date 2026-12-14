package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"xiaoya-ai/internal/app"
)

func (s *Server) handleTTS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var opts app.TTSOptions
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&opts); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if strings.TrimSpace(opts.Text) == "" {
		writeError(w, http.StatusBadRequest, "text is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	if err := s.ctrl.SpeakTTS(ctx, opts); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMCPStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	cfg := s.cfgMgr.Get().MCP
	writeJSON(w, http.StatusOK, map[string]any{
		"server_enabled": cfg.ServerEnabled,
		"endpoint":       "/mcp",
		"clients":        s.ctrl.MCPClientStatuses(),
	})
}

func (s *Server) handleMCPRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	statuses := s.ctrl.RefreshMCPClients(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"clients": statuses,
	})
}
