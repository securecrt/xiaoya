// Package tasks implements a persistent, DST-safe scheduled task engine for
// alarms, countdown timers, event reminders, scheduled music playback, and
// scheduled AI agent actions.
package tasks

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"xiaoya-ai/internal/system"
)

const (
	ActionRing      = "ring"
	ActionSpeak     = "speak"
	ActionPlayMusic = "play_music"
	ActionStopMusic = "stop_music"
	ActionAgent     = "agent"
)

type Task struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	ActionType string    `json:"action_type"` // ring | speak | play_music | agent
	Payload    string    `json:"payload,omitempty"`
	FireAt     time.Time `json:"fire_at"`
	TimeOfDay  string    `json:"time_of_day,omitempty"` // "HH:MM" in local time for DST-safe repeats
	Repeat     string    `json:"repeat,omitempty"`      // "" | daily | weekdays | weekends | mon,wed,fri
	Volume     int       `json:"volume,omitempty"`      // target volume percent 1..100; 0 = default per action
	FadeIn     bool      `json:"fade_in,omitempty"`     // ramp the volume up to Volume instead of jumping to it
	FadeFrom   int       `json:"fade_from,omitempty"`   // ramp start percent; 0 = default 10
	Enabled    bool      `json:"enabled"`
	CreatedAt  time.Time `json:"created_at"`
	LastRunAt  time.Time `json:"last_run_at,omitempty"`
	LastStatus string    `json:"last_status,omitempty"` // ok | error | missed
	LastError  string    `json:"last_error,omitempty"`
	RunCount   int       `json:"run_count"`
	Running    bool      `json:"running,omitempty"`
}

type CreateInput struct {
	Title        string `json:"title"`
	ActionType   string `json:"action_type"`
	Payload      string `json:"payload"`
	DelaySeconds int    `json:"delay_seconds"`
	At           string `json:"at"`     // "YYYY-MM-DD HH:MM", "YYYY-MM-DD HH:MM:SS", "HH:MM", or RFC3339
	Repeat       string `json:"repeat"` // "" | daily | weekdays | weekends | mon,tue,...
	Volume       int    `json:"volume"`
	FadeIn       bool   `json:"fade_in"`
	FadeFrom     int    `json:"fade_from"`
}

type Manager struct {
	path      string
	onTrigger func(Task) error
	onChange  func()
	nowFunc   func() time.Time

	mu      sync.Mutex
	tasks   []Task
	running map[string]bool
	synced  bool
	started bool
	stopCh  chan struct{}
	doneCh  chan struct{}
	once    sync.Once
}

func NewManager(path string, onTrigger func(Task) error, onChange func()) *Manager {
	m := &Manager{
		path:      path,
		onTrigger: onTrigger,
		onChange:  onChange,
		nowFunc:   time.Now,
		running:   make(map[string]bool),
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	if err := m.load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("tasks: load %s: %v (starting with no tasks)", path, err)
	}
	return m
}

func (m *Manager) Start() {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.mu.Unlock()
	go m.loop()
}

func (m *Manager) Stop() {
	m.once.Do(func() {
		close(m.stopCh)
	})
	m.mu.Lock()
	started := m.started
	m.mu.Unlock()
	if started {
		<-m.doneCh
	}
}

func (m *Manager) List() []Task {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Task, len(m.tasks))
	copy(out, m.tasks)
	for i := range out {
		out[i].Running = m.running[out[i].ID]
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Enabled != out[j].Enabled {
			return out[i].Enabled
		}
		return out[i].FireAt.Before(out[j].FireAt)
	})
	return out
}

func (m *Manager) Create(in CreateInput) (Task, error) {
	now := m.nowFunc()
	action := normalizeAction(in.ActionType)
	repeat := normalizeRepeat(in.Repeat)
	title := strings.TrimSpace(in.Title)
	payload := strings.TrimSpace(in.Payload)
	if title == "" {
		if payload != "" {
			title = payload
		} else {
			switch action {
			case ActionRing:
				title = "闹钟"
			case ActionPlayMusic:
				title = "定时放歌"
			case ActionStopMusic:
				title = "定时关闭音乐"
			case ActionAgent:
				title = "定时任务"
			default:
				title = "提醒"
			}
		}
	}
	if payload == "" && (action == ActionSpeak || action == ActionPlayMusic || action == ActionAgent) {
		payload = title
	}

	var fireAt time.Time
	var tod string
	if in.DelaySeconds > 0 {
		fireAt = now.Add(time.Duration(in.DelaySeconds) * time.Second)
		if repeat != "" {
			tod = fireAt.In(now.Location()).Format("15:04")
		}
	} else if strings.TrimSpace(in.At) != "" {
		var err error
		fireAt, tod, err = parseAt(strings.TrimSpace(in.At), now, repeat)
		if err != nil {
			return Task{}, err
		}
	} else {
		return Task{}, fmt.Errorf("tasks: must specify delay_seconds or at")
	}

	clampPct := func(v int) int {
		if v < 0 {
			return 0
		}
		if v > 100 {
			return 100
		}
		return v
	}
	t := Task{
		ID:         newID(),
		Title:      title,
		ActionType: action,
		Payload:    payload,
		FireAt:     fireAt,
		TimeOfDay:  tod,
		Repeat:     repeat,
		Volume:     clampPct(in.Volume),
		FadeIn:     in.FadeIn,
		FadeFrom:   clampPct(in.FadeFrom),
		Enabled:    true,
		CreatedAt:  now,
	}

	m.mu.Lock()
	prev := append([]Task(nil), m.tasks...)
	m.tasks = append(m.tasks, t)
	err := m.saveLocked()
	if err != nil {
		m.tasks = prev // roll back: memory must not diverge from disk
	}
	m.mu.Unlock()
	if err != nil {
		return Task{}, err
	}
	m.notifyChange()
	return t, nil
}

// Delete removes tasks matching idOrQuery: exact ID, "all", or case-insensitive
// substring match against title/payload. Returns number of removed tasks.
func (m *Manager) Delete(idOrQuery string) (int, error) {
	q := strings.TrimSpace(idOrQuery)
	if q == "" {
		return 0, fmt.Errorf("tasks: empty delete target")
	}
	ql := strings.ToLower(q)

	m.mu.Lock()
	prev := append([]Task(nil), m.tasks...)
	var kept []Task
	removed := 0
	if ql == "all" {
		removed = len(m.tasks)
		kept = nil
	} else {
		for _, t := range m.tasks {
			if t.ID == q || strings.Contains(strings.ToLower(t.Title), ql) || strings.Contains(strings.ToLower(t.Payload), ql) {
				removed++
				continue
			}
			kept = append(kept, t)
		}
	}
	m.tasks = kept
	var err error
	if removed > 0 {
		err = m.saveLocked()
	}
	if err != nil {
		m.tasks = prev
		removed = 0
	}
	m.mu.Unlock()
	if err != nil {
		return 0, err
	}
	if removed > 0 {
		m.notifyChange()
	}
	return removed, nil
}

func (m *Manager) SetEnabled(id string, enabled bool) (Task, error) {
	now := m.nowFunc()
	m.mu.Lock()
	idx := -1
	for i := range m.tasks {
		if m.tasks[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("tasks: task %q not found", id)
	}
	prev := m.tasks[idx]
	m.tasks[idx].Enabled = enabled
	if enabled && !m.tasks[idx].FireAt.After(now) {
		if m.tasks[idx].Repeat != "" && m.tasks[idx].TimeOfDay != "" {
			if next, err := nextOccurrence(now, m.tasks[idx].TimeOfDay, m.tasks[idx].Repeat); err == nil {
				m.tasks[idx].FireAt = next
			}
		}
	}
	t := m.tasks[idx]
	err := m.saveLocked()
	if err != nil {
		m.tasks[idx] = prev
	}
	m.mu.Unlock()
	if err != nil {
		return Task{}, err
	}
	m.notifyChange()
	return t, nil
}

func (m *Manager) RunNow(id string) error {
	m.mu.Lock()
	if m.running[id] {
		m.mu.Unlock()
		return fmt.Errorf("tasks: task %q is already running", id)
	}
	var target *Task
	for i := range m.tasks {
		if m.tasks[i].ID == id {
			cp := m.tasks[i]
			target = &cp
			break
		}
	}
	if target == nil {
		m.mu.Unlock()
		return fmt.Errorf("tasks: task %q not found", id)
	}
	m.running[id] = true
	m.mu.Unlock()
	m.notifyChange()
	go m.execute(*target)
	return nil
}

func (m *Manager) loop() {
	defer close(m.doneCh)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.tick()
		}
	}
}

func (m *Manager) tick() {
	now := m.nowFunc()
	// Wait for NTP sync on RTC-less hardware before firing or expiring tasks.
	if !system.ClockTrusted(now) {
		return
	}

	m.mu.Lock()
	changed := false
	if !m.synced {
		m.synced = true
		for i := range m.tasks {
			t := &m.tasks[i]
			if !t.Enabled || t.FireAt.After(now) {
				continue
			}
			if t.Repeat != "" {
				tod := ensureTimeOfDay(t, now.Location())
				if next, err := nextOccurrence(now, tod, t.Repeat); err == nil {
					t.FireAt = next
					changed = true
				}
			} else if now.Sub(t.FireAt) > 5*time.Minute {
				t.Enabled = false
				t.LastStatus = "missed"
				changed = true
			}
		}
	}

	var due []Task
	for i := range m.tasks {
		t := &m.tasks[i]
		if !t.Enabled || t.FireAt.After(now) {
			continue
		}
		// Claim the running slot before any bookkeeping: a task
		// already executing (e.g. via RunNow) must not be counted,
		// disabled or rescheduled for a run that never happens.
		// It stays due and fires on a later tick once free.
		if m.running[t.ID] {
			continue
		}
		m.running[t.ID] = true
		due = append(due, *t)
		t.LastRunAt = now
		t.RunCount++
		if t.Repeat != "" {
			tod := ensureTimeOfDay(t, now.Location())
			if next, err := nextOccurrence(now.Add(1*time.Second), tod, t.Repeat); err == nil {
				t.FireAt = next
			} else {
				t.Enabled = false
			}
		} else {
			t.Enabled = false
		}
		changed = true
	}
	if changed {
		if err := m.saveLocked(); err != nil {
			log.Printf("tasks: save after tick: %v", err)
		}
	}
	m.mu.Unlock()

	if changed {
		m.notifyChange()
	}
	for _, t := range due {
		go m.execute(t)
	}
	if len(due) > 0 {
		m.notifyChange()
	}
}

func (m *Manager) execute(t Task) {
	if m.onTrigger == nil {
		m.mu.Lock()
		delete(m.running, t.ID)
		m.mu.Unlock()
		m.notifyChange()
		return
	}
	err := m.onTrigger(t)
	m.mu.Lock()
	delete(m.running, t.ID)
	for i := range m.tasks {
		if m.tasks[i].ID == t.ID {
			if err != nil {
				m.tasks[i].LastStatus = "error"
				m.tasks[i].LastError = err.Error()
			} else {
				m.tasks[i].LastStatus = "ok"
				m.tasks[i].LastError = ""
			}
			break
		}
	}
	if err := m.saveLocked(); err != nil {
		log.Printf("tasks: save after execute %s: %v", t.ID, err)
	}
	m.mu.Unlock()
	m.notifyChange()
}

func (m *Manager) notifyChange() {
	if m.onChange != nil {
		m.onChange()
	}
}

func (m *Manager) load() error {
	if m.path == "" {
		return nil
	}
	data, err := os.ReadFile(m.path)
	if err != nil {
		return err
	}
	var list []Task
	if err := json.Unmarshal(data, &list); err != nil {
		// Preserve the corrupt file for inspection instead of
		// letting the next save silently overwrite it.
		backup := m.path + ".corrupt-" + time.Now().Format("20060102-150405")
		if rerr := os.Rename(m.path, backup); rerr != nil {
			log.Printf("tasks: %s is corrupt (%v) and backup to %s failed: %v", m.path, err, backup, rerr)
		} else {
			log.Printf("tasks: %s is corrupt (%v); backed up to %s", m.path, err, backup)
		}
		return err
	}
	m.mu.Lock()
	m.tasks = list
	m.mu.Unlock()
	return nil
}

func (m *Manager) saveLocked() error {
	if m.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(m.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m.tasks, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

func normalizeAction(a string) string {
	switch strings.ToLower(strings.TrimSpace(a)) {
	case "ring", "alarm":
		return ActionRing
	case "play_music", "music":
		return ActionPlayMusic
	case "stop_music", "pause_music":
		return ActionStopMusic
	case "agent", "prompt":
		return ActionAgent
	default:
		return ActionSpeak
	}
}

func normalizeRepeat(r string) string {
	r = strings.ToLower(strings.TrimSpace(r))
	switch r {
	case "", "none", "once":
		return ""
	case "daily", "everyday":
		return "daily"
	case "weekdays":
		return "weekdays"
	case "weekends":
		return "weekends"
	default:
		return r
	}
}

func parseAt(raw string, now time.Time, repeat string) (time.Time, string, error) {
	loc := now.Location()
	// HH:MM only -> next occurrence in local time.
	if len(raw) == 5 && raw[2] == ':' {
		t, err := nextOccurrence(now, raw, repeat)
		if err != nil {
			return time.Time{}, "", err
		}
		return t, raw, nil
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
	}
	for _, layout := range layouts {
		var t time.Time
		var err error
		if layout == time.RFC3339 {
			t, err = time.Parse(layout, raw)
		} else {
			t, err = time.ParseInLocation(layout, raw, loc)
		}
		if err == nil {
			tod := t.In(loc).Format("15:04")
			if repeat != "" && !t.After(now) {
				t, err = nextOccurrence(now, tod, repeat)
				if err != nil {
					return time.Time{}, "", err
				}
			}
			return t, tod, nil
		}
	}
	return time.Time{}, "", fmt.Errorf("tasks: invalid time format %q (use YYYY-MM-DD HH:MM or HH:MM)", raw)
}

// nextOccurrence computes the next wall-clock occurrence of "HH:MM" strictly
// after now, respecting the repeat weekday filter and local DST rules.
func nextOccurrence(now time.Time, hhmm string, repeat string) (time.Time, error) {
	var h, min int
	if _, err := fmt.Sscanf(hhmm, "%d:%d", &h, &min); err != nil || h < 0 || h > 23 || min < 0 || min > 59 {
		return time.Time{}, fmt.Errorf("tasks: invalid time_of_day %q", hhmm)
	}
	loc := now.Location()
	for dayOffset := 0; dayOffset < 14; dayOffset++ {
		d := now.In(loc).AddDate(0, 0, dayOffset)
		cand := time.Date(d.Year(), d.Month(), d.Day(), h, min, 0, 0, loc)
		if !cand.After(now) {
			continue
		}
		if matchesRepeat(cand.Weekday(), repeat) {
			return cand, nil
		}
	}
	return time.Time{}, fmt.Errorf("tasks: could not compute next occurrence for repeat=%q", repeat)
}

func matchesRepeat(wd time.Weekday, repeat string) bool {
	switch repeat {
	case "", "daily":
		return true
	case "weekdays":
		return wd >= time.Monday && wd <= time.Friday
	case "weekends":
		return wd == time.Saturday || wd == time.Sunday
	default:
		names := map[time.Weekday]string{
			time.Sunday:    "sun",
			time.Monday:    "mon",
			time.Tuesday:   "tue",
			time.Wednesday: "wed",
			time.Thursday:  "thu",
			time.Friday:    "fri",
			time.Saturday:  "sat",
		}
		want := names[wd]
		for _, tok := range strings.Split(repeat, ",") {
			t := strings.ToLower(strings.TrimSpace(tok))
			if len(t) >= 3 && t[:3] == want {
				return true
			}
		}
		return false
	}
}

func ensureTimeOfDay(t *Task, loc *time.Location) string {
	if t.TimeOfDay == "" {
		t.TimeOfDay = t.FireAt.In(loc).Format("15:04")
	}
	return t.TimeOfDay
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
