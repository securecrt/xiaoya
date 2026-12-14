package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"xiaoya-ai/internal/app"
	"xiaoya-ai/internal/config"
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

func (s *Server) handleMCPClients(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()

	var req struct {
		Clients []config.MCPClientConfig `json:"clients"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.Clients == nil {
		req.Clients = []config.MCPClientConfig{}
	}

	oldCfg := s.cfgMgr.Get()
	newCfg, err := s.cfgMgr.Update(func(c *config.Config) {
		prevToks := make(map[string]string, len(c.MCP.Clients))
		for _, cl := range c.MCP.Clients {
			prevToks[cl.Name] = cl.Token
		}
		next := make([]config.MCPClientConfig, 0, len(req.Clients))
		for _, cl := range req.Clients {
			cl.Name = strings.TrimSpace(cl.Name)
			cl.URL = strings.TrimSpace(cl.URL)
			if cl.Name == "" || cl.URL == "" {
				continue
			}
			tok := strings.TrimSpace(cl.Token)
			if tok == "__CLEAR__" {
				cl.Token = ""
			} else if tok == "" || tok == "***" || strings.Contains(tok, "...") {
				cl.Token = prevToks[cl.Name]
			} else {
				cl.Token = tok
			}
			next = append(next, cl)
		}
		c.MCP.Clients = next
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.ctrl.ApplyConfig(oldCfg, newCfg)

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	statuses := s.ctrl.RefreshMCPClients(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"config":   newCfg.Masked(),
		"statuses": statuses,
	})
}

func (s *Server) handleMCPTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var cl config.MCPClientConfig
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&cl); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	cl.Name = strings.TrimSpace(cl.Name)
	cl.URL = strings.TrimSpace(cl.URL)
	tok := strings.TrimSpace(cl.Token)
	if tok == "" || tok == "***" || strings.Contains(tok, "...") {
		for _, saved := range s.cfgMgr.Get().MCP.Clients {
			if saved.Name == cl.Name {
				cl.Token = saved.Token
				break
			}
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	st := s.ctrl.TestMCPClient(ctx, cl)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     st.Connected,
		"status": st,
	})
}
