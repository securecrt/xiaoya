// Package input reads hardware button events from Linux evdev (adc_keypad).
package input

import (
	"bufio"
	"encoding/binary"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	evKey         = 1
	keyMute       = 113
	keyVolumeDown = 114
	keyVolumeUp   = 115
	keyPower      = 116

	longPressDuration = 1200 * time.Millisecond
)

type EventType string

const (
	EventPowerShort EventType = "power_short"
	EventPowerLong  EventType = "power_long"
	EventMute       EventType = "mute"
	EventVolUp      EventType = "vol_up"
	EventVolDown    EventType = "vol_down"
)

type Watcher struct {
	devPath string
	onEvent func(EventType)
	stopCh  chan struct{}
	doneCh  chan struct{}
	once    sync.Once
}

// NewWatcher creates a hardware button watcher. When devPath is empty it
// auto-detects "adc_keypad" from /proc/bus/input/devices, falling back to /dev/input/event2.
func NewWatcher(devPath string, onEvent func(EventType)) *Watcher {
	if devPath == "" {
		devPath = detectKeypadDevice()
	}
	return &Watcher{
		devPath: devPath,
		onEvent: onEvent,
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
}

func (w *Watcher) Start() {
	go w.run()
}

func (w *Watcher) Stop() {
	w.once.Do(func() {
		close(w.stopCh)
	})
	<-w.doneCh
}

func (w *Watcher) run() {
	defer close(w.doneCh)
	for {
		select {
		case <-w.stopCh:
			return
		default:
		}
		if err := w.readDevice(); err != nil {
			select {
			case <-w.stopCh:
				return
			case <-time.After(2 * time.Second):
			}
		}
	}
}

type inputEvent struct {
	Sec   int64
	Usec  int64
	Type  uint16
	Code  uint16
	Value int32
}

func (w *Watcher) readDevice() error {
	f, err := os.Open(w.devPath)
	if err != nil {
		return err
	}
	defer f.Close()

	// Close fd when stopCh closes so blocking Read unblocks immediately.
	go func() {
		<-w.stopCh
		_ = f.Close()
	}()

	var (
		mu             sync.Mutex
		powerTimer     *time.Timer
		powerLongFired bool
	)

	var buf [24]byte
	for {
		if _, err := io.ReadFull(f, buf[:]); err != nil {
			return err
		}
		ev := inputEvent{
			Sec:   int64(binary.LittleEndian.Uint64(buf[0:8])),
			Usec:  int64(binary.LittleEndian.Uint64(buf[8:16])),
			Type:  binary.LittleEndian.Uint16(buf[16:18]),
			Code:  binary.LittleEndian.Uint16(buf[18:20]),
			Value: int32(binary.LittleEndian.Uint32(buf[20:24])),
		}
		if ev.Type != evKey {
			continue
		}

		switch ev.Code {
		case keyPower:
			if ev.Value == 1 {
				mu.Lock()
				if powerTimer != nil {
					powerTimer.Stop()
				}
				powerLongFired = false
				powerTimer = time.AfterFunc(longPressDuration, func() {
					mu.Lock()
					powerLongFired = true
					mu.Unlock()
					w.emit(EventPowerLong)
				})
				mu.Unlock()
			} else if ev.Value == 0 {
				mu.Lock()
				if powerTimer != nil {
					powerTimer.Stop()
					powerTimer = nil
				}
				fired := powerLongFired
				powerLongFired = false
				mu.Unlock()
				if !fired {
					w.emit(EventPowerShort)
				}
			}
		case keyMute:
			if ev.Value == 1 {
				w.emit(EventMute)
			}
		case keyVolumeUp:
			if ev.Value == 1 || ev.Value == 2 {
				w.emit(EventVolUp)
			}
		case keyVolumeDown:
			if ev.Value == 1 || ev.Value == 2 {
				w.emit(EventVolDown)
			}
		}
	}
}

func (w *Watcher) emit(ev EventType) {
	if w.onEvent != nil {
		w.onEvent(ev)
	}
}

func detectKeypadDevice() string {
	f, err := os.Open("/proc/bus/input/devices")
	if err != nil {
		return "/dev/input/event2"
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	inTarget := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			inTarget = false
			continue
		}
		if strings.Contains(line, `Name="adc_keypad"`) {
			inTarget = true
		}
		if inTarget && strings.HasPrefix(line, "H: Handlers=") {
			for _, tok := range strings.Fields(strings.TrimPrefix(line, "H: Handlers=")) {
				if strings.HasPrefix(tok, "event") {
					return "/dev/input/" + tok
				}
			}
		}
	}
	return "/dev/input/event2"
}
