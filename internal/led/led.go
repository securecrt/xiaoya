// Package led controls the 12-LED SN3236 RGB ring via sysfs. The four
// button-backlight LEDs (volume +, volume -, mic, play/pause) are only
// used as tactile feedback: a press flashes the button's own LED once,
// and the mic LED stays on while the microphone is muted.
//
// Mainline exposes the 36 SN3236 channels as ring:pos<N>:ch<M> nodes.
// pos is the vendor led_map order (rotation starting at ch18); every
// consecutive triple is one RGB LED in B,G,R wire order (the stock
// pixel frame order, verified on hardware). Writing all channels the
// same value is what made the ring permanently white.
package led

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
	// ringNodes: 36 channel nodes ring:pos<N>:ch<M>; pos/3 is the
	// LED index, pos%3 the B,G,R component.
	ringNodes   []ringNode
	ringCache   map[string]uint8
	cfg         config.LEDConfig
	state       State
	btConnected bool
	musicBands     [6]float64
	musicDelayBuf  [8][6]float64 // 8 frames @ 20 FPS = 400ms AV sync delay (pipe + ALSA buf)
	musicDelayIdx  int
	musicScroll    [numRingLEDs][3]float64 // scrolling melody ribbon buffer (Scroll effect)
	musicGravPos   float64                 // WLED Gravcentric peak star position (0..6)
	musicGravVel   float64                 // WLED Gravcentric peak star velocity
	musicHue       float64
	musicRot       float64 // continuous angular position 0..12 (sub-pixel smooth)
	musicEnergy    float64
	musicPitch     float64
	musicPitchAvg  float64
	musicPrevBass  float64
	musicBassAvg   float64
	musicBeatAt    time.Time
	musicBeatPower float64
	volLevel    int
	volUntil    time.Time
	demoUntil   time.Time
	errorUntil  time.Time
	frameCount  int
	flashUntil  map[string]time.Time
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
	ring := discoverRingNodes(sysfsPath)
	c := &Controller{
		sysfsDir:   sysfsPath,
		available:  len(ring) > 0,
		ringNodes:  ring,
		ringCache:  make(map[string]uint8),
		cfg:        cfg,
		state:      StateIdle,
		volLevel:   180,
		flashUntil: make(map[string]time.Time),
		lastStatus: make(map[string]uint8),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		nowFunc:    time.Now,
	}
	return c
}

// blinkOn is the blink phase for the thinking/connecting states:
// 2.5 Hz square wave, 50% duty cycle (200ms on, 200ms off). It is the
// only animation left in the fixed signal scheme; every other state is
// rendered as a steady frame, which the frame cache then sends once.
func blinkOn(elapsed float64) bool {
	return math.Mod(elapsed*2.5, 1.0) < 0.5
}

// slowBlinkOn is the Bluetooth pairing blink: 1 Hz, 50% duty.
func slowBlinkOn(elapsed float64) bool {
	return math.Mod(elapsed, 1.0) < 0.5
}

// buildChannelFrame renders the ring into 36 channel values in
// vendor led_map order: 12 LEDs x B,G,R (verified on hardware: the
// first byte of a triplet lights the blue channel), global scaled.
func buildChannelFrame(ring [numRingLEDs][3]uint8, global uint8) [numRingLEDs * 3]byte {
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
	c.clearKernelTriggers()
	go c.loop()
}

// clearKernelTriggers hands the LED ring over from the kernel's boot
// pattern trigger to userspace control.
func (c *Controller) clearKernelTriggers() {
	if c.sysfsDir == "" {
		return
	}
	matches, err := filepath.Glob(filepath.Join(c.sysfsDir, "ring:pos*:ch*", "trigger"))
	if err != nil {
		return
	}
	for _, p := range matches {
		_ = os.WriteFile(p, []byte("none"), 0o644)
	}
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

// SetBluetoothConnected drives the Bluetooth ring signal:
// blinking blue while the sink waits for a connection, steady
// blue once a device is connected.
func (c *Controller) SetBluetoothConnected(connected bool) {
	c.mu.Lock()
	c.btConnected = connected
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

// SetVolumeLevel records the current hardware speaker volume (0..255) without
// triggering the volume bar overlay (used to scale music ring brightness).
func (c *Controller) SetVolumeLevel(vol int) {
	c.mu.Lock()
	c.volLevel = clampInt(vol, 0, 255)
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
	btConnected := c.btConnected
	bands := c.musicBands
	var delayedBands [6]float64
	if st == StateMusic {
		// Delay spectrum by 400ms (8 frames @ 20 FPS) so LEDs align with the
		// acoustic output leaving the speaker after the Linux pipe + ALSA buffer.
		delayedBands = c.musicDelayBuf[c.musicDelayIdx]
		c.musicDelayBuf[c.musicDelayIdx] = bands
		c.musicDelayIdx = (c.musicDelayIdx + 1) % len(c.musicDelayBuf)

		// 1. Real loudness envelope: real music concentrates energy in 1-2
		//    narrow Goertzel bands at a time (not all 6 simultaneously), so
		//    combine peak band + RMS across bands instead of dividing by 6.
		var sumSq, maxBand float64
		for b := 0; b < 6; b++ {
			v := delayedBands[b]
			sumSq += v * v
			if v > maxBand {
				maxBand = v
			}
		}
		rmsBand := math.Sqrt(sumSq / 2.2)
		if rmsBand > 1 {
			rmsBand = 1
		}
		rawEnergy := maxBand*0.55 + rmsBand*0.45
		if rawEnergy > 1 {
			rawEnergy = 1
		}
		if rawEnergy > c.musicEnergy {
			c.musicEnergy = c.musicEnergy*0.25 + rawEnergy*0.75
		} else {
			c.musicEnergy = c.musicEnergy*0.70 + rawEnergy*0.30
		}

		// 2. Dominant melody pitch (0..1) using squared weights so the loudest
		//    melodic register dominates instead of averaging to 0.5.
		var wSum, idxSum float64
		for b := 0; b < 6; b++ {
			w := delayedBands[b] * delayedBands[b]
			wSum += w
			idxSum += w * float64(b)
		}
		if wSum > 0.015 {
			p := (idxSum / wSum) / 5.0
			c.musicPitch = c.musicPitch*0.55 + p*0.45
			if c.musicPitchAvg == 0 {
				c.musicPitchAvg = p
			} else {
				c.musicPitchAvg = c.musicPitchAvg*0.97 + p*0.03
			}
		}

		// Map relative pitch movement directly to color temperature (ZERO fake
		// time drift): low notes -> warm amber/orange (20 deg), mid vocals ->
		// emerald/cyan (170 deg), high notes -> electric blue/violet (265 deg).
		relPitch := 0.5 + (c.musicPitch-c.musicPitchAvg)*2.4
		if relPitch < 0 {
			relPitch = 0
		} else if relPitch > 1 {
			relPitch = 1
		}
		targetHue := 18.0 + relPitch*252.0 // 18 (warm red-orange) -> 144 (green) -> 200 (cyan) -> 270 (violet)
		c.musicHue = c.musicHue*0.65 + targetHue*0.35

		// 3. Tight bass-flux onset detector for crisp kick-drum pulses.
		bass := delayedBands[0]*0.70 + delayedBands[1]*0.30
		flux := bass - c.musicPrevBass
		c.musicPrevBass = bass
		c.musicBassAvg = c.musicBassAvg*0.90 + bass*0.10
		beatKick := 0.0
		if flux > 0.08 && bass > c.musicBassAvg*1.22 && bass > 0.20 && now.Sub(c.musicBeatAt) > 200*time.Millisecond {
			c.musicBeatAt = now
			pwr := flux * 4.0
			if pwr > 1.0 {
				pwr = 1.0
			}
			if pwr < 0.50 {
				pwr = 0.50
			}
			c.musicBeatPower = pwr
			beatKick = 0.22 * pwr
		}
		// Advance ring rotation smoothly: velocity follows loudness + beat impulse
		// (~0.08 LED/frame in quiet parts -> ~0.32 LED/frame in energetic chorus).
		c.musicRot = math.Mod(c.musicRot+0.06+c.musicEnergy*0.24+beatKick, float64(numRingLEDs))
		// Advance Scroll ribbon buffer: shift clockwise with smooth trail decay
		// and inject current Bass(R) / Melody-Mid(G) / Treble(B) energy at LED 0.
		for i := numRingLEDs - 1; i > 0; i-- {
			c.musicScroll[i][0] = c.musicScroll[i-1][0] * 0.80
			c.musicScroll[i][1] = c.musicScroll[i-1][1] * 0.80
			c.musicScroll[i][2] = c.musicScroll[i-1][2] * 0.80
		}
		bassE := math.Max(delayedBands[0], delayedBands[1]*0.90)
		midE := math.Max(delayedBands[2], delayedBands[3])
		highE := math.Max(delayedBands[4], delayedBands[5])
		// Punchy contrast: accentuate the strongest register so colors stay vivid
		// instead of muddying to grey-white.
		headR := math.Pow(bassE, 1.35) * 255.0
		headG := math.Pow(midE, 1.35) * 255.0
		headB := math.Pow(highE, 1.30) * 255.0
		if beatKick > 0 {
			// Crisp white-gold spark on strong kick-drum hits.
			spark := c.musicBeatPower * 120.0
			headR += spark
			headG += spark * 0.75
			headB += spark * 0.45
		}
		c.musicScroll[0] = [3]float64{headR, headG, headB}

		// WLED Gravcentric physics: loudness + beats launch the symmetric peak
		// star upward (0..6); gravity pulls it smoothly back down with bounce.
		targetPeak := 6.0 * math.Pow(c.musicEnergy, 0.95)
		if beatKick > 0 {
			targetPeak = math.Min(6.0, targetPeak+1.8*c.musicBeatPower)
		}
		if targetPeak > c.musicGravPos {
			// Launch upward smoothly with momentum.
			push := (targetPeak - c.musicGravPos) * 0.55
			if push > c.musicGravVel {
				c.musicGravVel = push
			}
		} else {
			// Gravity pulls the peak star down.
			c.musicGravVel -= 0.095
		}
		c.musicGravPos += c.musicGravVel
		if c.musicGravPos > 6.0 {
			c.musicGravPos = 6.0
			c.musicGravVel *= -0.20 // crisp top collision recoil
		} else if c.musicGravPos < 0 {
			c.musicGravPos = 0
			c.musicGravVel = 0
		}
	} else {
		c.musicDelayBuf = [8][6]float64{}
		c.musicScroll = [numRingLEDs][3]float64{}
		c.musicGravPos = 0
		c.musicGravVel = 0
		c.musicDelayIdx = 0
		c.musicEnergy = 0
	}
	bands = delayedBands
	musicScroll := c.musicScroll
	musicGravPos := c.musicGravPos
	musicHue := c.musicHue
	musicRot := c.musicRot
	musicEnergy := c.musicEnergy
	beatAge := now.Sub(c.musicBeatAt).Seconds()
	beatPower := c.musicBeatPower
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
		// Bluetooth sink: blinking blue while waiting for a
		// connection, steady blue once a device is connected.
		if btConnected || slowBlinkOn(elapsed) {
			for i := 0; i < numRingLEDs; i++ {
				ring[i] = [3]uint8{0, 90, 255}
			}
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
		// Rotating liquid-light acoustic ring (400ms AV-synced):
		//   - Volume (musicEnergy) -> rotating arc half-span (tight comet in quiet
		//     passages -> full 12-LED radiant ring in loud chorus).
		//   - Melody (musicHue)    -> pitch-driven color temperature with gentle
		//     gradient from arc center to trailing edges.
		//   - Rotation (musicRot)  -> sub-pixel smooth orbital motion whose speed
		//     breathes with loudness and kicks slightly on every drum beat.
		//   - Beat (kick onset)    -> crisp 180ms luminous highlight at arc center.
		// Perceptual gamma-2.0 brightness curve tied to hardware speaker volume
		// (0.14 cozy glow at min volume -> 1.00 full 255 peak at max volume).
		normVol := float64(volLvl) / 255.0
		volScale := 0.14 + 0.86*(normVol*normVol)
		// In music mode (outside night mode), allow full 255 dynamic range at
		// high volume so chorus/beats genuinely reach peak LED brightness.
		if !inNight && global > 0 {
			global = 255
		}
		effect := strings.ToLower(strings.TrimSpace(cfg.MusicEffect))
		if effect == "" {
			effect = "scroll"
		}

		switch effect {
		case "scroll":
			// LedFx/scottlawsonbc-inspired scrolling melody ribbon:
			// Bass(R) / Melody-Mid(G) / Treble(B) flow continuously clockwise
			// around the 12-LED ring with smooth trailing decay and beat sparks.
			for i := 0; i < numRingLEDs; i++ {
				ring[i] = [3]uint8{
					uint8(clampInt(int(math.Round(musicScroll[i][0]*volScale)), 0, 255)),
					uint8(clampInt(int(math.Round(musicScroll[i][1]*volScale)), 0, 255)),
					uint8(clampInt(int(math.Round(musicScroll[i][2]*volScale)), 0, 255)),
				}
			}

		case "energy":
			// LedFx Energy-inspired 3-band additive RGB aurora:
			// Bass (red), Melody-Mid (green/cyan), Treble (blue/violet) each
			// independently expand from the rotating origin and blend live.
			bassE := math.Max(bands[0], bands[1]*0.9)
			midE := math.Max(bands[2], bands[3])
			highE := math.Max(bands[4], bands[5])
			spanR := 6.0 * math.Pow(bassE, 1.15)
			spanG := 6.0 * math.Pow(midE, 1.15)
			spanB := 6.0 * math.Pow(highE, 1.10)
			beatFlash := 0.0
			if beatAge >= 0 && beatAge < 0.16 && beatPower > 0 {
				beatFlash = (1.0 - beatAge/0.16) * beatPower
			}
			for i := 0; i < numRingLEDs; i++ {
				d := math.Abs(float64(i) - musicRot)
				if d > float64(numRingLEDs)/2.0 {
					d = float64(numRingLEDs) - d
				}
				cov := func(span float64) float64 {
					e := span - d
					if e <= 0 {
						return 0
					}
					if e > 1 {
						return 1
					}
					return e
				}
				r := cov(spanR) * (0.45 + 0.55*bassE) * 255.0
				g := cov(spanG) * (0.45 + 0.55*midE) * 255.0
				b := cov(spanB) * (0.45 + 0.55*highE) * 255.0
				if beatFlash > 0 && d < 2.0 {
					boost := beatFlash * (1.0 - d/2.0) * 140.0
					r += boost
					g += boost * 0.85
					b += boost * 0.85
				}
				ring[i] = [3]uint8{
					uint8(clampInt(int(math.Round(r*volScale)), 0, 255)),
					uint8(clampInt(int(math.Round(g*volScale)), 0, 255)),
					uint8(clampInt(int(math.Round(b*volScale)), 0, 255)),
				}
			}

		case "grav":
			// WLED SoundReactive Gravcentric-inspired gravity-bounce visualizer:
			// Loudness & kick beats launch two symmetric white-hot peak stars
			// around the ring; gravity pulls them back down with a vivid
			// melody-colored gradient body underneath and top-collision flash.
			beatFlash := 0.0
			if beatAge >= 0 && beatAge < 0.16 && beatPower > 0 {
				beatFlash = (1.0 - beatAge/0.16) * beatPower
			}
			// Gentle slow base drift so the launch/collision axis orbits slowly.
			basePos := math.Mod(musicRot*0.35, float64(numRingLEDs))
			for i := 0; i < numRingLEDs; i++ {
				d := math.Abs(float64(i) - basePos)
				if d > float64(numRingLEDs)/2.0 {
					d = float64(numRingLEDs) - d
				}
				var r, g, bl float64
				// Body gradient underneath the bouncing gravity star.
				if d < musicGravPos {
					frac := d / math.Max(musicGravPos, 0.5)
					bodyHue := math.Mod(musicHue+frac*95.0, 360.0)
					bodyVal := (0.35 + 0.65*musicEnergy) * (0.45 + 0.55*frac)
					if beatFlash > 0 && d < 1.5 {
						bodyVal = math.Min(1.0, bodyVal+beatFlash*0.45)
					}
					br, bg, bb := hsvToRGB(bodyHue, 0.95, bodyVal)
					r, g, bl = float64(br), float64(bg), float64(bb)
				}
				// Bright gravity-bouncing peak star with soft halo.
				starDist := math.Abs(d - musicGravPos)
				if starDist < 1.25 && musicGravPos > 0.25 {
					glow := math.Pow(1.0-starDist/1.25, 1.6)
					sat := 0.18 // crisp white-hot star core
					if starDist > 0.55 {
						sat = 0.65
					}
					sr, sg, sb := hsvToRGB(math.Mod(musicHue+120.0, 360.0), sat, glow)
					r += float64(sr)
					g += float64(sg)
					bl += float64(sb)
				}
				ring[i] = [3]uint8{
					uint8(clampInt(int(math.Round(r*volScale)), 0, 255)),
					uint8(clampInt(int(math.Round(g*volScale)), 0, 255)),
					uint8(clampInt(int(math.Round(bl*volScale)), 0, 255)),
				}
			}

		default: // "arc"
			halfSpan := 0.8 + 5.2*math.Pow(musicEnergy, 1.05) // 0.8 .. 6.0 LEDs each side
			beatFlash := 0.0
			if beatAge >= 0 && beatAge < 0.18 && beatPower > 0 {
				beatFlash = (1.0 - beatAge/0.18) * beatPower
			}

			for i := 0; i < numRingLEDs; i++ {
				d := math.Abs(float64(i) - musicRot)
				if d > float64(numRingLEDs)/2.0 {
					d = float64(numRingLEDs) - d
				}
				if d >= halfSpan {
					continue
				}
				edge := halfSpan - d
				if edge > 1.0 {
					edge = 1.0
				}
				bIdx := int(d)
				if bIdx > 5 {
					bIdx = 5
				}
				bandLvl := bands[bIdx]
				if bandLvl < 0 {
					bandLvl = 0
				} else if bandLvl > 1 {
					bandLvl = 1
				}
				profile := 1.0 - 0.30*(d/halfSpan)
				val := edge * profile * (0.45 + 0.55*(0.55*musicEnergy+0.45*bandLvl))
				if val > 1.0 {
					val = 1.0
				}
				hue := math.Mod(musicHue+d*16.0, 360.0)
				sat := 1.0
				if beatFlash > 0 && d < 2.2 {
					boost := beatFlash * (1.0 - d/2.2)
					sat = math.Max(0.22, sat-boost*0.75)
					val = math.Min(1.0, val+boost*0.55)
				}
				r, g, bl := hsvToRGB(hue, sat, val*volScale)
				ring[i] = [3]uint8{r, g, bl}
			}
		}
	case st == StateClosing:
		// Dim white: farewell finished, session is winding down before
		// returning to normal idle white.
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{45, 45, 45}
		}
	default: // StateIdle
		// Dim idle glow in the configured colour, dark when disabled.
		// (Was fixed full white: the ring looked permanently white.)
		if cfg.IdleGlow {
			r, g, b := parseHexColor(cfg.IdleColor, 16, 40, 56)
			for i := 0; i < numRingLEDs; i++ {
				ring[i] = [3]uint8{r, g, b}
			}
		}
	}

	c.mu.Lock()
	c.frameCount++
	if c.frameCount%40 == 0 { // ~2s: re-assert vs external writers
		c.ringCache = make(map[string]uint8)
		c.cacheInit = false
	}
	c.applyFrameLocked(ring, global, status)
	c.mu.Unlock()
}

func (c *Controller) applyFrameLocked(ring [numRingLEDs][3]uint8, global uint8, status map[string]uint8) {
	c.applyRingLocked(ring, global)
	for name, val := range status {
		if prev, ok := c.lastStatus[name]; !c.cacheInit || !ok || prev != val {
			if c.writeValue(name, val) == nil {
				c.lastStatus[name] = val
			}
		}
	}
	c.cacheInit = true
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

// discoverRingNodes lists the 36 ring:pos<N>:ch<M> channel nodes.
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
		if err != nil || pos < 0 || pos >= numRingLEDs*3 {
			continue
		}
		nodes = append(nodes, ringNode{name: name, pos: pos})
	}
	return nodes
}

// applyRingLocked writes each channel node its B,G,R component of
// the corresponding LED, scaled by global, only on change.
func (c *Controller) applyRingLocked(ring [numRingLEDs][3]uint8, global uint8) {
	frame := buildChannelFrame(ring, global)
	for _, n := range c.ringNodes {
		v := frame[n.pos]
		if prev, ok := c.ringCache[n.name]; ok && prev == v {
			continue
		}
		if c.writeValue(n.name, v) == nil {
			c.ringCache[n.name] = v
		}
	}
}
