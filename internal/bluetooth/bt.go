// Package bluetooth manages Bluetooth A2DP sink speaker mode via bsa_server and bt_demo.
package bluetooth

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"xiaoya-ai/internal/executil"
)

const btWorkDir = "/data/bluetooth"

type Status struct {
	ServerRunning bool   `json:"server_running"`
	A2DPActive    bool   `json:"a2dp_active"`
	DeviceName    string `json:"device_name,omitempty"`
	Address       string `json:"address,omitempty"`
}

type Manager struct {
	mu         sync.Mutex
	active     atomic.Bool
	cmd        *exec.Cmd
	cachedName string
	cachedAddr string
}

func NewManager() *Manager {
	return &Manager{}
}

// Enable starts A2DP Sink speaker mode using /usr/bin/bt_demo a2dpsink on.
func (m *Manager) Enable() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.active.Load() && m.cmd != nil && m.cmd.Process != nil {
		return nil
	}

	if !isProcessRunning("bsa_server") {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = executil.CommandContext(ctx, "systemctl", "start", "bsa_server.service").Run()
		cancel()
		time.Sleep(800 * time.Millisecond)
	}

	// Ensure any leftover bt_demo instance is cleaned up before starting ours.
	_ = executil.Command("killall", "bt_demo").Run()

	cmd := executil.Command("/usr/bin/bt_demo", "a2dpsink", "on")
	cmd.Dir = btWorkDir
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start bt_demo a2dpsink: %w", err)
	}

	m.cmd = cmd
	m.active.Store(true)

	go func(c *exec.Cmd) {
		_ = c.Wait()
		m.mu.Lock()
		if m.cmd == c {
			m.active.Store(false)
			m.cmd = nil
		}
		m.mu.Unlock()
	}(cmd)

	return nil
}

// Disable turns off A2DP Sink mode and cleans up bt_demo.
func (m *Manager) Disable() error {
	m.mu.Lock()
	cmd := m.cmd
	m.cmd = nil
	m.active.Store(false)
	m.mu.Unlock()

	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	_ = executil.Command("killall", "bt_demo").Run()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	offCmd := executil.CommandContext(ctx, "/usr/bin/bt_demo", "a2dpsink", "off")
	offCmd.Dir = btWorkDir
	_ = offCmd.Run()

	return nil
}

// IsActive reports whether A2DP Sink mode is currently enabled (lock-free).
func (m *Manager) IsActive() bool {
	return m.active.Load()
}

// Status returns current Bluetooth server/A2DP state and cached adapter identity.
func (m *Manager) Status() Status {
	running := isProcessRunning("bsa_server")
	active := m.active.Load()

	m.mu.Lock()
	st := Status{
		ServerRunning: running,
		A2DPActive:    active,
		DeviceName:    m.cachedName,
		Address:       m.cachedAddr,
	}
	needQuery := running && !active && st.Address == ""
	m.mu.Unlock()

	if needQuery {
		name, addr := queryBTAddr()
		if name != "" || addr != "" {
			m.mu.Lock()
			m.cachedName = name
			m.cachedAddr = addr
			st.DeviceName = name
			st.Address = addr
			m.mu.Unlock()
		}
	}
	return st
}

func isProcessRunning(name string) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n := e.Name()
		if n == "" || n[0] < '0' || n[0] > '9' {
			continue
		}
		comm, err := os.ReadFile(filepath.Join("/proc", n, "comm"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(comm)) == name {
			return true
		}
	}
	return false
}

func queryBTAddr() (name, addr string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := executil.CommandContext(ctx, "/usr/bin/bt_demo", "addr")
	cmd.Dir = btWorkDir
	out, _ := cmd.CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "BT MAC:") {
			parts := strings.SplitN(line, "BT MAC:", 2)
			addr = strings.TrimSpace(parts[1])
		} else if strings.Contains(line, "BT NAME:") {
			parts := strings.SplitN(line, "BT NAME:", 2)
			name = strings.TrimSpace(parts[1])
		}
	}
	return name, addr
}
