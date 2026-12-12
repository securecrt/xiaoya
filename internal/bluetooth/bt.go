// Package bluetooth manages Bluetooth A2DP sink speaker mode via
// the bluez-service script (BlueZ bluetoothd + bluez-alsa). The
// stock bt_demo/bsa_server stack is gone with the stock firmware;
// bluez-service owns the whole chain (dbus, bluetoothd, bluealsad,
// bluealsa-aplay, pairing agent, watchdog).
package bluetooth

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"xiaoya-ai/internal/executil"
)

const serviceScript = "/usr/local/bin/bluez-service"

// DeviceName is the advertised Bluetooth name (main.conf).
const DeviceName = "xiaoya"

type Status struct {
	ServerRunning bool `json:"server_running"`
	A2DPActive    bool `json:"a2dp_active"`
	// Connected: a device holds an A2DP sink PCM (paired and
	// connected, whether or not it is streaming right now).
	Connected  bool   `json:"connected"`
	DeviceName string `json:"device_name,omitempty"`
	Address    string `json:"address,omitempty"`
}

type Manager struct {
	mu     sync.Mutex
	active atomic.Bool

	connMu        sync.Mutex
	connCheckedAt time.Time
	connCached    bool
}

func NewManager() *Manager {
	return &Manager{}
}

// Enable starts the BlueZ A2DP sink service and waits until both
// bluetoothd and bluealsad are up. Idempotent.
func (m *Manager) Enable() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.active.Load() && isProcessRunning("bluetoothd") {
		return nil
	}
	if err := runService("start", 30*time.Second); err != nil {
		return err
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if isProcessRunning("bluetoothd") && isProcessRunning("bluealsad") {
			m.active.Store(true)
			return nil
		}
		if time.Now().After(deadline) {
			m.active.Store(false)
			return fmt.Errorf("bluez-service start: bluetoothd/bluealsad did not come up")
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// Disable stops the BlueZ A2DP sink service. Idempotent.
func (m *Manager) Disable() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.active.Store(false)
	if !isProcessRunning("bluetoothd") && !isProcessRunning("bluealsad") {
		return nil
	}
	return runService("stop", 15*time.Second)
}

// IsActive reports whether A2DP sink mode is enabled (lock-free).
// Status() reconciles it against the real processes.
func (m *Manager) IsActive() bool {
	return m.active.Load()
}

// Status returns current Bluetooth service/A2DP state.
func (m *Manager) Status() Status {
	running := isProcessRunning("bluetoothd")
	if m.active.Load() && !running {
		// Service died (or was stopped) outside our control:
		// do not keep claiming Bluetooth mode.
		m.active.Store(false)
	}
	st := Status{
		ServerRunning: running,
		A2DPActive:    m.active.Load() && isProcessRunning("bluealsad"),
	}
	if st.A2DPActive {
		st.Connected = m.connected()
	}
	if running {
		st.DeviceName = DeviceName
		st.Address = adapterAddress()
	}
	return st
}

// connected reports whether a device holds an A2DP sink PCM,
// via bluealsactl list-pcms (empty when nothing is connected,
// one a2dpsnk/source line per connected device; verified on
// hardware). Cached for 2s: Status is polled for the LED and
// the web UI, spawning a process every poll is wasteful.
func (m *Manager) connected() bool {
	m.connMu.Lock()
	defer m.connMu.Unlock()
	if time.Since(m.connCheckedAt) < 2*time.Second {
		return m.connCached
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := executil.CommandContext(ctx,
		"/usr/local/lib/bluez/root/usr/bin/bluealsactl",
		"list-pcms").Output()
	m.connCheckedAt = time.Now()
	m.connCached = err == nil && strings.Contains(string(out), "a2dpsnk")
	return m.connCached
}

func runService(action string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// Output goes to a file, not a pipe: bluez-service start
	// leaves a watchdog loop running that inherits stdout, and
	// CombinedOutput would block on the pipe until it exits
	// (i.e. forever).
	logFile, err := os.OpenFile("/tmp/bluez-service.log",
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("bluez-service %s: %w", action, err)
	}
	defer logFile.Close()
	cmd := executil.CommandContext(ctx, serviceScript, action)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("bluez-service %s: %w (see /tmp/bluez-service.log)",
			action, err)
	}
	return nil
}

// adapterAddress reads the adapter MAC from BlueZ's storage dir
// (/var/lib/bluetooth/<AA:BB:CC:DD:EE:FF>/...).
func adapterAddress() string {
	entries, err := os.ReadDir("/var/lib/bluetooth")
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() && strings.Count(e.Name(), ":") == 5 {
			return e.Name()
		}
	}
	return ""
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
