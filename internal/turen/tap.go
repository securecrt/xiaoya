package turen

import (
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// This file is the client for turenproc's processed-audio tap: the
// "BF.out" R2OutServer on 127.0.0.1:30003. The stock front-end
// (beamforming + AEC on the CH6/7 amplifier loopback + noise
// suppression) publishes its final output there as an unframed
// stream of fixed 640-byte blocks — 160 float32 samples, 10 ms of
// 16 kHz mono — but only when the port is listed in the config key
// start.server (the relocated config in /data/workdir_asr_cn lists
// 30003,30017). The connection handshake is the same 1024-byte
// client-name header as the event channel.
//
// The wire floats are NOT normalized: on-device measurement
// (2026-12-08) showed quiet-room RMS ≈ 0.02, speech RMS ≈ 1–4 and
// shout peaks up to ≈ 25. ConvertSample therefore applies a fixed
// gain with a soft knee so speech lands at a healthy s16 level
// without hard-clipping shouts.
//
// This tap is the app's only microphone source. turenproc runs
// permanently and owns the ALSA device; the app never captures raw
// audio itself. Whether a frame reaches Gemini is the caller's
// routing decision (the "SPDT switch"): frames flow continuously
// and are simply dropped while no session is active.

const (
	TapDefaultAddr = "127.0.0.1:30003"

	tapBlockBytes   = 640 // 160 float32 samples = 10 ms @ 16 kHz
	tapSamplesBlock = 160
	// tapBlocksPerFrame aggregates blocks into 40 ms frames, the
	// cadence the session sender works at.
	tapBlocksPerFrame = 4

	// TapGain maps wire float units to s16: speech RMS ≈ 1–4 lands
	// at ≈ 6000–24000, room noise ≈ 0.02 lands at ≈ 130.
	TapGain = 6000.0
	// tapKnee is where the soft limiter starts compressing (10:1).
	tapKnee = 24000.0

	tapReadWindow = 5 * time.Second
)

// TapFrame is one aggregated chunk of processed mic audio.
//
// PCM is borrowed: it is valid only for the duration of the
// OnFrame call. The tap reuses its backing array for the next
// frame (the wake-daemon path allocates a fresh slice per frame,
// but callers must not depend on which source delivered it), so a
// receiver that retains the audio beyond the callback — pre-roll
// buffering, an asynchronous send — must copy it, and must not
// mutate it.
type TapFrame struct {
	PCM  []byte  // s16le, 16 kHz mono, 1280 bytes (40 ms); borrowed, see above
	RMS  float64 // s16 scale
	Peak float64 // s16 scale
}

// TapStats is a point-in-time view of the tap for the admin UI's
// debug panel.
type TapStats struct {
	Connected    bool
	BlocksPerSec int
	TotalBlocks  uint64
	RMS          float64
	Peak         float64
}

// TapClient maintains a connection to the BF.out tap and delivers
// converted frames to OnFrame. It reconnects forever until stopped:
// a missing tap (turenproc down, or an unpatched config without
// 30003 in start.server) is a state to report, not a fatal error.
type TapClient struct {
	Addr    string // empty means TapDefaultAddr
	OnFrame func(TapFrame)

	connected atomic.Bool
	total     atomic.Uint64

	mu          sync.Mutex
	lastRMS     float64
	lastPeak    float64
	secStart    time.Time
	secCount    int
	lastSecRate int
}

// Connected reports whether the tap stream is live right now.
func (c *TapClient) Connected() bool { return c.connected.Load() }

// Stats returns the current debug counters.
func (c *TapClient) Stats() TapStats {
	c.mu.Lock()
	rms, peak, rate := c.lastRMS, c.lastPeak, c.lastSecRate
	if time.Since(c.secStart) < 2*time.Second && c.secCount > rate {
		rate = c.secCount
	}
	c.mu.Unlock()
	return TapStats{
		Connected:    c.connected.Load(),
		BlocksPerSec: rate,
		TotalBlocks:  c.total.Load(),
		RMS:          rms,
		Peak:         peak,
	}
}

// Run maintains the tap connection until stopCh closes.
func (c *TapClient) Run(stopCh <-chan struct{}) {
	addr := c.Addr
	if addr == "" {
		addr = TapDefaultAddr
	}
	for {
		if stopped(stopCh) {
			return
		}
		if err := c.session(addr, stopCh); err != nil {
			log.Printf("turen tap: %v", err)
		}
		select {
		case <-stopCh:
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (c *TapClient) session(addr string, stopCh <-chan struct{}) error {
	d := net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.Dial("tcp", addr)
	if err != nil {
		return fmt.Errorf("connect %s: %w", addr, err)
	}
	defer conn.Close()
	defer c.connected.Store(false)
	stopWatching := closeOnStop(stopCh, conn)
	defer stopWatching()

	hdr := make([]byte, headerLen)
	copy(hdr, ClientName)
	if _, err := conn.Write(hdr); err != nil {
		return fmt.Errorf("send header: %w", err)
	}
	c.connected.Store(true)
	log.Printf("turen tap: streaming processed audio from %s", addr)

	block := make([]byte, tapBlockBytes)
	framePCM := make([]byte, 0, tapSamplesBlock*tapBlocksPerFrame*2)
	blocksInFrame := 0
	var frameSq float64
	var framePeak float64

	for {
		_ = conn.SetReadDeadline(time.Now().Add(tapReadWindow))
		if _, err := io.ReadFull(conn, block); err != nil {
			if stopped(stopCh) {
				return nil
			}
			return fmt.Errorf("read block: %w", err)
		}
		c.noteBlock()

		for i := 0; i < tapSamplesBlock; i++ {
			f := math.Float32frombits(binary.LittleEndian.Uint32(block[i*4:]))
			s := ConvertSample(f)
			framePCM = binary.LittleEndian.AppendUint16(framePCM, uint16(s))
			v := math.Abs(float64(s))
			frameSq += float64(s) * float64(s)
			if v > framePeak {
				framePeak = v
			}
		}
		blocksInFrame++
		if blocksInFrame < tapBlocksPerFrame {
			continue
		}
		n := float64(tapSamplesBlock * tapBlocksPerFrame)
		rms := math.Sqrt(frameSq / n)
		c.mu.Lock()
		c.lastRMS, c.lastPeak = rms, framePeak
		c.mu.Unlock()
		if c.OnFrame != nil {
			c.OnFrame(TapFrame{PCM: framePCM, RMS: rms, Peak: framePeak})
		}
		framePCM = framePCM[:0]
		blocksInFrame = 0
		frameSq = 0
		framePeak = 0
	}
}

func (c *TapClient) noteBlock() {
	c.total.Add(1)
	c.mu.Lock()
	now := time.Now()
	if c.secStart.IsZero() || now.Sub(c.secStart) >= time.Second {
		if !c.secStart.IsZero() {
			c.lastSecRate = c.secCount
		}
		c.secStart = now
		c.secCount = 0
	}
	c.secCount++
	c.mu.Unlock()
}

// ConvertSample converts one wire float to s16 with the tap gain
// and a 10:1 soft knee above tapKnee, hard-clamped to the s16
// range (±Inf clamps to full scale; NaN is silence). Exposed for
// tests and level calibration.
func ConvertSample(f float32) int16 {
	if math.IsNaN(float64(f)) {
		return 0
	}
	v := float64(f) * TapGain
	if v > tapKnee {
		v = tapKnee + (v-tapKnee)*0.1
	} else if v < -tapKnee {
		v = -tapKnee - (-v-tapKnee)*0.1
	}
	if v > 32767 {
		v = 32767
	} else if v < -32768 {
		v = -32768
	}
	return int16(v)
}
