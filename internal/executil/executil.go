// Package executil wraps os/exec for external helper programs.
//
// The target runs a 4.9 kernel, which predates the faccessat2 syscall
// (arm64 nr 439, added in kernel 5.8). Go's exec.Command only avoids a
// PATH lookup when the program name contains a slash; for bare names it
// calls LookPath, whose executable check (unix.Eaccess with AT_EACCESS)
// first tries faccessat2. On a modern kernel that quietly returns
// ENOSYS and Go falls back, but the Rokid 4.9 kernel prints a full
// register dump ("xiaoya-ai: syscall 439") on every attempt — and the
// status collector shells out every 3 seconds, flooding dmesg.
//
// Resolve therefore performs the PATH search itself using only os.Stat
// (newfstatat, available since forever) plus the permission bits, caches
// the result, and hands exec.Command an absolute path, which never
// triggers a LookPath/Eaccess check. Behaviour is otherwise identical:
// same search order, same not-found error from the fallback path.
package executil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
)

var (
	mu    sync.Mutex
	cache = map[string]string{}
)

// Resolve returns an absolute path for name by searching PATH with
// os.Stat. Names that already contain a slash, and names that cannot be
// found, are returned unchanged (exec.Command then reports the usual
// error for them).
func Resolve(name string) string {
	if filepath.Base(name) != name {
		return name
	}
	mu.Lock()
	defer mu.Unlock()
	if p, ok := cache[name]; ok {
		// A cached path can go stale (binary replaced/removed);
		// only trust it while it still resolves executable.
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
		delete(cache, name)
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, name)
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			if abs, err := filepath.Abs(candidate); err == nil {
				candidate = abs
			}
			cache[name] = candidate
			return candidate
		}
	}
	return name
}

// Command is exec.Command with the program name resolved via Resolve.
func Command(name string, arg ...string) *exec.Cmd {
	return exec.Command(Resolve(name), arg...)
}

// CommandContext is exec.CommandContext with the program name resolved
// via Resolve.
func CommandContext(ctx context.Context, name string, arg ...string) *exec.Cmd {
	return exec.CommandContext(ctx, Resolve(name), arg...)
}
