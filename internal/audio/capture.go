package audio

import (
	"encoding/binary"
	"io"
	"math"
	"sync"
	"time"

	"xiaoya-ai/internal/executil"
)

const (
	CaptureSampleRate48k = 48000
	CaptureSampleRate16k = 16000
	CaptureChannels      = 8
	CaptureChunkFrames   = 3072 // 64ms @ 48kHz -> 1024 frames @ 16kHz
	CaptureChunkBytes    = CaptureChunkFrames * CaptureChannels * 4
	startupDiscardChunks = 7 // ~448ms discarded to skip PDM HPF transient
)

type CaptureSettings struct {
	MicChannel string
	MicGain    float64
	EchoMode   string
}

type Frame struct {
	PCM16k         []byte
	MicRMS         float64
	RefRMS         float64
	LoopbackActive bool
	ChannelRMS     [8]float64
}

type Capture struct {
	mu           sync.RWMutex
	settings     CaptureSettings
	isPlayingFn  func() bool
	onFrame      func(Frame)
	dcMic        *DCBlocker
	dcRef        *DCBlocker
	aec          *NLMS
	hangoverLeft int
	lastChRMS    [8]float64
	lastMicRMS   float64
	lastRefRMS   float64
	running      bool
	runMu        sync.Mutex
	genStop      chan struct{}
	genDone      chan struct{}
}

func NewCapture(settings CaptureSettings, isPlayingFn func() bool, onFrame func(Frame)) *Capture {
	return &Capture{
		settings:    settings,
		isPlayingFn: isPlayingFn,
		onFrame:     onFrame,
		dcMic:       NewDCBlocker(0.995),
		dcRef:       NewDCBlocker(0.995),
		aec:         NewNLMS(128, 0.25, 1e-4),
	}
}

func (c *Capture) UpdateSettings(s CaptureSettings) {
	c.mu.Lock()
	c.settings = s
	c.mu.Unlock()
}

func (c *Capture) Telemetry() (micRMS, refRMS float64, chRMS [8]float64, running bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastMicRMS, c.lastRefRMS, c.lastChRMS, c.running
}

// Start launches the capture loop. It is idempotent and the Capture can
// be started again after Stop — the mic handover between turenproc and
// the app depends on that.
func (c *Capture) Start() {
	c.runMu.Lock()
	if c.genStop != nil {
		c.runMu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	c.genStop, c.genDone = stopCh, doneCh
	c.runMu.Unlock()
	go c.loop(stopCh, doneCh)
}

// Stop ends the current capture generation and waits for its loop to
// exit, releasing the ALSA device. Safe to call when not started.
func (c *Capture) Stop() {
	c.runMu.Lock()
	stopCh, doneCh := c.genStop, c.genDone
	c.genStop, c.genDone = nil, nil
	c.runMu.Unlock()
	if stopCh == nil {
		return
	}
	close(stopCh)
	<-doneCh
}

func (c *Capture) loop(stopCh chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)
	for {
		select {
		case <-stopCh:
			return
		default:
		}
		_ = c.runOnce(stopCh)
		select {
		case <-stopCh:
			return
		case <-time.After(1 * time.Second):
		}
	}
}

func (c *Capture) runOnce(stopCh chan struct{}) error {
	cmd := executil.Command("arecord", "-D", "hw:0,3", "-f", "S32_LE", "-r", "48000", "-c", "8", "-t", "raw")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	c.mu.Lock()
	c.running = true
	c.dcMic.Reset()
	c.dcRef.Reset()
	c.aec.Reset()
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.running = false
		c.mu.Unlock()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	doneWatcher := make(chan struct{})
	defer close(doneWatcher)
	go func() {
		select {
		case <-stopCh:
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		case <-doneWatcher:
		}
	}()

	buf := make([]byte, CaptureChunkBytes)
	chunkCount := 0
	for {
		if _, err := io.ReadFull(stdout, buf); err != nil {
			return err
		}
		chunkCount++
		if chunkCount <= startupDiscardChunks {
			continue
		}
		c.processChunk(buf)
	}
}

func (c *Capture) processChunk(raw []byte) {
	c.mu.RLock()
	settings := c.settings
	c.mu.RUnlock()

	mic16k, ref16k, chRMS := ExtractAndDecimate48kTo16k(raw, settings.MicChannel)
	if len(mic16k) == 0 {
		return
	}

	gain := settings.MicGain
	if gain <= 0 {
		gain = 4.0
	}

	pcmOut := make([]byte, len(mic16k)*2)
	var micSq, refSq float64

	// Pass 1: DC-block and compute RMS.
	for i := range mic16k {
		m := c.dcMic.Process(mic16k[i])
		r := c.dcRef.Process(ref16k[i])
		mic16k[i] = m
		ref16k[i] = r
		micSq += m * m
		refSq += r * r
	}
	micRMS := math.Sqrt(micSq / float64(len(mic16k)))
	refRMS := math.Sqrt(refSq / float64(len(ref16k)))

	playing := c.isPlayingFn != nil && c.isPlayingFn()
	if refRMS > 20.0 || playing {
		c.hangoverLeft = 6 // ~384ms hangover tail
	} else if c.hangoverLeft > 0 {
		c.hangoverLeft--
	}
	loopbackActive := c.hangoverLeft > 0

	// Pass 2: Echo handling + gain + int16 packing.
	for i := range mic16k {
		var sample float64
		switch settings.EchoMode {
		case "none":
			sample = mic16k[i] * gain
		case "aec":
			mNorm := (mic16k[i] * gain) / 32768.0
			rNorm := ref16k[i] / 32768.0
			clean := c.aec.Process(mNorm, rNorm)
			sample = clean * 32768.0
		default: // "guard"
			if loopbackActive {
				sample = 0
			} else {
				sample = mic16k[i] * gain
			}
		}
		s16 := clampInt16(sample)
		binary.LittleEndian.PutUint16(pcmOut[i*2:], uint16(s16))
	}

	c.mu.Lock()
	c.lastChRMS = chRMS
	c.lastMicRMS = micRMS * gain
	c.lastRefRMS = refRMS
	c.mu.Unlock()

	if c.onFrame != nil {
		c.onFrame(Frame{
			PCM16k:         pcmOut,
			MicRMS:         micRMS * gain,
			RefRMS:         refRMS,
			LoopbackActive: loopbackActive,
			ChannelRMS:     chRMS,
		})
	}
}
