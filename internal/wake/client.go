// Package wake is the client for the mainline wake-demo daemon's
// Unix socket (/run/xiaoya-audio.sock): the daemon owns capture,
// VAD, KWS and (later) AEC, and streams wake events plus processed
// 40 ms s16le 16 kHz mono frames — the same frame spec the stock
// turen tap delivers, so the controller routing is unchanged.
// Wire format: 16-byte little-endian header (magic 0x5841, version,
// type, payload len, flags, seq, t_ms) + payload; control payloads
// are JSON, audio payloads are raw PCM. See WAKE-IPC-AEC.md §3.
package wake

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"xiaoya-ai/internal/turen"
)

const (
	DefaultSocket = "/run/xiaoya-audio.sock"
	magic         = 0x5841
	version       = 1
	headerLen     = 16

	msgHello   = 1
	msgWake    = 2
	msgAudio   = 3
	msgStatus  = 4
	msgControl = 5
	msgAck     = 6
)

// Stats is a point-in-time view for the admin debug panel.
type Stats struct {
	Connected   bool
	Engine      string
	Keywords    []string
	Frames      uint64
	DroppedSeq  uint64
	RMS         float64
	Peak        float64
	LastFrameAt time.Time
	DaemonMode  string
	VAD         string
	FloorDB     float64
}

// Client maintains the daemon connection, reconnecting forever
// until stopped: a missing daemon is a state to report (wake
// unavailable), not a fatal error.
type Client struct {
	Socket  string // empty means DefaultSocket
	OnWake  func(keyword string)
	OnFrame func(turen.TapFrame)

	connected atomic.Bool

	mu          sync.Mutex
	conn        net.Conn
	engine      string
	keywords    []string
	frames      uint64
	droppedSeq  uint64
	lastSeq     uint32
	seqSeen     bool
	rms, peak   float64
	lastFrameAt time.Time
	daemonMode  string
	vad         string
	floorDB     float64
	writeMu     sync.Mutex
}

func (c *Client) Connected() bool { return c.connected.Load() }

func (c *Client) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Stats{
		Connected: c.connected.Load(), Engine: c.engine,
		Keywords: append([]string(nil), c.keywords...),
		Frames:   c.frames, DroppedSeq: c.droppedSeq,
		RMS: c.rms, Peak: c.peak, LastFrameAt: c.lastFrameAt,
		DaemonMode: c.daemonMode, VAD: c.vad, FloorDB: c.floorDB,
	}
}

// SetMode tells the daemon the controller mode
// (idle|session|muted|music). Best-effort: if disconnected the
// mode is re-sent on reconnect via the caller's periodic sync.
func (c *Client) SetMode(mode string) {
	payload, _ := json.Marshal(map[string]string{"cmd": "set_mode", "mode": mode})
	c.writeFrame(msgControl, 0, payload)
}

// encodeFrame builds one wire frame (16-byte header + payload) in
// a single buffer, shared by writeFrame and the tests' fake daemon.
// A payload longer than the uint16 length field can express is
// truncated, so the declared length always matches the bytes sent
// and the stream stays framed.
func encodeFrame(typ byte, seq uint32, payload []byte) []byte {
	if len(payload) > 0xFFFF {
		payload = payload[:0xFFFF]
	}
	buf := make([]byte, headerLen+len(payload))
	binary.LittleEndian.PutUint16(buf[0:], magic)
	buf[2] = version
	buf[3] = typ
	binary.LittleEndian.PutUint16(buf[4:], uint16(len(payload)))
	binary.LittleEndian.PutUint32(buf[8:], seq)
	copy(buf[headerLen:], payload)
	return buf
}

func (c *Client) writeFrame(typ byte, seq uint32, payload []byte) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	// One Write for header+payload: a frame can never be split by
	// a failed or partial header write leaving the daemon to parse
	// payload bytes as the next header.
	_, _ = conn.Write(encodeFrame(typ, seq, payload))
}

// Run maintains the connection until stopCh closes.
func (c *Client) Run(stopCh <-chan struct{}) {
	sock := c.Socket
	if sock == "" {
		sock = DefaultSocket
	}
	for {
		select {
		case <-stopCh:
			return
		default:
		}
		if err := c.session(sock, stopCh); err != nil {
			log.Printf("wake daemon: %v", err)
		}
		select {
		case <-stopCh:
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (c *Client) session(sock string, stopCh <-chan struct{}) error {
	d := net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.Dial("unix", sock)
	if err != nil {
		return fmt.Errorf("connect %s: %w", sock, err)
	}
	defer conn.Close()
	defer c.connected.Store(false)
	c.mu.Lock()
	c.conn = conn
	c.seqSeen = false
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		c.mu.Unlock()
	}()
	stopWatching := closeOnStop(stopCh, conn)
	defer stopWatching()

	hello, _ := json.Marshal(map[string]any{"role": "ai", "version": version})
	c.writeFrame(msgHello, 0, hello)
	c.connected.Store(true)
	log.Printf("wake daemon: connected to %s", sock)

	hdr := make([]byte, headerLen)
	for {
		if _, err := io.ReadFull(conn, hdr); err != nil {
			if stopped(stopCh) {
				return nil
			}
			return fmt.Errorf("read header: %w", err)
		}
		if binary.LittleEndian.Uint16(hdr[0:]) != magic {
			return fmt.Errorf("bad magic %#x", binary.LittleEndian.Uint16(hdr[0:]))
		}
		typ := hdr[3]
		n := int(binary.LittleEndian.Uint16(hdr[4:]))
		seq := binary.LittleEndian.Uint32(hdr[8:])
		payload := make([]byte, n)
		if n > 0 {
			if _, err := io.ReadFull(conn, payload); err != nil {
				if stopped(stopCh) {
					return nil
				}
				return fmt.Errorf("read payload: %w", err)
			}
		}
		c.handle(typ, seq, payload)
	}
}

func (c *Client) handle(typ byte, seq uint32, payload []byte) {
	switch typ {
	case msgHello:
		var h struct {
			Engine   string   `json:"engine"`
			Keywords []string `json:"keywords"`
			AEC      string   `json:"aec"`
		}
		if json.Unmarshal(payload, &h) == nil {
			c.mu.Lock()
			c.engine, c.keywords = h.Engine, h.Keywords
			c.mu.Unlock()
			log.Printf("wake daemon: hello engine=%s keywords=%v aec=%s", h.Engine, h.Keywords, h.AEC)
		}
	case msgWake:
		var w struct {
			Keyword string `json:"keyword"`
		}
		if json.Unmarshal(payload, &w) == nil && w.Keyword != "" && c.OnWake != nil {
			c.OnWake(w.Keyword)
		}
	case msgAudio:
		rms, peak := pcmLevels(payload)
		c.mu.Lock()
		if c.seqSeen && seq != c.lastSeq+1 {
			if seq > c.lastSeq+1 {
				c.droppedSeq += uint64(seq - c.lastSeq - 1)
			}
		}
		c.seqSeen, c.lastSeq = true, seq
		c.frames++
		c.rms, c.peak = rms, peak
		c.lastFrameAt = time.Now()
		c.mu.Unlock()
		if c.OnFrame != nil {
			c.OnFrame(turen.TapFrame{PCM: payload, RMS: rms, Peak: peak})
		}
	case msgStatus:
		var s struct {
			VAD     string  `json:"vad"`
			Mode    string  `json:"mode"`
			FloorDB float64 `json:"floor_db"`
		}
		if json.Unmarshal(payload, &s) == nil {
			c.mu.Lock()
			c.vad, c.daemonMode, c.floorDB = s.VAD, s.Mode, s.FloorDB
			c.mu.Unlock()
		}
	case msgAck:
		log.Printf("wake daemon: ack %s", payload)
	default:
		// Unknown types are ignored for forward compatibility.
	}
}

func pcmLevels(pcm []byte) (rms, peak float64) {
	n := len(pcm) / 2
	if n == 0 {
		return 0, 0
	}
	var sq float64
	for i := 0; i < n; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[i*2:])))
		sq += v * v
		if a := math.Abs(v); a > peak {
			peak = a
		}
	}
	return math.Sqrt(sq / float64(n)), peak
}

func stopped(stopCh <-chan struct{}) bool {
	select {
	case <-stopCh:
		return true
	default:
		return false
	}
}

// closeOnStop closes conn as soon as stopCh closes, unblocking a
// pending read or write immediately. The returned func ends the
// watcher goroutine and must be called when the session ends: a
// bare "<-stopCh; conn.Close()" goroutine leaks one watcher per
// reconnect for as long as stopCh stays open.
func closeOnStop(stopCh <-chan struct{}, conn net.Conn) func() {
	done := make(chan struct{})
	go func() {
		select {
		case <-stopCh:
			_ = conn.Close()
		case <-done:
		}
	}()
	return func() { close(done) }
}
