// Package app coordinates hardware I/O, audio streaming, Gemini Live sessions, and Web UI state.
package app

import (
	"context"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"xiaoya-ai/internal/audio"
	"xiaoya-ai/internal/bluetooth"
	"xiaoya-ai/internal/config"
	"xiaoya-ai/internal/executil"
	"xiaoya-ai/internal/gemini"
	"xiaoya-ai/internal/input"
	"xiaoya-ai/internal/kws"
	"xiaoya-ai/internal/led"
	"xiaoya-ai/internal/system"
	"xiaoya-ai/internal/turen"
)

type State string

const (
	StateIdle       State = "idle"
	StateConnecting State = "connecting"
	StateListening  State = "listening"
	StateThinking   State = "thinking"
	StateSpeaking   State = "speaking"
	StateMuted      State = "muted"
	StateBluetooth  State = "bluetooth"
)

type TranscriptEntry struct {
	ID        int64  `json:"id"`
	Role      string `json:"role"` // "user" or "model"
	Text      string `json:"text"`
	Interim   bool   `json:"interim"`
	Timestamp string `json:"timestamp"`
}

type StatusSnapshot struct {
	State           State              `json:"state"`
	Volume          int                `json:"volume"`
	Muted           bool               `json:"muted"`
	BluetoothActive bool               `json:"bluetooth_active"`
	Bluetooth       bluetooth.Status   `json:"bluetooth"`
	GeminiConnected bool               `json:"gemini_connected"`
	LastError       string             `json:"last_error"`
	MicLevel        float64            `json:"mic_level"`
	SpeakerLevel    float64            `json:"speaker_level"`
	ChannelRMS      [8]float64         `json:"channel_rms"`
	CaptureRunning  bool               `json:"capture_running"`
	WakeWord        kws.Status         `json:"wake_word"`
	System          system.Status      `json:"system"`
	Config          config.Config      `json:"config"`
	Presets         []config.Preset    `json:"presets"`
	Voices          []string           `json:"voices"`
	Transcripts     []TranscriptEntry  `json:"transcripts"`
}

type SSEEvent struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

type Controller struct {
	cfgMgr      *config.Manager
	ledCtrl     *led.Controller
	playback    *audio.Playback
	capture     *audio.Capture
	buttons     *input.Watcher
	btMgr       *bluetooth.Manager
	spotter     *kws.Spotter
	turenClient *turen.Client

	turenStarted   bool
	spotterStarted bool

	lastWakeKeyword string
	lastWakeAt      time.Time

	micMu    sync.Mutex
	micOwner micOwnerKind

	mu                sync.Mutex
	state             State
	muted             bool
	greetingActive    bool
	wakeAckActive     bool
	micHoldUntil      time.Time
	volume            int
	session           *gemini.Session
	resumeHandle      string
	reconnectAttempts int
	connectedAt       time.Time
	lastError         string
	lastActivityAt    time.Time
	lastTurnDoneAt    time.Time
	transcripts       []TranscriptEntry
	nextTranscriptID  int64
	activeUserIdx     int
	activeModelIdx    int

	sysMu     sync.RWMutex
	cachedSys system.Status
	cachedBT  bluetooth.Status

	subMu       sync.Mutex
	subscribers map[chan SSEEvent]struct{}

	stopCh chan struct{}
	doneCh chan struct{}
	once   sync.Once
}

func NewController(cfgMgr *config.Manager, hardwareEnabled bool) *Controller {
	cfg := cfgMgr.Get()
	vol := cfg.Audio.Volume
	if hardwareEnabled {
		if _, err := audio.SetMasterVolume(vol); err != nil {
			log.Printf("warn: set initial volume %d failed: %v", vol, err)
		}
	}

	ledPath := "/sys/class/leds"
	if !hardwareEnabled {
		ledPath = "/nonexistent-leds"
	}

	c := &Controller{
		cfgMgr:         cfgMgr,
		ledCtrl:        led.New(ledPath, cfg.LED),
		playback:       audio.NewPlayback(),
		btMgr:          bluetooth.NewManager(),
		state:          StateIdle,
		volume:         vol,
		activeUserIdx:  -1,
		activeModelIdx: -1,
		subscribers:    make(map[chan SSEEvent]struct{}),
		stopCh:         make(chan struct{}),
		doneCh:         make(chan struct{}),
	}

	if hardwareEnabled {
		c.capture = audio.NewCapture(
			audio.CaptureSettings{
				MicChannel: cfg.Audio.MicChannel,
				MicGain:    cfg.Audio.MicGain,
				EchoMode:   cfg.Audio.EchoMode,
			},
			c.playback.IsPlaying,
			c.onAudioFrame,
		)
		c.buttons = input.NewWatcher("", c.onButtonEvent)
		c.spotter = kws.NewSpotter(kws.Config{
			Enabled:   cfg.WakeWord.Enabled,
			Keywords:  cfg.WakeWord.Keywords,
			Score:     cfg.WakeWord.Score,
			Threshold: cfg.WakeWord.Threshold,
			Threads:   cfg.WakeWord.Threads,
		}, c.onWakeWord)
		c.turenClient = &turen.Client{
			OnWake: func() { c.onWakeWord("晓雅晓雅") },
			OnEvent: func(typ int) {
				// VAD begin/end (80/81) fire constantly; keep the log
				// for the events that explain a wake flow.
				if typ != 80 && typ != 81 {
					log.Printf("turen event: type=%d", typ)
				}
			},
		}
	}

	c.cachedSys = system.Collect()
	return c
}

func (c *Controller) Start() {
	c.ledCtrl.Start()
	c.playback.Start()
	if c.turenWakeConfigured() {
		// Stock wake engine: turenproc owns the mic while idle (the
		// boot script no longer stops it). Capture and the built-in
		// spotter stay off; the reconciler in housekeepLoop hands the
		// mic back and forth from here.
		c.startTurenClient()
	} else {
		if c.capture != nil {
			c.capture.Start()
		}
		if c.spotter != nil && !c.spotterStarted {
			c.spotter.Start()
			c.spotterStarted = true
		}
		if c.capture != nil {
			// KWS mode: turenproc must not hold the mic.
			go c.systemctl("stop", "turenproc.service")
		}
	}
	if c.buttons != nil {
		c.buttons.Start()
	}
	c.syncLEDState()
	go c.housekeepLoop()
	go c.playStartupGreeting()
}

func (c *Controller) Stop() {
	c.once.Do(func() {
		close(c.stopCh)
	})
	c.closeSession()
	if c.buttons != nil {
		c.buttons.Stop()
	}
	if c.spotter != nil && c.spotterStarted {
		c.spotter.Stop()
	}
	if c.capture != nil {
		c.capture.Stop()
	}
	c.playback.Stop()
	c.ledCtrl.Stop()
	<-c.doneCh
}

func (c *Controller) Subscribe() chan SSEEvent {
	ch := make(chan SSEEvent, 32)
	c.subMu.Lock()
	c.subscribers[ch] = struct{}{}
	c.subMu.Unlock()
	return ch
}

func (c *Controller) Unsubscribe(ch chan SSEEvent) {
	c.subMu.Lock()
	delete(c.subscribers, ch)
	c.subMu.Unlock()
}

func (c *Controller) broadcast(typ string, data any) {
	ev := SSEEvent{Type: typ, Data: data}
	c.subMu.Lock()
	for ch := range c.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
	c.subMu.Unlock()
}

// Snapshot returns the full current state for GET /api/status.
func (c *Controller) Snapshot() StatusSnapshot {
	c.mu.Lock()
	st := c.state
	vol := c.volume
	muted := c.muted
	connected := c.session != nil
	lastErr := c.lastError
	tx := make([]TranscriptEntry, len(c.transcripts))
	copy(tx, c.transcripts)
	c.mu.Unlock()

	var micRMS float64
	var chRMS [8]float64
	var capRunning bool
	if c.capture != nil {
		micRMS, _, chRMS, capRunning = c.capture.Telemetry()
	}

	c.sysMu.RLock()
	sys := c.cachedSys
	bt := c.cachedBT
	c.sysMu.RUnlock()

	return StatusSnapshot{
		State:           st,
		Volume:          vol,
		Muted:           muted,
		BluetoothActive: c.btMgr.IsActive(),
		Bluetooth:       bt,
		GeminiConnected: connected,
		LastError:       lastErr,
		MicLevel:        normalizeRMS(micRMS),
		SpeakerLevel:    c.playback.OutputLevel(),
		ChannelRMS:      chRMS,
		CaptureRunning:  capRunning,
		WakeWord:        c.spotterStatus(),
		System:          sys,
		Config:          c.cfgMgr.Get().Masked(),
		Presets:         config.BuiltInPresets(),
		Voices:          config.AvailableVoices(),
		Transcripts:     tx,
	}
}

// StartConversation connects to Gemini Live (if not already connected) and starts listening.
func (c *Controller) StartConversation() error {
	if c.turenWakeConfigured() {
		// Take the mic from turenproc before anything else; the
		// handover (~50 ms) overlaps the Gemini connect that follows.
		c.micToApp()
	}
	c.mu.Lock()
	if c.muted {
		c.muted = false
	}
	if c.state == StateBluetooth {
		c.mu.Unlock()
		_ = c.SetBluetooth(false)
		c.mu.Lock()
	}
	if c.session != nil {
		if c.state == StateSpeaking {
			c.playback.Flush()
		}
		c.state = StateListening
		c.lastActivityAt = time.Now()
		c.lastError = ""
		c.mu.Unlock()
		c.syncLEDState()
		c.broadcastStatus()
		return nil
	}
	c.state = StateConnecting
	c.reconnectAttempts = 0
	c.lastError = ""
	c.mu.Unlock()

	c.syncLEDState()
	c.broadcastStatus()

	if c.cfgMgr.Get().Audio.ChimeEnabled {
		c.playback.PlayChime(audio.ChimeStart)
	}

	if err := c.connectSession(); err != nil {
		c.mu.Lock()
		c.state = StateIdle
		c.lastError = err.Error()
		c.mu.Unlock()
		c.ledCtrl.TriggerError()
		c.syncLEDState()
		c.broadcastStatus()
		return err
	}

	c.mu.Lock()
	if c.state == StateConnecting {
		c.state = StateListening
	}
	c.lastActivityAt = time.Now()
	c.mu.Unlock()
	c.syncLEDState()
	c.broadcastStatus()
	return nil
}

// StopConversation ends the active voice turn and disconnects Gemini Live.
func (c *Controller) StopConversation() {
	c.playback.Flush()
	c.closeSession()

	c.mu.Lock()
	if c.muted {
		c.state = StateMuted
	} else if c.btMgr.IsActive() {
		c.state = StateBluetooth
	} else {
		c.state = StateIdle
	}
	c.activeUserIdx = -1
	c.activeModelIdx = -1
	c.mu.Unlock()

	if c.cfgMgr.Get().Audio.ChimeEnabled && !c.btMgr.IsActive() {
		c.playback.PlayChime(audio.ChimeStop)
	}
	c.syncLEDState()
	c.broadcastStatus()
}

// SpeakText sends a text prompt to Gemini Live so the speaker responds aloud.
func (c *Controller) SpeakText(text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("empty text")
	}

	c.mu.Lock()
	sess := c.session
	c.mu.Unlock()

	if sess == nil {
		if err := c.StartConversation(); err != nil {
			return err
		}
		c.mu.Lock()
		sess = c.session
		c.mu.Unlock()
		if sess == nil {
			return fmt.Errorf("gemini session unavailable")
		}
	}

	c.playback.Flush()
	c.appendTranscript("user", text, false)

	c.mu.Lock()
	c.state = StateThinking
	c.lastActivityAt = time.Now()
	c.activeModelIdx = -1
	c.mu.Unlock()
	c.syncLEDState()
	c.broadcastStatus()

	if err := sess.SendText(text); err != nil {
		c.mu.Lock()
		c.lastError = err.Error()
		c.mu.Unlock()
		c.broadcastStatus()
		return err
	}
	return nil
}

// SetMute toggles or explicitly sets microphone mute state.
func (c *Controller) SetMute(muted bool) {
	if muted {
		c.playback.Flush()
		c.closeSession()
	}
	c.mu.Lock()
	c.muted = muted
	if muted {
		c.state = StateMuted
	} else if c.btMgr.IsActive() {
		c.state = StateBluetooth
	} else {
		c.state = StateIdle
	}
	c.mu.Unlock()

	if muted && c.cfgMgr.Get().Audio.ChimeEnabled && !c.btMgr.IsActive() {
		c.playback.PlayChime(audio.ChimeMute)
	}
	c.syncLEDState()
	c.broadcastStatus()
}

func (c *Controller) ToggleMute() {
	c.mu.Lock()
	next := !c.muted
	c.mu.Unlock()
	c.SetMute(next)
}

// SetVolume updates hardware Master volume (0..255), shows the LED bar, and updates config.
func (c *Controller) SetVolume(vol int, persist bool) (int, error) {
	if vol < 0 {
		vol = 0
	} else if vol > 255 {
		vol = 255
	}
	if _, err := audio.SetMasterVolume(vol); err != nil {
		log.Printf("warn: amixer set Master %d: %v", vol, err)
	}
	c.mu.Lock()
	c.volume = vol
	c.mu.Unlock()

	c.ledCtrl.ShowVolumeOverlay(vol)
	if persist {
		_, _ = c.cfgMgr.Update(func(cfg *config.Config) {
			cfg.Audio.Volume = vol
		})
	}
	c.broadcastStatus()
	return vol, nil
}

// SetBluetooth enables or disables A2DP Sink speaker mode.
func (c *Controller) SetBluetooth(enabled bool) error {
	if enabled {
		c.playback.Flush()
		c.closeSession()
		if c.cfgMgr.Get().Audio.ChimeEnabled {
			c.playback.PlayChime(audio.ChimeBTOn)
			time.Sleep(280 * time.Millisecond)
		}
		if err := c.btMgr.Enable(); err != nil {
			c.mu.Lock()
			c.lastError = err.Error()
			c.mu.Unlock()
			c.ledCtrl.TriggerError()
			c.broadcastStatus()
			return err
		}
		c.mu.Lock()
		c.state = StateBluetooth
		c.lastError = ""
		c.mu.Unlock()
	} else {
		if err := c.btMgr.Disable(); err != nil {
			return err
		}
		c.mu.Lock()
		if c.muted {
			c.state = StateMuted
		} else {
			c.state = StateIdle
		}
		c.mu.Unlock()
		if c.cfgMgr.Get().Audio.ChimeEnabled {
			c.playback.PlayChime(audio.ChimeBTOff)
		}
	}
	c.refreshSysStatus()
	c.syncLEDState()
	c.broadcastStatus()
	return nil
}

// ApplyConfig applies updated configuration to live subsystems and resets Gemini session if needed.
func (c *Controller) ApplyConfig(oldCfg, newCfg config.Config) {
	if newCfg.Audio.Volume != oldCfg.Audio.Volume {
		_, _ = c.SetVolume(newCfg.Audio.Volume, false)
	}
	if c.capture != nil {
		c.capture.UpdateSettings(audio.CaptureSettings{
			MicChannel: newCfg.Audio.MicChannel,
			MicGain:    newCfg.Audio.MicGain,
			EchoMode:   newCfg.Audio.EchoMode,
		})
	}
	c.ledCtrl.UpdateConfig(newCfg.LED)
	if c.spotter != nil {
		c.spotter.UpdateConfig(kws.Config{
			Enabled:   newCfg.WakeWord.Enabled,
			Keywords:  newCfg.WakeWord.Keywords,
			Score:     newCfg.WakeWord.Score,
			Threshold: newCfg.WakeWord.Threshold,
			Threads:   newCfg.WakeWord.Threads,
		})
	}
	if oldCfg.WakeWord.Source != newCfg.WakeWord.Source {
		if newCfg.WakeWord.Source == config.WakeSourceTuren {
			c.startTurenClient()
			// Force the reconciler to re-evaluate mic ownership.
			c.micMu.Lock()
			c.micOwner = micUnknown
			c.micMu.Unlock()
		} else {
			if c.capture != nil {
				c.capture.Start()
			}
			if c.spotter != nil && !c.spotterStarted {
				c.spotter.Start()
				c.spotterStarted = true
			}
			go c.systemctl("stop", "turenproc.service")
			c.micMu.Lock()
			c.micOwner = micApp
			c.micMu.Unlock()
		}
	} else if newCfg.WakeWord.Source == config.WakeSourceTuren && newCfg.WakeWord.Enabled {
		// Wake was disabled at boot, so the client never started.
		c.startTurenClient()
	}

	geminiChanged := oldCfg.Gemini.APIKey != newCfg.Gemini.APIKey ||
		oldCfg.Gemini.APIBaseURL != newCfg.Gemini.APIBaseURL ||
		oldCfg.Gemini.ProxyURL != newCfg.Gemini.ProxyURL ||
		oldCfg.Gemini.Model != newCfg.Gemini.Model ||
		oldCfg.Gemini.Voice != newCfg.Gemini.Voice ||
		oldCfg.Gemini.SystemPrompt != newCfg.Gemini.SystemPrompt ||
		oldCfg.Gemini.GoogleSearch != newCfg.Gemini.GoogleSearch ||
		oldCfg.Gemini.ThinkingLevel != newCfg.Gemini.ThinkingLevel

	if geminiChanged {
		c.mu.Lock()
		c.resumeHandle = ""
		wasActive := c.session != nil
		c.mu.Unlock()
		if wasActive {
			c.closeSession()
			go func() {
				_ = c.StartConversation()
			}()
		}
	}
	c.broadcastStatus()
}

func (c *Controller) ClearHistory() {
	c.mu.Lock()
	c.transcripts = nil
	c.activeUserIdx = -1
	c.activeModelIdx = -1
	c.resumeHandle = ""
	c.mu.Unlock()
	c.broadcast("transcripts", []TranscriptEntry{})
}

func (c *Controller) TriggerLEDDemo() {
	c.ledCtrl.RunDemo()
}

func (c *Controller) PlayTestChime() {
	c.playback.PlayChime(audio.ChimeStart)
}

// playStartupGreeting speaks the configured greeting line once, shortly
// after boot, in a throwaway Gemini session that is closed as soon as
// the line has been spoken (see onGeminiTurnComplete). It is skipped
// when the speaker is muted, in Bluetooth mode, or already in a
// conversation, and it gives up quietly if the session cannot connect.
//
// The speaker has no RTC battery: until NTP syncs, the clock sits in
// 2019 and every TLS handshake fails ("certificate has expired or is
// not yet valid"). The greeting therefore waits for a sane clock
// before connecting, and retries the connect once after a short delay.
func (c *Controller) playStartupGreeting() {
	cfg := c.cfgMgr.Get()
	if !cfg.Audio.GreetingEnabled {
		return
	}
	text := strings.TrimSpace(cfg.Audio.GreetingText)
	if text == "" {
		return
	}

	// Let capture/playback settle before opening the session.
	select {
	case <-c.stopCh:
		return
	case <-time.After(1200 * time.Millisecond):
	}

	// Wait for NTP to pull the clock out of its 2019 factory default.
	// Durations use the monotonic clock, so the wrong wall clock does
	// not break the timeout; only the year check reads wall time.
	for i := 0; i < 18 && time.Now().Year() < 2025; i++ {
		select {
		case <-c.stopCh:
			return
		case <-time.After(5 * time.Second):
		}
	}

	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-c.stopCh:
				return
			case <-time.After(5 * time.Second):
			}
		}
		if c.tryGreeting(text) {
			return
		}
	}
}

// tryGreeting makes one greeting attempt and reports whether the
// greeting was handed to a live session (or legitimately skipped
// because the speaker got busy in the meantime).
func (c *Controller) tryGreeting(text string) bool {
	c.mu.Lock()
	busy := c.muted || c.session != nil
	c.mu.Unlock()
	if busy || c.btMgr.IsActive() {
		return true
	}

	if err := c.StartConversation(); err != nil {
		log.Printf("startup greeting attempt failed: %v", err)
		return false
	}

	c.mu.Lock()
	sess := c.session
	if sess != nil {
		c.greetingActive = true
		c.state = StateThinking
		c.lastActivityAt = time.Now()
		c.micHoldUntil = time.Now().Add(10 * time.Second)
	}
	c.mu.Unlock()
	if sess == nil {
		return false
	}
	c.syncLEDState()
	c.broadcastStatus()

	prompt := "请一字不差地说出这句开场白，不要添加任何其他内容：" + text
	if err := sess.SendText(prompt); err != nil {
		log.Printf("startup greeting send failed: %v", err)
		c.mu.Lock()
		c.greetingActive = false
		c.mu.Unlock()
		c.StopConversation()
		return false
	}
	return true
}

func (c *Controller) connectSession() error {
	cfg := c.cfgMgr.Get()
	c.mu.Lock()
	handle := c.resumeHandle
	c.mu.Unlock()

	log.Printf("gemini connecting (model=%s voice=%s googleSearch=%v)", cfg.Gemini.Model, cfg.Gemini.Voice, cfg.Gemini.GoogleSearch)

	now := time.Now()
	_, offsetSec := now.Zone()
	offsetHours := offsetSec / 3600
	sysPrompt := fmt.Sprintf(
		"%s\n\n[设备时间与位置参考：音箱当前所在时区为 %s（UTC%+d），建立连接时的本地时间为 %s（%s）。当用户询问当前时间、日期或早晚时，请务必按该本地时区和当前时间推算回答，不要默认使用北京时间。]",
		cfg.Gemini.SystemPrompt,
		now.Location().String(),
		offsetHours,
		now.Format("2006-01-02 15:04:05 Monday"),
		now.Format("MST -07:00"),
	)

	dial := func(googleSearch bool) (*gemini.Session, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return gemini.Connect(ctx, gemini.ClientConfig{
			APIKey:        cfg.Gemini.APIKey,
			BaseURL:       cfg.Gemini.APIBaseURL,
			ProxyURL:      cfg.Gemini.ProxyURL,
			Model:         cfg.Gemini.Model,
			Voice:         cfg.Gemini.Voice,
			SystemPrompt:  sysPrompt,
			GoogleSearch:  googleSearch,
			ThinkingLevel: cfg.Gemini.ThinkingLevel,
			ResumeHandle:  handle,
		}, gemini.Callbacks{
			OnAudio:            c.onGeminiAudio,
			OnInputTranscript:  c.onGeminiInputTranscript,
			OnOutputTranscript: c.onGeminiOutputTranscript,
			OnInterrupted:      c.onGeminiInterrupted,
			OnTurnComplete:     c.onGeminiTurnComplete,
			OnSessionHandle:    c.onGeminiSessionHandle,
			OnGoAway:           c.onGeminiGoAway,
			OnDisconnect:       c.onGeminiDisconnect,
		})
	}

	var fallbackNote string
	sess, err := dial(cfg.Gemini.GoogleSearch)
	if err != nil && cfg.Gemini.GoogleSearch && strings.Contains(strings.ToLower(err.Error()), "quota") {
		log.Printf("gemini quota error with googleSearch=true (%v), retrying with googleSearch=false", err)
		sess, err = dial(false)
		if err == nil {
			fallbackNote = "当前 API Key 不支持此模型的 Google Search 免费配额，已自动降级为不带搜索连接（可在后台关闭联网搜索或改用 gemini-2.5-flash-native-audio-latest）"
		}
	}
	if err != nil {
		log.Printf("gemini connect failed: %v", err)
		return err
	}

	log.Printf("gemini connected successfully")
	c.mu.Lock()
	if c.session != nil {
		c.session.Close()
	}
	c.session = sess
	c.lastError = fallbackNote
	c.connectedAt = time.Now()
	c.lastActivityAt = time.Now()
	c.mu.Unlock()
	return nil
}

func (c *Controller) closeSession() {
	c.mu.Lock()
	sess := c.session
	c.session = nil
	c.greetingActive = false
	c.wakeAckActive = false
	c.micHoldUntil = time.Time{}
	c.mu.Unlock()
	if sess != nil {
		sess.Close()
	}
}

func (c *Controller) onAudioFrame(f audio.Frame) {
	c.mu.Lock()
	sess := c.session
	st := c.state
	muted := c.muted
	c.mu.Unlock()

	if st == StateIdle && !muted && !f.LoopbackActive && c.spotter != nil && c.cfgMgr.Get().WakeWord.Source == config.WakeSourceKWS {
		c.spotter.Feed(f.PCM16k)
	}

	if muted || sess == nil || st == StateBluetooth || st == StateIdle || st == StateConnecting {
		return
	}

	// While a one-shot spoken line (wake ack / startup greeting) is
	// being delivered, the mic must not compete with it: live audio
	// streamed into the session during the model's turn gets the turn
	// preempted server-side before any audio comes back. But dropping
	// frames entirely is just as bad — the server's VAD needs trailing
	// audio to close the user's (already open) turn, and the pending
	// text turn queues behind it forever. So stream silence instead:
	// the VAD sees a clean pause, closes the user turn, and the line
	// is spoken. The hold is released on turn complete, cleared on
	// session close, and bounded by a failsafe deadline (micHoldUntil)
	// so the mic can never stay replaced for long.
	c.mu.Lock()
	holdMic := time.Now().Before(c.micHoldUntil)
	c.mu.Unlock()
	if holdMic {
		if err := sess.SendAudio(make([]byte, len(f.PCM16k))); err != nil {
			log.Printf("warn: send audio to gemini: %v", err)
		}
		return
	}

	if err := sess.SendAudio(f.PCM16k); err != nil {
		log.Printf("warn: send audio to gemini: %v", err)
		return
	}

	if f.MicRMS > 180 && !f.LoopbackActive {
		c.mu.Lock()
		c.lastActivityAt = time.Now()
		c.mu.Unlock()
	}
}

func (c *Controller) onButtonEvent(ev input.EventType) {
	log.Printf("button event: %s", ev)
	switch ev {
	case input.EventPowerShort:
		c.ledCtrl.FlashButton(led.ButtonPlayPause)
		c.mu.Lock()
		st := c.state
		c.mu.Unlock()
		switch st {
		case StateBluetooth:
			_ = c.SetBluetooth(false)
			_ = c.StartConversation()
		case StateIdle, StateMuted:
			_ = c.StartConversation()
		case StateSpeaking:
			c.playback.Flush()
			c.mu.Lock()
			c.state = StateListening
			c.lastActivityAt = time.Now()
			c.mu.Unlock()
			c.syncLEDState()
			c.broadcastStatus()
		default:
			c.StopConversation()
		}
	case input.EventPowerLong:
		c.ledCtrl.FlashButton(led.ButtonPlayPause)
		_ = c.SetBluetooth(!c.btMgr.IsActive())
	case input.EventMute:
		c.ledCtrl.FlashButton(led.ButtonMic)
		c.ToggleMute()
	case input.EventVolUp:
		c.ledCtrl.FlashButton(led.ButtonVolUp)
		c.mu.Lock()
		v := c.volume + 12
		c.mu.Unlock()
		_, _ = c.SetVolume(v, true)
	case input.EventVolDown:
		c.ledCtrl.FlashButton(led.ButtonVolDown)
		c.mu.Lock()
		v := c.volume - 12
		c.mu.Unlock()
		_, _ = c.SetVolume(v, true)
	}
}

func (c *Controller) onGeminiAudio(pcm24k []byte) {
	c.playback.WritePCM(pcm24k)
	c.mu.Lock()
	if c.session != nil && c.state != StateBluetooth && c.state != StateMuted {
		c.state = StateSpeaking
		c.lastActivityAt = time.Now()
	}
	c.mu.Unlock()
	c.syncLEDState()
}

func (c *Controller) onGeminiInputTranscript(text string, interim bool) {
	c.appendTranscript("user", text, interim)
	c.mu.Lock()
	c.lastActivityAt = time.Now()
	if !interim && c.state == StateListening {
		c.state = StateThinking
	}
	c.mu.Unlock()
	c.syncLEDState()
}

func (c *Controller) onGeminiOutputTranscript(text string) {
	c.appendTranscript("model", text, false)
	c.mu.Lock()
	c.lastActivityAt = time.Now()
	c.mu.Unlock()
}

func (c *Controller) onGeminiInterrupted() {
	c.playback.Flush()
	c.mu.Lock()
	c.activeModelIdx = -1
	if c.session != nil && !c.muted {
		c.state = StateListening
	}
	c.lastActivityAt = time.Now()
	c.mu.Unlock()
	c.syncLEDState()
	c.broadcastStatus()
}

func (c *Controller) onGeminiTurnComplete(interactionStatus string) {
	if interactionStatus == "IN_PROGRESS" {
		return
	}
	c.mu.Lock()
	c.activeUserIdx = -1
	c.activeModelIdx = -1
	c.lastTurnDoneAt = time.Now()
	c.lastActivityAt = time.Now()
	// The startup greeting is a one-shot: once its turn completes, close
	// the throwaway session and fall back to idle. If the user took over
	// the session in the meantime (state moved to Listening via a button
	// press), leave it alone.
	greetingDone := c.greetingActive && (c.state == StateSpeaking || c.state == StateThinking)
	if greetingDone {
		c.greetingActive = false
		c.micHoldUntil = time.Time{}
	}
	if c.wakeAckActive {
		c.wakeAckActive = false
		c.micHoldUntil = time.Time{}
	}
	c.mu.Unlock()
	c.broadcastStatus()
	if greetingDone {
		log.Printf("startup greeting finished; closing greeting session")
		c.StopConversation()
	}
}

func (c *Controller) onGeminiSessionHandle(handle string) {
	c.mu.Lock()
	c.resumeHandle = handle
	c.mu.Unlock()
}

func (c *Controller) onGeminiGoAway(timeLeft string) {
	d, err := time.ParseDuration(timeLeft)
	if err == nil && d > 20*time.Second {
		log.Printf("gemini GoAway notice: session expires in %s", timeLeft)
		return
	}
	log.Printf("gemini GoAway imminent (%s), reconnecting with session resumption...", timeLeft)
	go func() {
		c.closeSession()
		_ = c.connectSession()
		c.broadcastStatus()
	}()
}

func (c *Controller) onGeminiDisconnect(err error) {
	if err != nil {
		log.Printf("gemini disconnected: %v", err)
	} else {
		log.Printf("gemini disconnected cleanly")
	}
	c.mu.Lock()
	hadSession := c.session != nil
	c.session = nil
	if hadSession {
		if err != nil && !c.muted && !c.btMgr.IsActive() && isTransientNetErr(err) {
			if time.Since(c.connectedAt) > 10*time.Second {
				c.reconnectAttempts = 0
			}
			if c.reconnectAttempts < 2 {
				c.reconnectAttempts++
				attempt := c.reconnectAttempts
				c.state = StateConnecting
				c.lastError = "网络波动，正在自动恢复对话..."
				c.mu.Unlock()
				c.syncLEDState()
				c.broadcastStatus()
				go c.autoReconnect(attempt)
				return
			}
		}
		if err != nil {
			c.lastError = err.Error()
		}
		if c.muted {
			c.state = StateMuted
		} else if c.btMgr.IsActive() {
			c.state = StateBluetooth
		} else {
			c.state = StateIdle
		}
	}
	c.mu.Unlock()
	if hadSession {
		c.syncLEDState()
		c.broadcastStatus()
	}
}

func (c *Controller) autoReconnect(attempt int) {
	log.Printf("gemini auto-reconnect attempt %d...", attempt)
	time.Sleep(800 * time.Millisecond)

	c.mu.Lock()
	stillConnecting := c.state == StateConnecting && c.session == nil && !c.muted && !c.btMgr.IsActive()
	c.mu.Unlock()
	if !stillConnecting {
		return
	}

	if err := c.connectSession(); err != nil {
		c.mu.Lock()
		if c.state == StateConnecting {
			c.state = StateIdle
			c.lastError = err.Error()
		}
		c.mu.Unlock()
		c.ledCtrl.TriggerError()
		c.syncLEDState()
		c.broadcastStatus()
		return
	}

	c.mu.Lock()
	if c.state == StateConnecting {
		c.state = StateListening
		c.lastError = ""
	}
	c.lastActivityAt = time.Now()
	c.mu.Unlock()
	c.syncLEDState()
	c.broadcastStatus()
}

func isTransientNetErr(err error) bool {
	s := strings.ToLower(err.Error())
	for _, fatal := range []string{"quota", "api key", "api_key", "unauthorized", "403", "401", "invalid"} {
		if strings.Contains(s, fatal) {
			return false
		}
	}
	return true
}

func (c *Controller) appendTranscript(role, text string, interim bool) {
	if strings.TrimSpace(text) == "" {
		return
	}
	c.mu.Lock()
	nowStr := time.Now().Format("15:04:05")
	if role == "user" {
		c.activeModelIdx = -1
		if c.activeUserIdx >= 0 && c.activeUserIdx < len(c.transcripts) {
			if interim {
				c.transcripts[c.activeUserIdx].Text = text
				c.transcripts[c.activeUserIdx].Interim = true
			} else {
				if c.transcripts[c.activeUserIdx].Interim {
					c.transcripts[c.activeUserIdx].Text = text
				} else {
					c.transcripts[c.activeUserIdx].Text += text
				}
				c.transcripts[c.activeUserIdx].Interim = false
			}
			c.transcripts[c.activeUserIdx].Timestamp = nowStr
		} else {
			c.nextTranscriptID++
			c.transcripts = append(c.transcripts, TranscriptEntry{
				ID:        c.nextTranscriptID,
				Role:      "user",
				Text:      text,
				Interim:   interim,
				Timestamp: nowStr,
			})
			c.activeUserIdx = len(c.transcripts) - 1
		}
	} else {
		c.activeUserIdx = -1
		if c.activeModelIdx >= 0 && c.activeModelIdx < len(c.transcripts) {
			c.transcripts[c.activeModelIdx].Text += text
			c.transcripts[c.activeModelIdx].Timestamp = nowStr
		} else {
			c.nextTranscriptID++
			c.transcripts = append(c.transcripts, TranscriptEntry{
				ID:        c.nextTranscriptID,
				Role:      "model",
				Text:      text,
				Timestamp: nowStr,
			})
			c.activeModelIdx = len(c.transcripts) - 1
		}
	}

	if len(c.transcripts) > 100 {
		drop := len(c.transcripts) - 100
		c.transcripts = c.transcripts[drop:]
		if c.activeUserIdx >= 0 {
			c.activeUserIdx -= drop
		}
		if c.activeModelIdx >= 0 {
			c.activeModelIdx -= drop
		}
	}
	tx := make([]TranscriptEntry, len(c.transcripts))
	copy(tx, c.transcripts)
	c.mu.Unlock()

	c.broadcast("transcripts", tx)
}

func (c *Controller) spotterStatus() kws.Status {
	if c.turenWakeConfigured() {
		// Report the stock engine's state in the spotter's shape so
		// the admin UI badge works for either engine. Ready means
		// "armed": the subscription loop is running and re-connects
		// on its own (it drops while a conversation owns the mic).
		st := kws.Status{
			Enabled:   c.cfgMgr.Get().WakeWord.Enabled,
			Available: true,
			Running:   c.turenStarted,
			Ready:     c.turenStarted && c.cfgMgr.Get().WakeWord.Enabled,
		}
		c.mu.Lock()
		st.LastKeyword = c.lastWakeKeyword
		if !c.lastWakeAt.IsZero() {
			st.LastTriggeredAt = c.lastWakeAt.Format("15:04:05")
		}
		c.mu.Unlock()
		return st
	}
	if c.spotter != nil {
		return c.spotter.Status()
	}
	return kws.Status{Enabled: c.cfgMgr.Get().WakeWord.Enabled}
}

func (c *Controller) onWakeWord(keyword string) {
	log.Printf("wake word triggered: %q", keyword)
	c.mu.Lock()
	c.lastWakeKeyword = keyword
	c.lastWakeAt = time.Now()
	c.mu.Unlock()
	c.broadcast("wake", map[string]any{"keyword": keyword})
	c.mu.Lock()
	canStart := c.state == StateIdle && !c.muted && !c.btMgr.IsActive()
	c.mu.Unlock()
	if canStart {
		go func() {
			if err := c.StartConversation(); err != nil {
				log.Printf("warn: wake start conversation: %v", err)
				return
			}
			c.playWakeAck()
		}()
	}
}

// --- Stock turen wake engine + mic handover -------------------------
//
// The ALSA capture device (hw:0,3) admits exactly one opener, and the
// stock turenproc holds it while it listens for the wake word. The mic
// therefore has exactly one owner at a time:
//
//   - turenproc, while idle: it listens, xiaoya-ai only subscribes to
//     its event channel (no capture, no built-in spotter).
//   - the app, while a conversation runs: turenproc is stopped and
//     the arecord pipeline feeds Gemini.
//   - nobody, while muted or in Bluetooth mode.
//
// StartConversation performs the wake-direction handover
// synchronously (systemctl stop measures ~40 ms on device, hidden
// under the Gemini connect). A reconciler on the housekeeping tick
// performs the return handover and repairs any drift (crashed
// turenproc, missed transition), so every session-end path — manual
// stop, idle timeout, disconnect, mute, Bluetooth — lands in the
// right ownership state within a few seconds.

type micOwnerKind int

const (
	micUnknown micOwnerKind = iota
	micApp
	micTuren
	micNone
)

// turenWakeConfigured reports whether the stock engine is the selected
// wake source (regardless of the wake enable toggle).
func (c *Controller) turenWakeConfigured() bool {
	return c.turenClient != nil && c.cfgMgr.Get().WakeWord.Source == config.WakeSourceTuren
}

func (c *Controller) startTurenClient() {
	if c.turenClient == nil || c.turenStarted {
		return
	}
	c.turenStarted = true
	go c.turenClient.Run(c.stopCh)
}

func (c *Controller) systemctl(action, unit string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := executil.CommandContext(ctx, "systemctl", action, unit).CombinedOutput()
	if err != nil {
		log.Printf("warn: systemctl %s %s: %v (%s)", action, unit, err, strings.TrimSpace(string(out)))
	}
}

// micToApp stops turenproc and starts the capture pipeline.
func (c *Controller) micToApp() {
	c.micMu.Lock()
	defer c.micMu.Unlock()
	if c.micOwner == micApp {
		return
	}
	c.systemctl("stop", "turenproc.service")
	if c.capture != nil {
		c.capture.Start()
	}
	c.micOwner = micApp
	log.Printf("mic owner: app (capture running, turenproc stopped)")
}

// micToTuren stops capture and returns the mic to turenproc.
func (c *Controller) micToTuren() {
	c.micMu.Lock()
	defer c.micMu.Unlock()
	if c.micOwner == micTuren {
		return
	}
	if c.capture != nil {
		c.capture.Stop()
	}
	c.systemctl("start", "turenproc.service")
	c.micOwner = micTuren
	log.Printf("mic owner: turenproc (wake listening)")
}

// micOff releases the mic entirely (muted / Bluetooth / wake off).
func (c *Controller) micOff() {
	c.micMu.Lock()
	defer c.micMu.Unlock()
	if c.micOwner == micNone {
		return
	}
	if c.capture != nil {
		c.capture.Stop()
	}
	c.systemctl("stop", "turenproc.service")
	c.micOwner = micNone
	log.Printf("mic owner: none")
}

// reconcileMic drives mic ownership toward the state the controller
// is in. Called on the housekeeping system tick (3 s).
func (c *Controller) reconcileMic() {
	if c.capture == nil || !c.turenWakeConfigured() {
		return
	}
	if !c.cfgMgr.Get().WakeWord.Enabled {
		c.micOff()
		return
	}
	c.mu.Lock()
	sess := c.session != nil
	st := c.state
	muted := c.muted
	c.mu.Unlock()
	switch {
	case sess || st == StateConnecting || st == StateListening || st == StateThinking || st == StateSpeaking:
		c.micToApp()
	case st == StateIdle && !muted && !c.btMgr.IsActive():
		c.micToTuren()
	default: // muted or Bluetooth
		c.micOff()
	}
}

// playWakeAck makes the assistant answer a wake-word activation with a
// short spoken acknowledgement (default "我在") before the user starts
// talking, so the exchange feels like calling out to a person. It runs
// inside the session the wake word just opened and leaves the session
// running: once the line is spoken the normal turn flow returns to
// listening. Failures are logged only — the conversation itself is
// unaffected.
func (c *Controller) playWakeAck() {
	cfg := c.cfgMgr.Get()
	if !cfg.Audio.WakeAckEnabled {
		return
	}
	text := strings.TrimSpace(cfg.Audio.WakeAckText)
	if text == "" {
		return
	}

	c.mu.Lock()
	sess := c.session
	if sess != nil {
		c.state = StateThinking
		c.lastActivityAt = time.Now()
		c.wakeAckActive = true
		c.micHoldUntil = time.Now().Add(6 * time.Second)
	}
	c.mu.Unlock()
	if sess == nil {
		return
	}
	c.syncLEDState()
	c.broadcastStatus()

	prompt := "请一字不差地说出这句话，不要添加任何其他内容：" + text
	if err := sess.SendText(prompt); err != nil {
		log.Printf("wake ack send failed: %v", err)
	}
}

func (c *Controller) syncLEDState() {
	c.mu.Lock()
	st := c.state
	c.mu.Unlock()
	c.ledCtrl.SetState(led.State(st))
}

func (c *Controller) broadcastStatus() {
	c.broadcast("status", c.Snapshot())
}

func (c *Controller) refreshSysStatus() (system.Status, bluetooth.Status) {
	sys := system.Collect()
	bt := c.btMgr.Status()
	c.sysMu.Lock()
	c.cachedSys = sys
	c.cachedBT = bt
	c.sysMu.Unlock()
	return sys, bt
}

func (c *Controller) housekeepLoop() {
	defer close(c.doneCh)
	meterTick := time.NewTicker(350 * time.Millisecond)
	sysTick := time.NewTicker(3 * time.Second)
	defer meterTick.Stop()
	defer sysTick.Stop()

	for {
		select {
		case <-c.stopCh:
			return
		case <-meterTick.C:
			c.onMeterTick()
		case <-sysTick.C:
			sys, bt := c.refreshSysStatus()
			c.reconcileMic()
			c.broadcast("system", map[string]any{
				"system":    sys,
				"bluetooth": bt,
				"wake_word": c.spotterStatus(),
			})
		}
	}
}

func (c *Controller) onMeterTick() {
	var micRMS float64
	var chRMS [8]float64
	if c.capture != nil {
		micRMS, _, chRMS, _ = c.capture.Telemetry()
	}
	micLvl := normalizeRMS(micRMS)
	spkLvl := c.playback.OutputLevel()
	playing := c.playback.IsPlaying()

	c.mu.Lock()
	st := c.state
	sess := c.session
	idleTimeout := time.Duration(c.cfgMgr.Get().Gemini.SessionIdleTimeoutSec) * time.Second
	timedOut := sess != nil && !playing && time.Since(c.lastActivityAt) > idleTimeout
	finishedSpeaking := st == StateSpeaking && !playing && sess != nil && time.Since(c.lastTurnDoneAt) < 10*time.Second && c.activeModelIdx == -1
	if finishedSpeaking {
		c.state = StateListening
		st = StateListening
	}
	c.mu.Unlock()

	if st == StateSpeaking {
		c.ledCtrl.SetAudioLevel(spkLvl)
	} else if st == StateListening {
		c.ledCtrl.SetAudioLevel(micLvl)
	} else {
		c.ledCtrl.SetAudioLevel(0)
	}
	c.syncLEDState()

	if timedOut {
		log.Printf("gemini session idle timeout (%v), closing session", idleTimeout)
		c.StopConversation()
		return
	}

	c.broadcast("meters", map[string]any{
		"state":         st,
		"mic_level":     micLvl,
		"speaker_level": spkLvl,
		"channel_rms":   chRMS,
	})
}

func normalizeRMS(rms float64) float64 {
	if rms <= 1 {
		return 0
	}
	// Logarithmic scale over 16-bit PCM range so quiet speech and loud speech both look responsive.
	db := 20.0 * math.Log10(rms/32768.0)
	norm := (db + 55.0) / 50.0
	if norm < 0 {
		return 0
	}
	if norm > 1 {
		return 1
	}
	return norm
}
