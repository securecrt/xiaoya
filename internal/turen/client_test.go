package turen

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

func frameWithType(raw int32) []byte {
	b := make([]byte, 52)
	binary.LittleEndian.PutUint32(b[0:], 0x76543210) // magic slot
	binary.LittleEndian.PutUint32(b[12:], uint32(raw))
	return b
}

func TestEventType(t *testing.T) {
	cases := []struct {
		raw  int32
		want int
	}{
		{20, 20},          // LocalAwake, clean
		{100, 100},        // Outserver Ready, clean
		{30, 30},          // LocalStart, clean
		{-1400897516, 20}, // LocalAwake, 0xac800014 packed (observed on device)
		{-1400897526, 10}, // Comming, 0xac80000a packed (observed on device)
		{-1, 255},         // garbage falls back to low byte
	}
	for _, tc := range cases {
		if got := EventType(frameWithType(tc.raw)); got != tc.want {
			t.Errorf("EventType(raw=%#x) = %d, want %d", tc.raw, got, tc.want)
		}
	}
	if got := EventType([]byte{1, 2, 3}); got != -1 {
		t.Errorf("EventType(short) = %d, want -1", got)
	}
}

// timeoutError is a net.Error reporting a read timeout, as a
// deadline-expired conn.Read returns.
type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

// scriptConn replays scripted Read results: each step is either
// bytes to return or an error.
type scriptConn struct {
	net.Conn
	steps []any
}

func (c *scriptConn) Read(b []byte) (int, error) {
	if len(c.steps) == 0 {
		return 0, io.EOF
	}
	step := c.steps[0]
	c.steps = c.steps[1:]
	switch v := step.(type) {
	case []byte:
		return copy(b, v), nil
	case error:
		return 0, v
	}
	return 0, io.EOF
}

func (c *scriptConn) SetReadDeadline(time.Time) error { return nil }

// A partial read followed by a deadline timeout must resume at the
// offset, not restart at buf[0]: restarting consumes the frame's
// tail as its head and misaligns every following frame.
func TestReadFullResumesAfterTimeout(t *testing.T) {
	conn := &scriptConn{steps: []any{
		[]byte("ab"),
		timeoutError{},
		[]byte("c"),
		timeoutError{},
		[]byte("def"),
	}}
	buf := make([]byte, 6)
	stop := make(chan struct{})
	if err := readFull(conn, buf, stop); err != nil {
		t.Fatalf("readFull: %v", err)
	}
	if string(buf) != "abcdef" {
		t.Fatalf("buf = %q, want %q", buf, "abcdef")
	}
}
