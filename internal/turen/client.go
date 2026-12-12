// Package turen is the client for the stock turenproc backport:
// wake events on 127.0.0.1:30200 (serialized R2Event frames,
// type 20 = LocalAwake) and processed mono audio on the BF.out
// tap 127.0.0.1:30003 (unframed 160 float32 / 10 ms blocks).
// Both servers expect a 1024-byte NUL-padded name header
// ("turen.client") immediately after connect; until it arrives
// the server does not consider the client connected.
//
// Speech gating (verified on device 2026-12-11): turenproc's
// cloud speech is never ready in the backport (no Rokid
// credentials), and R2ManagerImpl skips LocalStart (30) events
// with "speech 未准备好". The 30200 push layer itself has no
// speech gate: type 100 (ready) and type 30 frames flow to a
// connected client regardless. LocalAwake (20) is created in
// the front-end (R2ad2VBF) and pushed by the same ungated
// path, so no libspeech ready-shim is needed for wake delivery;
// the shim would only matter if a future build gates type 20
// upstream, which the event log here would show immediately
// (type 30 flowing, type 20 never arriving on a wake shout).
package turen

import (
	"encoding/binary"
	"io"
	"log"
	"math"
	"net"
	"sync/atomic"
	"time"

	"xiaoya-ai/internal/wake"
)

const (
	EventAddr = "127.0.0.1:30200"
	AudioAddr = "127.0.0.1:30003"

	eventLocalAwake = 20

	audioBlockBytes = 640 // 160 float32 = 10 ms @ 16 kHz mono
	blocksPerFrame  = 4   // aggregate to the 40 ms wake.Frame cadence
)

// Client maintains both turenproc connections while Enabled
// reports true (frontend_mode=turen). Callbacks match the
// wake-daemon client's, so the controller routes both frontends
// through onWakeWord/onMicFrame unchanged.
type Client struct {
	Enabled func() bool
	// WakeAllowed gates LocalAwake delivery. turenproc keeps
	// recognizing during a conversation (it must: BF.out is
	// the session mic source, unlike the old mic-handover era
	// when the engine was stopped while a conversation owned
	// the mic, and unlike xiaoya-frontend which takes a
	// SetMode("session") that stops wake detection). Without
	// this gate every repeated "小雅小雅" mid-session fires
	// OnWake again. Nil means always allowed.
	WakeAllowed func() bool
	OnWake      func(keyword string)
	OnFrame     func(wake.Frame)

	eventConnected atomic.Bool
	audioConnected atomic.Bool
	frames         atomic.Uint64
	wakes          atomic.Uint64
	// Last BF.out frame levels (s16 scale), for the web mic
	// meter in stock mode; wake-daemon Stats covers self mode.
	rmsBits     atomic.Uint64
	peakBits    atomic.Uint64
	lastFrameNs atomic.Int64
}

// Levels returns the latest BF.out frame RMS/peak (s16
// scale), or zeros when no frame arrived for 500 ms (mode
// switch, turenproc down) so the meter does not freeze.
func (c *Client) Levels() (rms, peak float64) {
	last := c.lastFrameNs.Load()
	if last == 0 || time.Since(time.Unix(0, last)) > 500*time.Millisecond {
		return 0, 0
	}
	return math.Float64frombits(c.rmsBits.Load()),
		math.Float64frombits(c.peakBits.Load())
}

func (c *Client) Frames() uint64 { return c.frames.Load() }

func (c *Client) Connected() bool {
	return c.eventConnected.Load() && c.audioConnected.Load()
}

func (c *Client) enabled() bool { return c.Enabled == nil || c.Enabled() }

func (c *Client) Run(stopCh <-chan struct{}) {
	go c.loop(stopCh, "event", c.eventSession)
	go c.loop(stopCh, "audio", c.audioSession)
	<-stopCh
}

func (c *Client) loop(stopCh <-chan struct{}, name string, session func(<-chan struct{}) error) {
	announced := false
	for {
		select {
		case <-stopCh:
			return
		default:
		}
		if !c.enabled() {
			announced = false
			select {
			case <-stopCh:
				return
			case <-time.After(time.Second):
			}
			continue
		}
		err := session(stopCh)
		if err != nil && c.enabled() && !announced {
			// One line per outage: turenproc takes ~10 s to
			// start listening after a mode switch.
			log.Printf("turen %s: %v (retrying)", name, err)
			announced = true
		}
		select {
		case <-stopCh:
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func dial(addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	hdr := make([]byte, 1024)
	copy(hdr, "turen.client")
	_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(hdr); err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Time{})
	return conn, nil
}

// closeOnStop unblocks a session's reads when stopCh closes or
// the frontend mode switches away from turen.
func (c *Client) closeOnStop(stopCh <-chan struct{}, conn net.Conn) func() {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-stopCh:
				conn.Close()
				return
			case <-done:
				return
			case <-t.C:
				if !c.enabled() {
					conn.Close()
					return
				}
			}
		}
	}()
	return func() { close(done) }
}

func (c *Client) eventSession(stopCh <-chan struct{}) error {
	conn, err := dial(EventAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer c.eventConnected.Store(false)
	stop := c.closeOnStop(stopCh, conn)
	defer stop()
	c.eventConnected.Store(true)
	log.Printf("turen event: connected to %s", EventAddr)

	lenBuf := make([]byte, 4)
	var lastOtherLog time.Time
	for {
		if _, err := io.ReadFull(conn, lenBuf); err != nil {
			return err
		}
		n := binary.LittleEndian.Uint32(lenBuf)
		if n == 0 || n > 1<<20 {
			return io.ErrUnexpectedEOF
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(conn, body); err != nil {
			return err
		}
		typ, strs, ok := parseEvent(body)
		if !ok {
			continue
		}
		if typ == eventLocalAwake {
			c.wakes.Add(1)
			if c.WakeAllowed != nil && !c.WakeAllowed() {
				// Session owns the mic; frontend recognition
				// continues upstream but must not re-trigger.
				if time.Since(lastOtherLog) > 30*time.Second {
					lastOtherLog = time.Now()
					log.Printf("turen event: LocalAwake ignored (session active)")
				}
				continue
			}
			log.Printf("turen event: LocalAwake strings=%q", strs)
			if c.enabled() && c.OnWake != nil {
				c.OnWake("小雅小雅")
			}
			continue
		}
		// Comming (10) precedes LocalAwake; always log it so
		// a shout that stalls before type 20 is visible.
		// LocalStart (30) loops while speech is unready; log
		// other types at most every 30 s as a liveness trace.
		if typ == 10 || time.Since(lastOtherLog) > 30*time.Second {
			lastOtherLog = time.Now()
			log.Printf("turen event: type=%d strings=%q", typ, strs)
		}
	}
}

// parseEvent decodes one serialized R2Event body: magic
// 0x76543210 at 0, int32s at 4/8, type at 12, int8 at 16,
// floats at 20/24/28, then five int16-length-prefixed
// NUL-terminated strings from 32. The type field's low byte
// is the event type; the high bytes carry a packed value on
// some frames (verified live: Comming arrived as 0xaf00000a,
// an earlier capture had 0xac800000|type for types 10/20,
// while 100 ready / 30 LocalStart are clean int32s), so mask
// to the low byte before matching.
func parseEvent(b []byte) (typ int32, strs []string, ok bool) {
	if len(b) < 32 {
		return 0, nil, false
	}
	typ = int32(b[12])
	off := 32
	for s := 0; s < 5; s++ {
		if off+2 > len(b) {
			break
		}
		sl := int(int16(binary.LittleEndian.Uint16(b[off:])))
		off += 2
		if sl < 1 || off+sl > len(b) {
			break
		}
		str := string(b[off : off+sl])
		if str[sl-1] == 0 {
			str = str[:sl-1]
		}
		if str != "" {
			strs = append(strs, str)
		}
		off += sl
	}
	return typ, strs, true
}

func (c *Client) audioSession(stopCh <-chan struct{}) error {
	conn, err := dial(AudioAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer c.audioConnected.Store(false)
	stop := c.closeOnStop(stopCh, conn)
	defer stop()
	c.audioConnected.Store(true)
	log.Printf("turen audio: connected to %s (BF.out)", AudioAddr)

	block := make([]byte, audioBlockBytes)
	pcm := make([]byte, 0, blocksPerFrame*160*2)
	for {
		if _, err := io.ReadFull(conn, block); err != nil {
			return err
		}
		pcm = appendFloatBlock(pcm, block)
		if len(pcm) < blocksPerFrame*160*2 {
			continue
		}
		rms, peak := pcmLevels(pcm)
		c.rmsBits.Store(math.Float64bits(rms))
		c.peakBits.Store(math.Float64bits(peak))
		c.lastFrameNs.Store(time.Now().UnixNano())
		c.frames.Add(1)
		if c.enabled() && c.OnFrame != nil {
			c.OnFrame(wake.Frame{PCM: pcm, RMS: rms, Peak: peak})
		}
		pcm = make([]byte, 0, blocksPerFrame*160*2)
	}
}

// appendFloatBlock converts one 160-float32 block to s16le.
// BF.out wire floats are the pre-wake-gain beam in stock
// units divided by 32768 (VBF tap, AUDIO-FRONTEND.md 11.2);
// stock units are 64x s16 scale, so s16 = wire * 512.
// (Speech peak wire ~25 -> 12800 s16; multiplying by 32767
// instead is 64x too hot and clips everything.) Clamp
// rather than wrap on transients.
func appendFloatBlock(dst, block []byte) []byte {
	for i := 0; i+4 <= len(block); i += 4 {
		f := float64(math.Float32frombits(binary.LittleEndian.Uint32(block[i:])))
		if math.IsNaN(f) {
			f = 0
		}
		v := f * 512
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		dst = binary.LittleEndian.AppendUint16(dst, uint16(int16(v)))
	}
	return dst
}

func pcmLevels(pcm []byte) (rms, peak float64) {
	var sum float64
	n := len(pcm) / 2
	for i := 0; i < n; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[i*2:])))
		sum += v * v
		if a := math.Abs(v); a > peak {
			peak = a
		}
	}
	if n > 0 {
		rms = math.Sqrt(sum / float64(n))
	}
	return rms, peak
}
