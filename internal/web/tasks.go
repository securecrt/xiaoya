package web

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"xiaoya-ai/internal/config"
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

type alarmSoundOption struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Custom bool   `json:"custom,omitempty"`
}

// Built-in alarm sounds ship in the rootfs under
// /usr/local/share/sounds (transcoded to 24kHz mono wav; the
// speaker has no ffmpeg for compressed formats).
var builtInAlarmSounds = []alarmSoundOption{
	{Name: "默认闹钟", Path: "/usr/local/share/sounds/alarm-default.wav"},
	{Name: "铃声 · Altair", Path: "/usr/local/share/sounds/altair.wav"},
	{Name: "铃声 · Canopus", Path: "/usr/local/share/sounds/canopus.wav"},
	{Name: "来电铃声", Path: "/usr/local/share/sounds/ring-incoming.wav"},
	{Name: "提示音 · boot", Path: "/usr/local/share/boot.wav"},
	{Name: "开机音 · startup0", Path: "/usr/local/share/sounds/startup0.wav"},
}

func (s *Server) ringtonesDir() string {
	base := s.cfgMgr.Path()
	if base == "" {
		return "/data/xiaoya/ringtones"
	}
	return filepath.Join(filepath.Dir(base), "ringtones")
}

func (s *Server) handleAlarmSounds(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	out := make([]alarmSoundOption, 0, len(builtInAlarmSounds)+4)
	for _, opt := range builtInAlarmSounds {
		if _, err := os.Stat(opt.Path); err == nil {
			out = append(out, opt)
		}
	}
	if entries, err := os.ReadDir(s.ringtonesDir()); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(e.Name()))
			if ext != ".mp3" && ext != ".wav" && ext != ".ogg" {
				continue
			}
			out = append(out, alarmSoundOption{
				Name:   "自定义 · " + e.Name(),
				Path:   filepath.Join(s.ringtonesDir(), e.Name()),
				Custom: true,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sounds":  out,
		"current": s.cfgMgr.Get().Audio.AlarmSound,
	})
}

func (s *Server) isAllowedAlarmSoundPath(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return true
	}
	clean := filepath.Clean(p)
	for _, opt := range builtInAlarmSounds {
		if clean == filepath.Clean(opt.Path) {
			return true
		}
	}
	ext := strings.ToLower(filepath.Ext(clean))
	if ext != ".wav" && ext != ".mp3" && ext != ".ogg" {
		return false
	}
	dir := filepath.Clean(s.ringtonesDir())
	rel, err := filepath.Rel(dir, clean)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func (s *Server) handleAlarmPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
	if !s.isAllowedAlarmSoundPath(req.Path) {
		writeError(w, http.StatusBadRequest, "无效的铃声路径")
		return
	}
	s.ctrl.PreviewAlarmSound(strings.TrimSpace(req.Path))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAlarmUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 5<<20) // 5 MiB limit
	if err := r.ParseMultipartForm(5 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "文件过大或格式错误（最大 5MB）")
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "未选择音频文件")
		return
	}
	defer file.Close()

	baseName := filepath.Base(strings.TrimSpace(hdr.Filename))
	ext := strings.ToLower(filepath.Ext(baseName))
	if ext != ".mp3" && ext != ".wav" && ext != ".ogg" {
		writeError(w, http.StatusBadRequest, "仅支持 .mp3 / .wav / .ogg 音频文件")
		return
	}
	dir := s.ringtonesDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	dstPath := filepath.Join(dir, baseName)
	dst, err := os.Create(dstPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := io.Copy(dst, file); err != nil {
		_ = dst.Close()
		_ = os.Remove(dstPath) // don't leave a partial ringtone behind
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(dstPath)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if _, err := s.cfgMgr.Update(func(c *config.Config) {
		c.Audio.AlarmSound = dstPath
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "保存闹钟铃声配置失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"path": dstPath,
		"name": baseName,
	})
}
