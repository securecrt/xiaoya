// Package led controls the 12-LED SN3236 RGB ring via sysfs. The four
// button-backlight LEDs (volume +, volume -, mic, play/pause) are only
// used as tactile feedback: a press flashes the button's own LED once,
// and the mic LED stays on while the microphone is muted.
//
// The ring is driven through the driver's frame interface,
// /sys/class/leds/rgb_global/pixel: one write of 36 raw bytes
// (12 LEDs x 3 bytes, in B,G,R order per LED) replaces the whole frame.
// This is the same interface the stock Rokid light stack uses (Lua app ->
// rokidlight -> lumenflinger -> libled_array HAL -> pixel). Writing the
// per-channel brightness nodes instead does NOT take over the ring: the
// driver's led_task keeps looping the last frame it was given (at boot,
// the stock stack's rotating boot animation) and ignores channel writes.
package led

import (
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

// Button backlight LED names (sysfs), mapped to the physical buttons on
// the top of the speaker (verified on hardware).
const (
	ButtonVolUp     = "sys-led"    // volume +
	ButtonVolDown   = "net-led"    // volume -
	ButtonMic       = "xmla-led"   // mic / mute
	ButtonPlayPause = "remote-led" // play-pause
)

// buttonFlashDuration is how long a button's backlight stays on after a
// press, as "you pressed me" feedback.
const buttonFlashDuration = 300 * time.Millisecond

const (
	StateIdle       State = "idle"
	StateConnecting State = "connecting"
	StateListening  State = "listening"
	StateThinking   State = "thinking"
	StateSpeaking   State = "speaking"
	StateMuted      State = "muted"
	StateBluetooth  State = "bluetooth"
	StateMusic      State = "music"
	StateClosing    State = "closing"
	StateAlarming   State = "alarming"
	StateError      State = "error"
)

type Controller struct {
	// lifecycleMu serializes Start/Stop so neither can be entered
	// twice concurrently (double loop, double close of stopCh).
	lifecycleMu sync.Mutex
	started     bool
	stopped     bool
	mu          sync.Mutex
	sysfsDir    string
	available   bool
	// ringNodes is the mainline backend: 36 single-channel
	// brightness nodes ring:pos<N>:ch<M> (no rgb_global/pixel).
	// Colour order per position is not yet verified on mainline,
	// so each position renders as luminance on all its channels;
	// state patterns (blink/steady/bar/spectrum shape) survive.
	ringNodes  []ringNode
	ringCache  map[string]uint8
	cfg        config.LEDConfig
	state      State
	musicBands [6]float64
	musicHue   float64
	volLevel   int
	volUntil   time.Time
	demoUntil  time.Time
	errorUntil time.Time
	lastFrame  [numRingLEDs * 3]byte
	frameInit  bool
	globalInit bool
	flashUntil map[string]time.Time
	lastStatus map[string]uint8
	cacheInit  bool
	stopCh     chan struct{}
	doneCh     chan struct{}
	nowFunc    func() time.Time
}

// New creates an LED controller. If sysfsPath is empty, /sys/class/leds is used.
func New(sysfsPath string, cfg config.LEDConfig) *Controller {
	if sysfsPath == "" {
		sysfsPath = defaultSysfsDir
	}
	_, err := os.Stat(filepath.Join(sysfsPath, "rgb_global", "pixel"))
	if err == nil {
		suppressLEDKernelSpam()
	}
	ring := discoverRingNodes(sysfsPath)
	c := &Controller{
		sysfsDir:   sysfsPath,
		available:  err == nil || len(ring) > 0,
		ringNodes:  ring,
		ringCache:  make(map[string]uint8),
		cfg:        cfg,
		state:      StateIdle,
		flashUntil: make(map[string]time.Time),
		lastStatus: make(map[string]uint8),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		nowFunc:    time.Now,
	}
	return c
}

// suppressLEDKernelSpam silences the SN3236 kernel driver, which printks
// one "[LED]sn3xxx_led_set ..." line to the serial console for every
// per-channel sysfs brightness write. The ring itself no longer uses
// those nodes (it is driven through the pixel frame interface), but the
// status LEDs and the one-time global brightness write still do, so keep
// the console at minimum level (1: only KERN_EMERG reaches the console)
// through the klogctl syscall — the same route `dmesg -n 1` uses — with
// the /proc write as a belt-and-braces fallback. Messages still land in
// the kernel ring buffer, so `dmesg` remains available for debugging.
func suppressLEDKernelSpam() {
	const syslogActionConsoleLevel = 8
	_, _, _ = syscall.Syscall(syscall.SYS_SYSLOG, syslogActionConsoleLevel, 0, 1)
	_ = os.WriteFile("/proc/sys/kernel/printk", []byte("1 4 1 7\n"), 0o644)
}

// blinkOn is the blink phase for the thinking/connecting states:
// 2.5 Hz square wave, 50% duty cycle (200ms on, 200ms off). It is the
// only animation left in the fixed signal scheme; every other state is
// rendered as a steady frame, which the frame cache then sends once.
func blinkOn(elapsed float64) bool {
	return math.Mod(elapsed*2.5, 1.0) < 0.5
}

// buildPixelFrame renders the ring into the 36-byte wire format of the
// rgb_global/pixel node: 12 LEDs x 3 bytes in B,G,R order (verified on
// hardware: the first byte of a triplet lights the blue channel), with
// the global brightness scaled in software — the pixel path has no
// separate hardware brightness scaling.
func buildPixelFrame(ring [numRingLEDs][3]uint8, global uint8) [numRingLEDs * 3]byte {
	var frame [numRingLEDs * 3]byte
	for i, px := range ring {
		frame[i*3+0] = scaleChannel(px[2], global) // blue
		frame[i*3+1] = scaleChannel(px[1], global) // green
		frame[i*3+2] = scaleChannel(px[0], global) // red
	}
	return frame
}

func scaleChannel(v, global uint8) uint8 {
	return uint8((int(v)*int(global) + 127) / 255)
}

// Start begins the 20 FPS LED animation loop. Repeated calls (and
// calls after Stop, whose channels are closed) are no-ops.
func (c *Controller) Start() {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	if c.started || c.stopped {
		return
	}
	c.started = true
	go c.loop()
}

// Stop stops the animation loop and turns off all LEDs. It is safe
// to call repeatedly and before Start.
func (c *Controller) Stop() {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	if c.stopped {
		return
	}
	c.stopped = true
	if c.started {
		close(c.stopCh)
		<-c.doneCh
	}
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

// SetAudioLevel is retained for callers that report playback/mic
// levels; the fixed signal scheme renders steady state colours and
// does not use the level, so it is intentionally a no-op.
func (c *Controller) SetAudioLevel(level float64) {}

// SetMusicSpectrum feeds real-time 6-band frequency amplitudes (0..1, bass to
// treble) into the LED ring equalizer while StateMusic is active.
func (c *Controller) SetMusicSpectrum(bands [6]float64) {
	c.mu.Lock()
	c.musicBands = bands
	c.mu.Unlock()
}

// ShowVolumeOverlay displays a 12-LED volume bar for 1.5 seconds.
func (c *Controller) ShowVolumeOverlay(vol int) {
	c.mu.Lock()
	c.volLevel = vol
	c.volUntil = c.nowFunc().Add(1500 * time.Millisecond)
	c.mu.Unlock()
}

// FlashButton lights a button's backlight LED briefly as press feedback.
// Repeated calls (e.g. volume autorepeat) extend the flash, so the LED
// stays on while the button is held and goes out shortly after release.
func (c *Controller) FlashButton(ledName string) {
	c.mu.Lock()
	c.flashUntil[ledName] = c.nowFunc().Add(buttonFlashDuration)
	c.mu.Unlock()
}

// buttonLEDState computes the four button-backlight values for one
// frame: all off, except buttons inside their press-flash window, and
// the mic LED held on for as long as the microphone is muted.
func buttonLEDState(muted bool, flashes map[string]time.Time, now time.Time) map[string]uint8 {
	status := map[string]uint8{
		ButtonVolUp:     0,
		ButtonVolDown:   0,
		ButtonMic:       0,
		ButtonPlayPause: 0,
	}
	if muted {
		status[ButtonMic] = 255
	}
	for name, until := range flashes {
		if now.Before(until) {
			if _, ok := status[name]; ok {
				status[name] = 255
			}
		}
	}
	return status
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
		ButtonVolUp:     0,
		ButtonVolDown:   0,
		ButtonMic:       0,
		ButtonPlayPause: 0,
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
	bands := c.musicBands
	if st == StateMusic {
		// Advance melody-reactive hue smoothly: slow base drift plus an extra
		// push proportional to mid/treble melodic energy.
		melody := (bands[2] + bands[3] + bands[4]) / 3.0
		c.musicHue = math.Mod(c.musicHue+1.1+melody*4.2, 360.0)
	}
	musicHue := c.musicHue
	volLvl := c.volLevel
	showVol := now.Before(c.volUntil)
	showDemo := now.Before(c.demoUntil)
	showErr := now.Before(c.errorUntil)
	flashes := make(map[string]time.Time, len(c.flashUntil))
	for name, until := range c.flashUntil {
		flashes[name] = until
	}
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

	// Button backlights: press-flash feedback, plus the mic LED held on
	// while muted. They are never used as general state indicators —
	// all state signalling happens on the ring.
	status := buttonLEDState(st == StateMuted, flashes, now)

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
	case st == StateMuted:
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{220, 15, 15}
		}
	case st == StateBluetooth:
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{90, 60, 255}
		}
	case st == StateConnecting:
		// Connecting is waiting on the AI, so it shares the thinking
		// signal: flashing blue.
		if blinkOn(elapsed) {
			baseR, baseG, baseB := parseHexColor(cfg.ThinkingColor, 32, 120, 255)
			for i := 0; i < numRingLEDs; i++ {
				ring[i] = [3]uint8{baseR, baseG, baseB}
			}
		}
	case st == StateListening:
		baseR, baseG, baseB := parseHexColor(cfg.ListeningColor, 0, 255, 0)
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{baseR, baseG, baseB}
		}
	case st == StateThinking:
		// The only flashing state: whole ring blinking in the thinking
		// colour while the AI is working on a reply.
		if blinkOn(elapsed) {
			baseR, baseG, baseB := parseHexColor(cfg.ThinkingColor, 32, 120, 255)
			for i := 0; i < numRingLEDs; i++ {
				ring[i] = [3]uint8{baseR, baseG, baseB}
			}
		}
	case st == StateSpeaking:
		baseR, baseG, baseB := parseHexColor(cfg.SpeakingColor, 32, 120, 255)
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{baseR, baseG, baseB}
		}
	case st == StateAlarming:
		// Warm amber-white pulse while an alarm/ring task is active.
		pulse := 0.25 + 0.75*math.Abs(math.Sin(elapsed*6))
		r := uint8(255 * pulse)
		g := uint8(165 * pulse)
		b := uint8(40 * pulse)
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{r, g, b}
		}
	case st == StateMusic:
		// Symmetrical 6-band dynamic neon equalizer across the 12-LED ring:
		// LEDs 0..5 (left arc) and 11..6 (right arc) mirror bass -> treble,
		// with melody-driven hue rotation and punchy peak highlights.
		for b := 0; b < 6; b++ {
			lvl := bands[b]
			if lvl < 0 {
				lvl = 0
			} else if lvl > 1 {
				lvl = 1
			}
			// Vivid gradient across bands (bass -> mid -> treble) that shifts
			// continuously with the melody.
			hue := math.Mod(musicHue+float64(b)*36.0, 360.0)
			val := 0.10 + 0.90*math.Pow(lvl, 1.1)
			sat := 1.0
			if lvl > 0.80 {
				// Crisp white-hot sparkle on strong beats.
				sat = 1.0 - (lvl-0.80)*1.6
				if sat < 0.55 {
					sat = 0.55
				}
			}
			r, g, bl := hsvToRGB(hue, sat, val)
			ring[b] = [3]uint8{r, g, bl}
			ring[numRingLEDs-1-b] = [3]uint8{r, g, bl}
		}
	case st == StateClosing:
		// Dim white: farewell finished, session is winding down before
		// returning to normal idle white.
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{45, 45, 45}
		}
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
	if len(c.ringNodes) > 0 {
		c.applyRingLocked(ring, global)
		return
	}
	// The pixel frame path is authoritative for the ring. Pin the legacy
	// global brightness node at 255 once, so nothing downstream scales
	// the frame a second time; all dimming happens in buildPixelFrame.
	// Caches are only updated after a successful write, so a
	// transient sysfs failure is retried next frame instead of
	// being remembered as already-displayed.
	if !c.globalInit && c.writeValue("rgb_global", 255) == nil {
		c.globalInit = true
	}
	frame := buildPixelFrame(ring, global)
	if !c.frameInit || c.lastFrame != frame {
		if c.writePixelFrame(frame) == nil {
			c.lastFrame = frame
			c.frameInit = true
		}
	}
	for name, val := range status {
		if prev, ok := c.lastStatus[name]; !c.cacheInit || !ok || prev != val {
			if c.writeValue(name, val) == nil {
				c.lastStatus[name] = val
			}
		}
	}
	c.cacheInit = true
}

// writePixelFrame sends one whole frame to the ring in a single write.
// The frame is what the driver's led_task then displays (and holds)
// until the next frame arrives.
func (c *Controller) writePixelFrame(frame [numRingLEDs * 3]byte) error {
	p := filepath.Join(c.sysfsDir, "rgb_global", "pixel")
	return os.WriteFile(p, frame[:], 0o644)
}

func (c *Controller) writeValue(ledName string, val uint8) error {
	p := filepath.Join(c.sysfsDir, ledName, "brightness")
	return os.WriteFile(p, []byte(strconv.Itoa(int(val))+"\n"), 0o644)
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

// ---- mainline ring backend (36 single-channel nodes) ----

type ringNode struct {
	name string // sysfs dir name, e.g. ring:pos3:ch11
	pos  int    // 0..11 around the ring
}

// discoverRingNodes lists ring:pos<N>:ch<M> nodes; empty on stock
// firmware (which has rgb_global/pixel instead).
func discoverRingNodes(sysfsDir string) []ringNode {
	entries, err := os.ReadDir(sysfsDir)
	if err != nil {
		return nil
	}
	var nodes []ringNode
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "ring:pos") {
			continue
		}
		rest := strings.TrimPrefix(name, "ring:pos")
		colon := strings.Index(rest, ":")
		if colon <= 0 {
			continue
		}
		pos, err := strconv.Atoi(rest[:colon])
		if err != nil || pos < 0 || pos >= numRingLEDs {
			continue
		}
		nodes = append(nodes, ringNode{name: name, pos: pos})
	}
	return nodes
}

// applyRingLocked writes per-position luminance (scaled by global)
// to every channel node of that position, only on change: sysfs
// writes are the expensive part, steady states write nothing.
func (c *Controller) applyRingLocked(ring [numRingLEDs][3]uint8, global uint8) {
	var lum [numRingLEDs]uint8
	for i, px := range ring {
		// Rec.601 luma; colour is dropped until the mainline
		// channel order is verified (see ringNodes comment).
		y := (int(px[0])*299 + int(px[1])*587 + int(px[2])*114) / 1000
		lum[i] = scaleChannel(uint8(y), global)
	}
	for _, n := range c.ringNodes {
		v := lum[n.pos]
		if prev, ok := c.ringCache[n.name]; ok && prev == v {
			continue
		}
		if c.writeValue(n.name, v) == nil {
			c.ringCache[n.name] = v
		}
	}
}
