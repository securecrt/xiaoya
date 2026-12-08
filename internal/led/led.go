// Package led controls the 12-LED SN3236 RGB ring and 4 monochrome status LEDs via sysfs.
package led

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"xiaoya-ai/internal/config"
)

const (
	defaultSysfsDir = "/sys/class/leds"
	numRingLEDs     = 12
)

type State string

const (
	StateIdle       State = "idle"
	StateConnecting State = "connecting"
	StateListening  State = "listening"
	StateThinking   State = "thinking"
	StateSpeaking   State = "speaking"
	StateMuted      State = "muted"
	StateBluetooth  State = "bluetooth"
	StateError      State = "error"
)

type Controller struct {
	mu          sync.Mutex
	sysfsDir    string
	available   bool
	cfg         config.LEDConfig
	state       State
	audioLevel  float64
	volLevel    int
	volUntil    time.Time
	demoUntil   time.Time
	errorUntil  time.Time
	lastRing    [numRingLEDs][3]uint8
	lastGlobal  uint8
	lastStatus  map[string]uint8
	cacheInit   bool
	stopCh      chan struct{}
	doneCh      chan struct{}
	nowFunc     func() time.Time
}

// New creates an LED controller. If sysfsPath is empty, /sys/class/leds is used.
func New(sysfsPath string, cfg config.LEDConfig) *Controller {
	if sysfsPath == "" {
		sysfsPath = defaultSysfsDir
	}
	_, err := os.Stat(filepath.Join(sysfsPath, "rgb_global", "brightness"))
	if err == nil {
		suppressLEDKernelSpam()
	}
	c := &Controller{
		sysfsDir:   sysfsPath,
		available:  err == nil,
		cfg:        cfg,
		state:      StateIdle,
		lastStatus: make(map[string]uint8),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		nowFunc:    time.Now,
	}
	return c
}

// suppressLEDKernelSpam silences the SN3236 kernel driver, which printks
// one "[LED]sn3xxx_led_set ..." line to the serial console for every single
// sysfs brightness write. The previous attempt set console_loglevel to 3
// (via burn.sh and /proc/sys/kernel/printk), which evidently does not stop
// these messages on the Rokid 4.9 kernel, so go straight to the minimum
// console level (1: only KERN_EMERG reaches the console) through the
// klogctl syscall — the same route `dmesg -n 1` uses — and keep the /proc
// write as a belt-and-braces fallback. Messages still land in the kernel
// ring buffer, so `dmesg` remains available for debugging.
func suppressLEDKernelSpam() {
	const syslogActionConsoleLevel = 8
	_, _, _ = syscall.Syscall(syscall.SYS_SYSLOG, syslogActionConsoleLevel, 0, 1)
	_ = os.WriteFile("/proc/sys/kernel/printk", []byte("1 4 1 7\n"), 0o644)
}

// blinkOn is the blink phase for the thinking/connecting states:
// 2.5 Hz square wave, 50% duty cycle (200ms on, 200ms off). It is the
// only animation left in the fixed signal scheme; every other state is
// rendered as a steady frame, which the write cache then sends once.
func blinkOn(elapsed float64) bool {
	return math.Mod(elapsed*2.5, 1.0) < 0.5
}

// quantizeLED rounds a channel value to the nearest multiple of 8. During
// animations (breathing / rotating states) raw values drift by a few units
// every 50ms frame, which would defeat the write cache in applyFrameLocked
// and produce a sysfs write — and a kernel printk — per channel per frame.
// Quantized values repeat across frames, so unchanged channels are skipped.
func quantizeLED(v uint8) uint8 {
	q := (int(v) + 4) &^ 7
	if q > 255 {
		q = 255
	}
	return uint8(q)
}

// Start begins the 20 FPS LED animation loop.
func (c *Controller) Start() {
	go c.loop()
}

// Stop stops the animation loop and turns off all LEDs.
func (c *Controller) Stop() {
	select {
	case <-c.stopCh:
		return
	default:
		close(c.stopCh)
	}
	<-c.doneCh
	c.TurnOff()
}

func (c *Controller) UpdateConfig(cfg config.LEDConfig) {
	c.mu.Lock()
	c.cfg = cfg
	c.mu.Unlock()
}

func (c *Controller) SetState(st State) {
	c.mu.Lock()
	c.state = st
	c.mu.Unlock()
}

func (c *Controller) SetAudioLevel(level float64) {
	if level < 0 {
		level = 0
	} else if level > 1 {
		level = 1
	}
	c.mu.Lock()
	c.audioLevel = level
	c.mu.Unlock()
}

// ShowVolumeOverlay displays a 12-LED volume bar for 1.5 seconds.
func (c *Controller) ShowVolumeOverlay(vol int) {
	c.mu.Lock()
	c.volLevel = vol
	c.volUntil = c.nowFunc().Add(1500 * time.Millisecond)
	c.mu.Unlock()
}

// TriggerError flashes an error ring pattern for 2 seconds.
func (c *Controller) TriggerError() {
	c.mu.Lock()
	c.errorUntil = c.nowFunc().Add(2 * time.Second)
	c.mu.Unlock()
}

// RunDemo triggers a 2.5-second rainbow rotation demo overlay.
func (c *Controller) RunDemo() {
	c.mu.Lock()
	c.demoUntil = c.nowFunc().Add(2500 * time.Millisecond)
	c.mu.Unlock()
}

// TurnOff forces all RGB and status LEDs off immediately.
func (c *Controller) TurnOff() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.available {
		return
	}
	var zeros [numRingLEDs][3]uint8
	c.applyFrameLocked(zeros, 0, map[string]uint8{
		"net-led":    0,
		"remote-led": 0,
		"sys-led":    0,
		"xmla-led":   0,
	})
}

func (c *Controller) loop() {
	defer close(c.doneCh)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	start := c.nowFunc()

	for {
		select {
		case <-c.stopCh:
			return
		case now := <-ticker.C:
			c.renderFrame(now, now.Sub(start).Seconds())
		}
	}
}

func (c *Controller) renderFrame(now time.Time, elapsed float64) {
	c.mu.Lock()
	cfg := c.cfg
	st := c.state
	volLvl := c.volLevel
	showVol := now.Before(c.volUntil)
	showDemo := now.Before(c.demoUntil)
	showErr := now.Before(c.errorUntil)
	c.mu.Unlock()

	if !c.available {
		return
	}

	var ring [numRingLEDs][3]uint8
	global := uint8(clampInt(cfg.Brightness, 0, 255))
	inNight := isNightWindow(now, cfg.NightModeEnabled, cfg.NightStart, cfg.NightEnd)
	if inNight && !showVol && !showDemo {
		global = uint8(clampInt(cfg.NightBrightness, 0, 255))
	}

	status := map[string]uint8{
		"net-led":    0,
		"remote-led": 0,
		"sys-led":    0,
		"xmla-led":   0,
	}

	switch {
	case showDemo:
		if global < 80 {
			global = 180
		}
		for i := 0; i < numRingLEDs; i++ {
			hue := math.Mod(elapsed*180+float64(i)*30, 360)
			r, g, b := hsvToRGB(hue, 1.0, 1.0)
			ring[i] = [3]uint8{r, g, b}
		}
		status["sys-led"] = 255
	case showVol:
		if global < 40 {
			global = 120
		}
		lit := (volLvl*numRingLEDs + 127) / 255
		if volLvl > 0 && lit == 0 {
			lit = 1
		}
		for i := 0; i < numRingLEDs; i++ {
			if i < lit {
				if i >= 9 {
					ring[i] = [3]uint8{255, 140, 0}
				} else {
					ring[i] = [3]uint8{0, 220, 255}
				}
			}
		}
	case showErr || st == StateError:
		pulse := 0.25 + 0.75*math.Abs(math.Sin(elapsed*8))
		val := uint8(255 * pulse)
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{val, uint8(float64(val) * 0.2), 0}
		}
		status["remote-led"] = 255
	case st == StateMuted:
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{220, 15, 15}
		}
		status["remote-led"] = 255
	case st == StateBluetooth:
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{90, 60, 255}
		}
		status["net-led"] = 255
	case st == StateConnecting:
		// Connecting is waiting on the AI, so it shares the thinking
		// signal: flashing blue.
		if blinkOn(elapsed) {
			baseR, baseG, baseB := parseHexColor(cfg.ThinkingColor, 32, 120, 255)
			for i := 0; i < numRingLEDs; i++ {
				ring[i] = [3]uint8{baseR, baseG, baseB}
			}
		}
		status["net-led"] = 180
	case st == StateListening:
		// Green, steady: the user's turn to talk. Fixed green (not the
		// configurable ListeningColor) so the signal stays unambiguous —
		// a saved config may still carry the old cyan default.
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{0, 255, 0}
		}
		status["sys-led"] = 180
	case st == StateThinking:
		// The only flashing state: whole ring blinking in the thinking
		// colour while the AI is working on a reply.
		if blinkOn(elapsed) {
			baseR, baseG, baseB := parseHexColor(cfg.ThinkingColor, 32, 120, 255)
			for i := 0; i < numRingLEDs; i++ {
				ring[i] = [3]uint8{baseR, baseG, baseB}
			}
		}
		status["xmla-led"] = 180
	case st == StateSpeaking:
		// Steady blue (the thinking colour, not flashing): the AI is
		// talking. Green is reserved for "user's turn", so speaking must
		// not use it.
		baseR, baseG, baseB := parseHexColor(cfg.ThinkingColor, 32, 120, 255)
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{baseR, baseG, baseB}
		}
		status["sys-led"] = 255
	default: // StateIdle
		// White, steady: powered on and ready. Fixed white (not the
		// configurable IdleColor / IdleGlow) per the fixed signal scheme —
		// a saved config may still carry the old dark-blue default.
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{255, 255, 255}
		}
	}

	c.mu.Lock()
	c.applyFrameLocked(ring, global, status)
	c.mu.Unlock()
}

func (c *Controller) applyFrameLocked(ring [numRingLEDs][3]uint8, global uint8, status map[string]uint8) {
	for i := range ring {
		for ch := range ring[i] {
			ring[i][ch] = quantizeLED(ring[i][ch])
		}
	}
	if !c.cacheInit || c.lastGlobal != global {
		c.writeValue("rgb_global", global)
		c.lastGlobal = global
	}
	for i := 0; i < numRingLEDs; i++ {
		if !c.cacheInit || c.lastRing[i] != ring[i] {
			prefix := fmt.Sprintf("rgb%02d", i)
			if !c.cacheInit || c.lastRing[i][0] != ring[i][0] {
				c.writeValue(prefix+"_red", ring[i][0])
			}
			if !c.cacheInit || c.lastRing[i][1] != ring[i][1] {
				c.writeValue(prefix+"_green", ring[i][1])
			}
			if !c.cacheInit || c.lastRing[i][2] != ring[i][2] {
				c.writeValue(prefix+"_blue", ring[i][2])
			}
			c.lastRing[i] = ring[i]
		}
	}
	for name, val := range status {
		if prev, ok := c.lastStatus[name]; !c.cacheInit || !ok || prev != val {
			c.writeValue(name, val)
			c.lastStatus[name] = val
		}
	}
	c.cacheInit = true
}

func (c *Controller) writeValue(ledName string, val uint8) {
	p := filepath.Join(c.sysfsDir, ledName, "brightness")
	_ = os.WriteFile(p, []byte(strconv.Itoa(int(val))+"\n"), 0o644)
}

func isNightWindow(now time.Time, enabled bool, startStr, endStr string) bool {
	if !enabled {
		return false
	}
	startMin, ok1 := parseHHMM(startStr)
	endMin, ok2 := parseHHMM(endStr)
	if !ok1 || !ok2 || startMin == endMin {
		return false
	}
	cur := now.Hour()*60 + now.Minute()
	if startMin < endMin {
		return cur >= startMin && cur < endMin
	}
	// Overnight wrap (e.g. 23:00 -> 07:00)
	return cur >= startMin || cur < endMin
}

func parseHHMM(s string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

func parseHexColor(s string, dr, dg, db uint8) (uint8, uint8, uint8) {
	if len(s) != 7 || s[0] != '#' {
		return dr, dg, db
	}
	r, err1 := strconv.ParseUint(s[1:3], 16, 8)
	g, err2 := strconv.ParseUint(s[3:5], 16, 8)
	b, err3 := strconv.ParseUint(s[5:7], 16, 8)
	if err1 != nil || err2 != nil || err3 != nil {
		return dr, dg, db
	}
	return uint8(r), uint8(g), uint8(b)
}

func scaleRGB(r, g, b uint8, factor float64) [3]uint8 {
	if factor < 0 {
		factor = 0
	} else if factor > 1 {
		factor = 1
	}
	return [3]uint8{
		uint8(math.Round(float64(r) * factor)),
		uint8(math.Round(float64(g) * factor)),
		uint8(math.Round(float64(b) * factor)),
	}
}

func hsvToRGB(h, s, v float64) (uint8, uint8, uint8) {
	c := v * s
	x := c * (1 - math.Abs(math.Mod(h/60.0, 2)-1))
	m := v - c
	var r, g, b float64
	switch {
	case h < 60:
		r, g, b = c, x, 0
	case h < 120:
		r, g, b = x, c, 0
	case h < 180:
		r, g, b = 0, c, x
	case h < 240:
		r, g, b = 0, x, c
	case h < 300:
		r, g, b = x, 0, c
	default:
		r, g, b = c, 0, x
	}
	return uint8((r + m) * 255), uint8((g + m) * 255), uint8((b + m) * 255)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
