package music

import (
	"os"
	"testing"
)

// Real-file demux check, opt-in via XIAOYA_TEST_M4A=/path/file.m4a.
func TestParseMoovRealFile(t *testing.T) {
	path := os.Getenv("XIAOYA_TEST_M4A")
	if path == "" {
		t.Skip("XIAOYA_TEST_M4A not set")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	moov, _, err := locateMoov(data)
	if err != nil {
		t.Fatal(err)
	}
	d, err := parseMoov(data[moov.start:moov.end])
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("rate=%d ch=%d profile=%d samples=%d duration=%.2f", d.sampleRate, d.channels, d.profile, len(d.samples), d.durationSeconds)
	var total int64
	for i, s := range d.samples {
		if s.offset+int64(s.size) > int64(len(data)) {
			t.Fatalf("sample %d beyond EOF", i)
		}
		total += int64(s.size)
	}
	t.Logf("frame bytes total=%d file=%d", total, len(data))
}
