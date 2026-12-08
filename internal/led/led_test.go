package led

import (
	"testing"
	"time"
)

func TestIsNightWindow(t *testing.T) {
	at := func(h, m int) time.Time {
		return time.Date(2026, 12, 8, h, m, 0, 0, time.UTC)
	}
	if !isNightWindow(at(23, 30), true, "23:00", "07:00") {
		t.Fatal("23:30 should be inside 23:00..07:00")
	}
	if !isNightWindow(at(6, 59), true, "23:00", "07:00") {
		t.Fatal("06:59 should be inside 23:00..07:00")
	}
	if isNightWindow(at(7, 0), true, "23:00", "07:00") {
		t.Fatal("07:00 should be outside 23:00..07:00")
	}
	if isNightWindow(at(14, 0), true, "23:00", "07:00") {
		t.Fatal("14:00 should be outside 23:00..07:00")
	}
	if !isNightWindow(at(2, 0), true, "01:00", "05:00") {
		t.Fatal("02:00 should be inside 01:00..05:00")
	}
	if isNightWindow(at(23, 30), false, "23:00", "07:00") {
		t.Fatal("disabled night mode should return false")
	}
}
