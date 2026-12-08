package executil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveFindsExecutableInPath(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "mytool")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A non-executable namesake in an earlier PATH entry must be skipped.
	early := t.TempDir()
	if err := os.WriteFile(filepath.Join(early, "mytool"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", early+string(os.PathListSeparator)+dir)

	if got := Resolve("mytool"); got != p {
		t.Fatalf("Resolve(mytool) = %q, want %q", got, p)
	}
	// Second call must return the cached result.
	if got := Resolve("mytool"); got != p {
		t.Fatalf("cached Resolve(mytool) = %q, want %q", got, p)
	}
}

func TestResolveLeavesOtherNamesUnchanged(t *testing.T) {
	if got := Resolve("/usr/bin/bt_demo"); got != "/usr/bin/bt_demo" {
		t.Fatalf("absolute path changed: %q", got)
	}
	if got := Resolve("definitely-not-a-real-tool-xyz"); got != "definitely-not-a-real-tool-xyz" {
		t.Fatalf("missing tool changed: %q", got)
	}
}
