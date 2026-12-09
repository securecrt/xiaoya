package web

import (
	"encoding/json"
	"net/http"
	"strings"

	"xiaoya-ai/internal/tasks"
)

// handleTasks provides a clean REST API for both the Web UI and external
// callers (e.g. Muse / webhooks):
//
//	GET    /api/tasks            -> list all tasks + alarming state
//	POST   /api/tasks            -> create a task (JSON tasks.CreateInput)
//	DELETE /api/tasks?id=<id>    -> delete by id/query (or JSON {"target":"..."})
func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		snap := s.ctrl.Snapshot()
		writeJSON(w, http.StatusOK, map[string]any{
			"tasks":       s.ctrl.TaskManager().List(),
			"alarming":    snap.Alarming,
			"alarm_title": snap.AlarmTitle,
		})

	case http.MethodPost:
		var in tasks.CreateInput
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		t, err := s.ctrl.TaskManager().Create(in)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": t})

	case http.MethodDelete:
		target := strings.TrimSpace(r.URL.Query().Get("id"))
		if target == "" {
			target = strings.TrimSpace(r.URL.Query().Get("target"))
		}
		if target == "" && r.Body != nil {
			var body struct {
				ID     string `json:"id"`
				Target string `json:"target"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			target = strings.TrimSpace(body.Target)
			if target == "" {
				target = strings.TrimSpace(body.ID)
			}
		}
		removed, err := s.ctrl.TaskManager().Delete(target)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": removed})

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleTaskToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	t, err := s.ctrl.TaskManager().SetEnabled(req.ID, req.Enabled)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": t})
}

func (s *Server) handleTaskRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := s.ctrl.TaskManager().RunNow(req.ID); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleTaskDismiss(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	stopped := s.ctrl.StopAlarm()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stopped": stopped})
}
