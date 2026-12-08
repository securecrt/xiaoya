// Package turen is a client for the stock Rokid turen wake engine
// (turenproc). The engine owns the microphone array and pushes
// serialized R2Event frames to registered clients on its event
// channel at 127.0.0.1:30200; event type 20 (LocalAwake) is the
// wake-word hit for the engine's configured word (晓雅晓雅).
//
// Wire protocol (reverse-engineered from the stock firmware and
// verified against the stock client): after the TCP connect, the
// client must immediately send exactly 1024 bytes — a NUL-terminated
// client name in a zeroed buffer ("turen.client" for the event
// channel) — or the server never registers the connection and no
// events flow. Each frame is an int32 LE body length followed by the
// serialized R2Event body; the event type is the int32 at body
// offset 12 (some frames pack extra bits into that word's high
// bytes, observed as 0xac800000|type, so the type falls back to the
// low byte when the word is out of range).
package turen

import (
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"sync/atomic"
	"time"
)

const (
	DefaultAddr = "127.0.0.1:30200"
	ClientName  = "turen.client"

	// EventLocalAwake is the wake-word event type.
	EventLocalAwake = 20

	headerLen  = 1024
	maxFrame   = 1 << 20
	readWindow = 30 * time.Second
)

// Client subscribes to turenproc's event channel and invokes OnWake
// on every LocalAwake event. It reconnects forever until stopped:
// turenproc is stopped while a conversation owns the mic, so connect
// failures are a normal state, not an error worth surfacing.
type Client struct {
	Addr    string // empty means DefaultAddr
	OnWake  func()
	OnEvent func(typ int) // optional observer, called for every event

	connected atomic.Bool
}

// Connected reports whether the event subscription is live right
// now. It drops during conversations (turenproc is stopped then)
// and whenever the engine is down.
func (c *Client) Connected() bool { return c.connected.Load() }

// Run maintains the subscription until stopCh closes.
func (c *Client) Run(stopCh <-chan struct{}) {
	addr := c.Addr
	if addr == "" {
		addr = DefaultAddr
	}
	for {
		if stopped(stopCh) {
			return
		}
		if err := c.session(addr, stopCh); err != nil {
			log.Printf("turen: %v", err)
		}
		select {
		case <-stopCh:
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (c *Client) session(addr string, stopCh <-chan struct{}) error {
	d := net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.Dial("tcp", addr)
	if err != nil {
		return fmt.Errorf("connect %s: %w", addr, err)
	}
	defer conn.Close()
	defer c.connected.Store(false)

	hdr := make([]byte, headerLen)
	copy(hdr, ClientName)
	if _, err := conn.Write(hdr); err != nil {
		return fmt.Errorf("send header: %w", err)
	}
	c.connected.Store(true)
	log.Printf("turen: subscribed to event channel %s as %q", addr, ClientName)

	lenbuf := make([]byte, 4)
	for {
		if err := readFull(conn, lenbuf, stopCh); err != nil {
			return err
		}
		n := binary.LittleEndian.Uint32(lenbuf)
		if n == 0 || n > maxFrame {
			return fmt.Errorf("bad frame length %d", n)
		}
		body := make([]byte, n)
		if err := readFull(conn, body, stopCh); err != nil {
			return err
		}
		typ := EventType(body)
		if c.OnEvent != nil {
			c.OnEvent(typ)
		}
		if typ == EventLocalAwake && c.OnWake != nil {
			c.OnWake()
		}
	}
}

// readFull is io.ReadFull with a rolling read deadline so a stopped
// client does not linger on a silent connection.
func readFull(conn net.Conn, buf []byte, stopCh <-chan struct{}) error {
	for {
		_ = conn.SetReadDeadline(time.Now().Add(readWindow))
		_, err := io.ReadFull(conn, buf)
		if err == nil {
			return nil
		}
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			if stopped(stopCh) {
				return io.EOF
			}
			continue
		}
		return err
	}
}

func stopped(stopCh <-chan struct{}) bool {
	select {
	case <-stopCh:
		return true
	default:
		return false
	}
}

// EventType extracts the R2Event type from a serialized frame body.
func EventType(body []byte) int {
	if len(body) < 16 {
		return -1
	}
	raw := int32(binary.LittleEndian.Uint32(body[12:]))
	if raw < 0 || raw > 10000 {
		return int(raw & 0xFF)
	}
	return int(raw)
}
