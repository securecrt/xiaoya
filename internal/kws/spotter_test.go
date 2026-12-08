package kws

import (
	"testing"
)

func TestNormalizeKeywords(t *testing.T) {
	got := NormalizeKeywords("  \n# comment\nx iǎo y ǎ x iǎo y ǎ @小雅小雅\r\n")
	want := "x iǎo y ǎ x iǎo y ǎ @小雅小雅\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if def := NormalizeKeywords("   \n"); def != DefaultKeywords+"\n" {
		t.Fatalf("empty input should return default, got %q", def)
	}
}

func TestParseEventLine(t *testing.T) {
	ev, ok := ParseEventLine(`{"ready":true}`)
	if !ok || !ev.Ready || ev.Keyword != "" {
		t.Fatalf("unexpected ready parse: %+v ok=%v", ev, ok)
	}
	ev, ok = ParseEventLine(`{"keyword":"小雅小雅"}`)
	if !ok || ev.Keyword != "小雅小雅" {
		t.Fatalf("unexpected keyword parse: %+v ok=%v", ev, ok)
	}
}

func TestFeedWhenDisabledNonBlocking(t *testing.T) {
	sp := NewSpotter(Config{Enabled: false, BinPath: "/nonexistent"}, nil)
	pcm := make([]byte, 2048)
	for i := 0; i < 100; i++ {
		sp.Feed(pcm)
	}
	st := sp.Status()
	if st.Enabled || st.Available || st.Running {
		t.Fatalf("unexpected status: %+v", st)
	}
}
