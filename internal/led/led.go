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

// gammaLUT maps linear perceptual intensity (0..255) to SN3236 PWM (gamma 2.2)
// so low-brightness fades melt smoothly instead of snapping on/off.
var gammaLUT [256]uint8

func init() {
	for i := 0; i < 256; i++ {
		if i == 0 {
			gammaLUT[i] = 0
			continue
		}
		v := int(math.Round(255.0 * math.Pow(float64(i)/255.0, 2.2)))
		if v < 1 {
			v = 1
		}
		gammaLUT[i] = uint8(v)
	}
}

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
	StateSleep      State = "sleep"
	StateError      State = "error"
)

// Curated 4-stop analogous luxury palettes for the 40 FPS Liquid Aurora engine.
type auroraPalette [4][3]float64

var auroraPalettes = map[string]auroraPalette{
	"aurora": { // HomePod Siri: midnight indigo -> ocean blue -> violet -> rose
		{24, 38, 128}, {22, 130, 255}, {148, 52, 255}, {255, 58, 162},
	},
	"sunset": { // B&O Sunset Gold: deep wine -> coral orange -> warm amber -> soft peach
		{110, 18, 48}, {255, 82, 42}, {255, 168, 38}, {255, 118, 148},
	},
	"ocean": { // Deep Sea Starlight: midnight blue -> emerald teal -> ice cyan -> moonlight blue
		{12, 32, 98}, {14, 168, 178}, {56, 224, 245}, {44, 108, 255},
	},
	"nordic": { // Nordic Forest Aurora: deep pine -> aurora teal -> mint -> glacier blue
		{12, 72, 58}, {18, 212, 152}, {92, 245, 200}, {38, 156, 255},
	},
	"ember": { // Fireplace Vinyl Warmth: deep umber -> lava orange -> amber gold -> candle white
		{92, 22, 8}, {235, 76, 16}, {255, 162, 32}, {255, 214, 145},
	},
	"cyber": { // Cyber Neon: electric magenta -> neon violet -> cyber cyan -> ice blue
		{255, 24, 142}, {152, 36, 255}, {18, 225, 255}, {72, 118, 255},
	},
}

var auroraPaletteOrder = [5]string{"aurora", "sunset", "nordic", "ember", "ocean"}

func selectNextAutoPalette(curIdx int, moodEnergy, moodWarmth float64) int {
	// Cycle across 5 visually distinct luxury palettes (blue-purple -> warm
	// sunset -> emerald nordic -> amber ember -> deep ocean), skipping the
	// current palette and nudging toward warm/cool based on musical mood.
	next := (curIdx + 1) % len(auroraPaletteOrder)
	if moodEnergy > 0.65 && curIdx != 0 && curIdx != 1 {
		// High-energy chorus: prefer vivid aurora (0) or sunset (1)
		if moodWarmth < 0.50 {
			next = 1
		} else {
			next = 0
		}
	}
	return next
}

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
	musicDelayBuf  [16][6]float64 // 16 frames @ 40 FPS = 400ms AV sync delay (pipe + ALSA buf)
	musicDelayIdx  int
	auroraPhase1    float64 // HomePod liquid aurora primary fluid phase
	auroraPhase2    float64 // HomePod liquid aurora counter-flowing harmonic phase
	auroraSwirlVel  float64 // rhythmic beat-driven angular surge velocity
	auroraBreath    float64 // rhythmic loudness breath (0..1)
	auroraWarmth   float64 // melody-driven tone shift (0..1)
	auroraPulse    float64 // soft pearl-rose beat bloom (0..1)
	auroraVocal    float64 // adaptive vocal-formant shimmer & swell (0..1)
	auroraMoodE    float64 // slow ~5s energy average for Auto-Mood palette selection
	auroraMoodW    float64 // slow ~5s spectral warmth average for Auto-Mood selection
	auroraCurPal    auroraPalette
	auroraPalIdx    int
	auroraPalNextAt time.Time
	auroraPalInit   bool
	musicPitch     float64
	musicPitchAvg  float64
	musicPrevBass  float64
	musicBassAvg   float64
	musicPrevVocal float64
	musicVocalRef  float64
	musicBeatAt    time.Time
	musicBeatPower float64
	volLevel    int
	volUntil    time.Time
	demoUntil   time.Time
	errorUntil  time.Time
	frameCount   int
	lastReassert time.Time
	flashUntil   map[string]time.Time
	lastStatus   map[string]uint8
	cacheInit    bool
	wakeCh       chan struct{}
	stopCh       chan struct{}
	doneCh       chan struct{}
	nowFunc      func() time.Time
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
		wakeCh:     make(chan struct{}, 1),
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

func (c *Controller) notify() {
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

func (c *Controller) UpdateConfig(cfg config.LEDConfig) {
	c.mu.Lock()
	c.cfg = cfg
	c.mu.Unlock()
	c.notify()
}

func (c *Controller) SetState(st State) {
	c.mu.Lock()
	c.state = st
	c.mu.Unlock()
	c.notify()
}

// SetBluetoothConnected drives the Bluetooth ring signal:
// blinking blue while the sink waits for a connection, steady
// blue once a device is connected.
func (c *Controller) SetBluetoothConnected(connected bool) {
	c.mu.Lock()
	c.btConnected = connected
	c.mu.Unlock()
	c.notify()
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
	c.notify()
}

// FlashButton lights a button's backlight LED briefly as press feedback.
// Repeated calls (e.g. volume autorepeat) extend the flash, so the LED
// stays on while the button is held and goes out shortly after release.
func (c *Controller) FlashButton(ledName string) {
	c.mu.Lock()
	c.flashUntil[ledName] = c.nowFunc().Add(buttonFlashDuration)
	c.mu.Unlock()
	c.notify()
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
	c.notify()
}

// RunDemo triggers a 2.5-second rainbow rotation demo overlay.
func (c *Controller) RunDemo() {
	c.mu.Lock()
	c.demoUntil = c.nowFunc().Add(2500 * time.Millisecond)
	c.mu.Unlock()
	c.notify()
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

func (c *Controller) frameInterval(now time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == StateMusic || c.state == StateAlarming || c.state == StateError ||
		c.state == StateConnecting || c.state == StateThinking ||
		(c.state == StateBluetooth && !c.btConnected) ||
		now.Before(c.demoUntil) || now.Before(c.volUntil) || now.Before(c.errorUntil) {
		return 25 * time.Millisecond // 40 FPS silky animations
	}
	for _, until := range c.flashUntil {
		if now.Before(until) {
			return 25 * time.Millisecond
		}
	}
	if c.state == StateSleep {
		return 1000 * time.Millisecond // 1 Hz in low-power sleep
	}
	return 500 * time.Millisecond // 2 Hz for steady states (woken instantly via wakeCh)
}

func (c *Controller) loop() {
	defer close(c.doneCh)
	start := c.nowFunc()
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-c.stopCh:
			return
		case <-c.wakeCh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			now := c.nowFunc()
			c.renderFrame(now, now.Sub(start).Seconds())
			timer.Reset(c.frameInterval(now))
		case <-timer.C:
			now := c.nowFunc()
			c.renderFrame(now, now.Sub(start).Seconds())
			timer.Reset(c.frameInterval(now))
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
		// Delay spectrum by 400ms (16 frames @ 40 FPS) so LEDs align with
		// the acoustic output leaving the speaker after pipe + ALSA buf.
		delayedBands = c.musicDelayBuf[c.musicDelayIdx]
		c.musicDelayBuf[c.musicDelayIdx] = bands
		c.musicDelayIdx = (c.musicDelayIdx + 1) % len(c.musicDelayBuf)

		// 1. Real loudness envelope (peak band + RMS across bands).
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

		// 2. Dominant melody pitch (0..1) using squared band weights.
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

		// 3. Bass-flux onset detector for soft pearl-rose beat blooms.
		bass := delayedBands[0]*0.70 + delayedBands[1]*0.30
		flux := bass - c.musicPrevBass
		c.musicPrevBass = bass
		c.musicBassAvg = c.musicBassAvg*0.90 + bass*0.10
		beatHit := false
		if flux > 0.08 && bass > c.musicBassAvg*1.22 && bass > 0.20 && now.Sub(c.musicBeatAt) > 220*time.Millisecond {
			c.musicBeatAt = now
			pwr := flux * 4.0
			if pwr > 1.0 {
				pwr = 1.0
			}
			if pwr < 0.45 {
				pwr = 0.45
			}
			c.musicBeatPower = pwr
			beatHit = true
		}

		// 3b. Dedicated adaptive vocal-formant tracker (480 / 1050 / 2100 Hz)
		// so soft/gentle singing without heavy drums still produces vivid,
		// expressive breath swells and harmonic shimmer on the ring.
		vocal := delayedBands[2]*0.32 + delayedBands[3]*0.46 + delayedBands[4]*0.22
		vocalFlux := vocal - c.musicPrevVocal
		c.musicPrevVocal = vocal
		const minVocalRef = 0.08
		if c.musicVocalRef < minVocalRef {
			c.musicVocalRef = minVocalRef
		}
		if vocal > c.musicVocalRef {
			c.musicVocalRef = c.musicVocalRef*0.75 + vocal*0.25
		} else {
			c.musicVocalRef = c.musicVocalRef*0.985 + minVocalRef*0.015
		}
		// Presence gate: only react when there's real vocal energy above noise floor.
		vocalNorm := 0.0
		if vocal > 0.035 {
			vocalNorm = (vocal - 0.035) / (c.musicVocalRef - 0.025)
			if vocalNorm > 1.0 {
				vocalNorm = 1.0
			}
			// Boost syllable/phrase attacks so each sung word visibly lifts the light.
			if vocalFlux > 0.015 {
				vocalNorm += vocalFlux * 3.2
				if vocalNorm > 1.0 {
					vocalNorm = 1.0
				}
			}
		}
		if vocalNorm > c.auroraVocal {
			c.auroraVocal = c.auroraVocal*0.38 + vocalNorm*0.62 // ~35ms crisp vocal attack
		} else {
			c.auroraVocal = c.auroraVocal*0.84 + vocalNorm*0.16 // ~140ms velvety phrase decay
		}

		// 4. Liquid Aurora fluid dynamics (40 FPS rhythmic groove & swirl):
		// Fast attack (~45ms) + smooth release (~160ms) so every beat & vocal
		// accent produces a clear, velvety "pull-in -> bloom" groove.
		scaledE := rawEnergy * 2.4
		if vocalBreath := c.auroraVocal * 0.78; vocalBreath > scaledE {
			scaledE = vocalBreath
		}
		if scaledE > 1.0 {
			scaledE = 1.0
		}
		if scaledE > c.auroraBreath {
			c.auroraBreath = c.auroraBreath*0.45 + scaledE*0.55
		} else {
			c.auroraBreath = c.auroraBreath*0.86 + scaledE*0.14
		}
		targetWarmth := 0.5 + (c.musicPitch-c.musicPitchAvg)*2.4
		if targetWarmth < 0 {
			targetWarmth = 0
		} else if targetWarmth > 1 {
			targetWarmth = 1
		}
		c.auroraWarmth = c.auroraWarmth*0.88 + targetWarmth*0.12
		if beatHit {
			if c.musicBeatPower > c.auroraPulse {
				c.auroraPulse = c.musicBeatPower
			}
			// Smooth rotational velocity surge on each drum beat.
			c.auroraSwirlVel += 0.14 * c.musicBeatPower
			if c.auroraSwirlVel > 0.24 {
				c.auroraSwirlVel = 0.24
			}
		} else {
			c.auroraPulse *= 0.86
		}
		// Subtle melodic glide on vocal phrase onset even in drumless ballads.
		if vocalFlux > 0.025 {
			c.auroraSwirlVel += vocalFlux * 0.65
			if c.auroraSwirlVel > 0.24 {
				c.auroraSwirlVel = 0.24
			}
		}
		c.auroraSwirlVel *= 0.88
		c.auroraPhase1 += 0.018 + c.auroraBreath*0.055 + c.auroraSwirlVel
		c.auroraPhase2 -= 0.012 + c.auroraBreath*0.032 + c.auroraVocal*0.042 + c.auroraSwirlVel*0.55

		// 5. Musical Auto-Mood palette journey: smoothly crossfade (~3s) to a
		//    mood-matched palette every ~14-16s (or right on a strong beat after 12s)
		//    so the ring gracefully evolves across sections and tracks.
		c.auroraMoodE = c.auroraMoodE*0.97 + rawEnergy*0.03
		c.auroraMoodW = c.auroraMoodW*0.97 + c.musicPitch*0.03

		if !c.auroraPalInit {
			c.auroraPalIdx = 0 // start on signature HomePod Aurora
			c.auroraCurPal = auroraPalettes[auroraPaletteOrder[c.auroraPalIdx]]
			c.auroraPalNextAt = now.Add(12 * time.Second)
			c.auroraPalInit = true
		} else {
			due := now.After(c.auroraPalNextAt) || (beatHit && now.After(c.auroraPalNextAt.Add(-3*time.Second)))
			if due {
				c.auroraPalIdx = selectNextAutoPalette(c.auroraPalIdx, c.auroraMoodE, c.auroraMoodW)
				c.auroraPalNextAt = now.Add(14 * time.Second)
			}
			targetPal := auroraPalettes[auroraPaletteOrder[c.auroraPalIdx]]
			const blend = 0.022 // ~3s silky liquid crossfade at 40 FPS
			for s := 0; s < 4; s++ {
				for ch := 0; ch < 3; ch++ {
					c.auroraCurPal[s][ch] += (targetPal[s][ch] - c.auroraCurPal[s][ch]) * blend
				}
			}
		}
	} else {
		c.musicDelayBuf = [16][6]float64{}
		c.auroraBreath = 0
		c.auroraPulse = 0
		c.auroraVocal = 0
		c.musicPrevVocal = 0
		c.musicVocalRef = 0
		c.auroraPalInit = false
		c.musicDelayIdx = 0
	}
	auroraPal := c.auroraCurPal
	auroraPhase1 := c.auroraPhase1
	auroraPhase2 := c.auroraPhase2
	auroraBreath := c.auroraBreath
	auroraWarmth := c.auroraWarmth
	auroraPulse := c.auroraPulse
	auroraVocal := c.auroraVocal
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
		// 40 FPS + Gamma 2.2 Liquid Aurora with automatic mood-driven palette
		// crossfading (ember / ocean / sunset / nordic / aurora / cyber).
		samplePalette := func(t float64) (float64, float64, float64) {
			t = math.Mod(t, 1.0)
			if t < 0 {
				t += 1.0
			}
			pos := t * float64(len(auroraPal))
			i0 := int(math.Floor(pos)) % len(auroraPal)
			i1 := (i0 + 1) % len(auroraPal)
			f := pos - math.Floor(pos)
			f = f * f * (3.0 - 2.0*f) // smoothstep
			return auroraPal[i0][0]*(1-f) + auroraPal[i1][0]*f,
				auroraPal[i0][1]*(1-f) + auroraPal[i1][1]*f,
				auroraPal[i0][2]*(1-f) + auroraPal[i1][2]*f
		}

		for i := 0; i < numRingLEDs; i++ {
			angle := float64(i) * (2.0 * math.Pi / float64(numRingLEDs))
			w1 := 0.5 + 0.5*math.Sin(angle+auroraPhase1)
			w2 := 0.5 + 0.5*math.Sin(2.0*angle+auroraPhase2)
			w3 := 0.5 + 0.5*math.Cos(angle-auroraPhase1*0.65)

			t := 0.15 + 0.55*w1 + 0.25*w2 + (auroraWarmth-0.5)*0.22
			r, g, b := samplePalette(t)

			spatial := 0.24 + 0.76*(0.65*w1+0.35*w3)
			lum := (0.18 + 0.82*auroraBreath) * spatial
			if lum > 1.0 {
				lum = 1.0
			}
			r *= lum
			g *= lum
			b *= lum

			if auroraVocal > 0.05 {
				// Silky vocal-formant luminous shimmer riding the counter-flowing
				// harmonic wave (w2) so every sung phrase visibly lifts and
				// breathes on the ring even during gentle acoustic passages.
				vGlow := auroraVocal * (0.18 + 0.82*w2) * 0.44
				r += (255.0 - r) * vGlow
				g += (246.0 - g) * vGlow
				b += (232.0 - b) * vGlow
			}

			if auroraPulse > 0.02 {
				bloom := auroraPulse * (0.20 + 0.80*w1) * 0.65
				r += (255.0 - r) * bloom
				g += (238.0 - g) * bloom
				b += (252.0 - b) * bloom
			}

			ring[i] = [3]uint8{
				gammaLUT[clampInt(int(math.Round(r)), 0, 255)],
				gammaLUT[clampInt(int(math.Round(g)), 0, 255)],
				gammaLUT[clampInt(int(math.Round(b)), 0, 255)],
			}
		}
	case st == StateClosing:
		// Dim white: farewell finished, session is winding down before
		// returning to normal idle white.
		for i := 0; i < numRingLEDs; i++ {
			ring[i] = [3]uint8{45, 45, 45}
		}
	case st == StateSleep:
		// Pure low-power night sleep: LED ring completely dark.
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
	if now.Sub(c.lastReassert) >= 2*time.Second { // ~2s: re-assert vs external writers
		c.lastReassert = now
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

// IsNightWindow reports whether now falls inside [startStr, endStr) when enabled.
func IsNightWindow(now time.Time, enabled bool, startStr, endStr string) bool {
	return isNightWindow(now, enabled, startStr, endStr)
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
