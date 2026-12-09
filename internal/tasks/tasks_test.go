package tasks

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestCreatePersistAndFireOneShot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tasks.json")
	loc := time.FixedZone("PST", -8*3600)
	now := time.Date(2026, 12, 8, 22, 0, 0, 0, loc)

	var mu sync.Mutex
	var fired []Task
	done := make(chan struct{}, 1)

	m := NewManager(path, func(task Task) error {
		mu.Lock()
		fired = append(fired, task)
		mu.Unlock()
		done <- struct{}{}
		return nil
	}, nil)
	m.nowFunc = func() time.Time { return now }

	task, err := m.Create(CreateInput{
		Title:        "关火",
		ActionType:   ActionSpeak,
		DelaySeconds: 60,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if task.FireAt != now.Add(60*time.Second) {
		t.Fatalf("unexpected FireAt: %v", task.FireAt)
	}

	// Reload from disk to verify persistence.
	m2 := NewManager(path, m.onTrigger, nil)
	m2.nowFunc = func() time.Time { return now }
	if len(m2.List()) != 1 || m2.List()[0].Title != "关火" {
		t.Fatalf("unexpected reloaded list: %+v", m2.List())
	}

	// Advance past FireAt and tick.
	now = now.Add(61 * time.Second)
	m2.tick()
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for task to fire")
	}

	list := m2.List()
	if list[0].Enabled {
		t.Fatal("one-shot task should be disabled after firing")
	}
}

func TestRepeatWeekdaysAndMissedOneShot(t *testing.T) {
	loc := time.FixedZone("PST", -8*3600)
	// Friday 2026-12-11 08:00 -> next weekday 07:30 is Monday 2026-12-14 07:30.
	fri := time.Date(2026, 12, 11, 8, 0, 0, 0, loc)
	next, err := nextOccurrence(fri, "07:30", "weekdays")
	if err != nil {
		t.Fatalf("nextOccurrence: %v", err)
	}
	want := time.Date(2026, 12, 14, 7, 30, 0, 0, loc)
	if !next.Equal(want) {
		t.Fatalf("got %v, want %v", next, want)
	}

	// Stale one-shot task (>5m past) should be marked missed on first synced tick.
	m := NewManager("", nil, nil)
	m.tasks = []Task{{
		ID:      "old1",
		Title:   "过期提醒",
		FireAt:  fri.Add(-10 * time.Minute),
		Enabled: true,
	}}
	m.nowFunc = func() time.Time { return fri }
	m.tick()
	list := m.List()
	if list[0].Enabled || list[0].LastStatus != "missed" {
		t.Fatalf("expected missed & disabled, got %+v", list[0])
	}
}

func TestRunNowPreventsDuplicateConcurrentExecution(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	m := NewManager("", func(task Task) error {
		close(started)
		<-release
		return nil
	}, nil)
	task, err := m.Create(CreateInput{Title: "闹钟", ActionType: ActionRing, DelaySeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RunNow(task.ID); err != nil {
		t.Fatalf("first RunNow failed: %v", err)
	}
	<-started
	if list := m.List(); len(list) != 1 || !list[0].Running {
		t.Fatalf("expected task.Running=true while executing, got %+v", list)
	}
	if err := m.RunNow(task.ID); err == nil {
		t.Fatal("expected second concurrent RunNow to be rejected")
	}
	close(release)
	// Wait briefly for execute() cleanup.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if list := m.List(); !list[0].Running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected task.Running=false after execution completed")
}
