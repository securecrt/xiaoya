// Package input reads hardware button events from Linux evdev.
// On the mainline kernel the adc-keys driver exposes the four top
// buttons (mute/wifi, vol-, vol+, power) as Name="keys",
// Phys="adc-keys/input0".
package input

import (
	"encoding/binary"
	"io"
	"log"
	"os"
	"strconv"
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
// auto-detects the adc-keys device from /proc/bus/input/devices (matched
// by phys/name/KEY capability, never a hardcoded event number).
func NewWatcher(devPath string, onEvent func(EventType)) *Watcher {
	if devPath == "" {
		devPath = detectKeypadDevice()
	}
	log.Printf("buttons: using input device %q", devPath)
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
	if w.devPath == "" {
		return os.ErrNotExist
	}
	f, err := os.Open(w.devPath)
	if err != nil {
		log.Printf("buttons: open %s: %v", w.devPath, err)
		return err
	}
	log.Printf("buttons: listening on %s", w.devPath)
	defer f.Close()

	// Close fd when stopCh closes so blocking Read unblocks immediately,
	// and exit cleanly when readDevice returns so neither goroutine nor fd leaks.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-w.stopCh:
			_ = f.Close()
		case <-done:
		}
	}()

	var (
		mu             sync.Mutex
		powerTimer     *time.Timer
		powerLongFired bool
	)
	defer func() {
		mu.Lock()
		if powerTimer != nil {
			powerTimer.Stop()
			powerTimer = nil
		}
		mu.Unlock()
	}()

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

// parseInputDevices picks the adc-keys button device out of
// /proc/bus/input/devices content. A block matches when its phys is
// adc-keys/* or its name is "keys"/"adc_keypad", and it advertises
// all four button KEY codes (113..116) in its KEY bitmap. Returns
// "" when nothing matches.
func parseInputDevices(content string) string {
	for _, block := range strings.Split(content, "\n\n") {
		var name, phys, handlers, keyBitmap string
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "N: Name="):
				name = strings.Trim(strings.TrimPrefix(line, "N: Name="), `"`)
			case strings.HasPrefix(line, "P: Phys="):
				phys = strings.TrimPrefix(line, "P: Phys=")
			case strings.HasPrefix(line, "H: Handlers="):
				handlers = strings.TrimPrefix(line, "H: Handlers=")
			case strings.HasPrefix(line, "B: KEY="):
				keyBitmap = strings.TrimPrefix(line, "B: KEY=")
			}
		}
		if !(strings.HasPrefix(phys, "adc-keys") || name == "keys" || name == "adc_keypad") {
			continue
		}
		if !keyBitmapHas(keyBitmap, keyMute, keyVolumeDown, keyVolumeUp, keyPower) {
			continue
		}
		for _, tok := range strings.Fields(handlers) {
			if strings.HasPrefix(tok, "event") {
				return "/dev/input/" + tok
			}
		}
	}
	return ""
}

// keyBitmapHas reports whether every code is set in an evdev KEY
// capability bitmap ("B: KEY=" value: space-separated hex words,
// most significant word first, 64 bits per word on arm64).
func keyBitmapHas(bitmap string, codes ...int) bool {
	words := strings.Fields(bitmap)
	if len(words) == 0 {
		return false
	}
	for _, code := range codes {
		wordIdx := len(words) - 1 - code/64
		if wordIdx < 0 {
			return false
		}
		w, err := strconv.ParseUint(words[wordIdx], 16, 64)
		if err != nil || w&(1<<(uint(code)%64)) == 0 {
			return false
		}
	}
	return true
}

func detectKeypadDevice() string {
	data, err := os.ReadFile("/proc/bus/input/devices")
	if err != nil {
		log.Printf("buttons: cannot read /proc/bus/input/devices: %v", err)
		return ""
	}
	dev := parseInputDevices(string(data))
	if dev == "" {
		log.Printf("buttons: no adc-keys device found in /proc/bus/input/devices")
	}
	return dev
}
