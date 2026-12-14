// Package app coordinates hardware I/O, audio streaming, Gemini Live sessions, and Web UI state.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"xiaoya-ai/internal/airquality"
	"xiaoya-ai/internal/audio"
	"xiaoya-ai/internal/bluetooth"
	"xiaoya-ai/internal/catalog"
	"xiaoya-ai/internal/config"
	"xiaoya-ai/internal/decider"
	"xiaoya-ai/internal/forex"
	"xiaoya-ai/internal/gemini"
	"xiaoya-ai/internal/input"
	"xiaoya-ai/internal/led"
	"xiaoya-ai/internal/mcpclient"
	"xiaoya-ai/internal/mcpserver"
	"xiaoya-ai/internal/music"
	"xiaoya-ai/internal/search"
	"xiaoya-ai/internal/stockquote"
	"xiaoya-ai/internal/system"
	"xiaoya-ai/internal/tasks"
	"xiaoya-ai/internal/tts"
	"xiaoya-ai/internal/turen"
	"xiaoya-ai/internal/wake"
	"xiaoya-ai/internal/weather"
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
	Role      string `json:"role"` // "user", "model", or "tool" (tool invocation record)
	Text      string `json:"text"`
	Interim   bool   `json:"interim"`
	Timestamp string `json:"timestamp"`
}

// WakeStatus reports the wake-daemon path for the admin UI.
type WakeStatus struct {
	Enabled         bool   `json:"enabled"`
	Engine          string `json:"engine"`
	CapturePath     string `json:"capture_path"`
	DaemonConnected bool   `json:"daemon_connected"`
	Ready           bool   `json:"ready"`
	// FrontendMode mirrors wake_word.frontend_mode so the UI
	// labels the engine/path for the frontend that actually
	// owns the mic, not whichever daemon last connected.
	FrontendMode string `json:"frontend_mode"`
	// Status is the badge state: "disabled" | "ready" |
	// "unavailable" (selected frontend not reachable).
	Status          string `json:"status"`
	Detail          string `json:"detail,omitempty"`
	LastKeyword     string `json:"last_keyword"`
	LastTriggeredAt string `json:"last_triggered_at"`
}

// DebugInfo exposes the wake-daemon pipeline's live telemetry
// for the admin UI's debug panel: PDM mixdown -> AEC -> VAD /
// microWakeWord wake judge (optional sherpa confirmation
// switch) -> socket, plus frame routing.
type DebugInfo struct {
	FrontendMode    string         `json:"frontend_mode"`
	DaemonConnected bool           `json:"daemon_connected"`
	DaemonMode      string         `json:"daemon_mode"` // idle|session|muted|music
	VAD             string         `json:"vad"`         // idle|speech
	FloorDB         float64        `json:"floor_db"`    // normalised BfOut scale
	ThrDB           float64        `json:"thr_db"`
	RmsDB           float64        `json:"rms_db"`  // BfOut mono (post wake gain)
	RawDB           float64        `json:"raw_db"`  // pre-AEC mixdown
	RefDB           float64        `json:"ref_db"`  // playback loopback reference
	GainDB          float64        `json:"gain_db"` // frozen wake-normalisation gain
	AEC             string         `json:"aec"`     // engaged|bypass|off
	ErleWinDB       float64        `json:"erle_win_db"`
	ErleCumDB       float64        `json:"erle_cum_db"`
	MwwProb         float64        `json:"mww_prob"`
	MwwAvg          float64        `json:"mww_avg"`
	MwwTriggers     int64          `json:"mww_triggers"`
	MwwRejects      int64          `json:"mww_rejects"`
	SherpaConfirm   bool           `json:"sherpa_confirm"`
	Frames          uint64         `json:"frames"` // 40 ms frames received
	DaemonFrames    int64          `json:"daemon_frames"`
	Wakes           int64          `json:"wakes"`
	Segments        int64          `json:"segments"`
	Xruns           int64          `json:"xruns"`
	Dropped         int64          `json:"dropped"`
	MicRMS          float64        `json:"mic_rms"`
	MicPeak         float64        `json:"mic_peak"`
	MicFloorRMS     float64        `json:"mic_floor_rms"`     // debug ambient estimate (activityGate)
	MicThresholdRMS float64        `json:"mic_threshold_rms"` // fixed RMS threshold on the wake-normalised scale
	Route           string         `json:"route"`             // "session", "preroll" (buffering during connect/ack), or "idle"
	Latency         SessionLatency `json:"latency"`
}

// IdleStatus is the debug view of the session idle timer. RemainingSec
// is -1 when there is no active session (or no positive timeout to count
// down); HeldByPlayback mirrors the playback gate in onMeterTick.
type IdleStatus struct {
	TimeoutSec         int    `json:"timeout_sec"`
	RemainingSec       int    `json:"remaining_sec"`
	HeldByPlayback     bool   `json:"held_by_playback"`
	LastActivitySource string `json:"last_activity_source"`
}

type StatusSnapshot struct {
	State  State `json:"state"`
	Volume int   `json:"volume"`
	// VolumeMin/VolumeMax are the raw Master scale
	// (120..220; see volumeMin/volumeMax).
	VolumeMin       int               `json:"volume_min"`
	VolumeMax       int               `json:"volume_max"`
	Muted           bool              `json:"muted"`
	BluetoothActive bool              `json:"bluetooth_active"`
	Bluetooth       bluetooth.Status  `json:"bluetooth"`
	GeminiConnected bool              `json:"gemini_connected"`
	Idle            IdleStatus        `json:"idle"`
	LastError       string            `json:"last_error"`
	MicLevel        float64           `json:"mic_level"`
	SpeakerLevel    float64           `json:"speaker_level"`
	WakeWord        WakeStatus        `json:"wake_word"`
	Debug           DebugInfo         `json:"debug"`
	System          system.Status     `json:"system"`
	Config          config.Config     `json:"config"`
	Presets         []config.Preset   `json:"presets"`
	Voices          []string          `json:"voices"`
	Transcripts     []TranscriptEntry `json:"transcripts"`
	Alarming        bool              `json:"alarming"`
	AlarmTitle      string            `json:"alarm_title,omitempty"`
	NightSleeping   bool              `json:"night_sleeping"`
	// LastErrorDetail carries the raw underlying error text behind
	// LastError (shown as the banner tooltip); LastError itself is
	// the plain-language version.
	LastErrorDetail string `json:"last_error_detail,omitempty"`
}

type SSEEvent struct {
	Type string `json:"type"`
	Data any    `json:"data"`
	// Payload is Data pre-marshaled once in broadcast, shared by
	// every subscriber instead of re-marshaled per connection.
	Payload []byte `json:"-"`
}

type Controller struct {
	cfgMgr            *config.Manager
	ledCtrl           *led.Controller
	playback          *audio.Playback
	buttons           *input.Watcher
	btMgr             *bluetooth.Manager
	wakeClient        *wake.Client
	turenClient       *turen.Client
	lastWakeMode      string
	lastSherpaConfirm *bool
	musicSherpaUntil  time.Time
	nightSleeping     bool
	nightWakeUntil    time.Time
	lastWakeRecord    *bool
	lastWakeVolume    *int
	lastAECEngine     string
	musicClient       *music.Client
	musicPlayer       *music.LocalPlayer
	taskMgr           *tasks.Manager
	ttsClient         *tts.Client
	ttsMu             sync.Mutex
	mcpClients        *mcpclient.Manager
	mcpServer         *mcpserver.Server

	lastWakeKeyword string
	lastWakeAt      time.Time

	mu sync.Mutex
	// connectMu single-flights connectSession: only one dial (with
	// its downgrade retries) runs at a time, so two starters can
	// never race two sessions into c.session. It is never held
	// together with mu across a dial; closeSession does not take
	// it — stopping during a dial works by bumping sessionGen,
	// which makes the in-flight connect discard its session at
	// install time instead of resurrecting a stopped conversation.
	connectMu sync.Mutex
	// sessionGen identifies the current (installed or dialing)
	// Gemini session. Every connectSession run claims a fresh
	// generation and its callbacks capture it; closeSession and
	// onGeminiDisconnect bump it. A callback whose generation no
	// longer matches is from a superseded session and must not
	// touch shared state (the same identity check latency.go
	// applies to its trace). Guarded by mu.
	sessionGen          uint64
	state               State
	muted               bool
	wakeAckActive       bool
	endSessionPending   bool // end_conversation / one-shot task; close at turn end (see tools.go)
	endSessionAudioSeen bool // model audio arrived since the close was armed
	lastModelAudioAt    time.Time
	lastToolCallAt      time.Time
	replyWatchdogTimer  *time.Timer
	replyWatchdogSeq    uint64
	activeToolCalls     int    // in-flight tool calls; defers endSessionPending close until tool reply completes
	activePersonaPrompt string // runtime persona override (reset on session end / boot)
	musicPausedByConv   bool   // music was paused on wake/StartConversation; resume on StopConversation
	musicQueueGen       uint64
	musicErrStreak      int                // queue generation the local stream player belongs to (claimed by the play action on sodam-svc)
	musicModesCache     []string           // mode names for the decider prompt; the catalog lives on sodam-svc
	musicModesCacheAt   time.Time          // when musicModesCache was fetched
	alarming            bool               // local alarm ringtone currently sounding
	alarmTitle          string             // title of currently sounding alarm
	alarmCancel         context.CancelFunc // cancels active ringtone loop
	alarmGen            uint64             // generation token so an older alarm's defer never clears a newer alarm
	taskRestoreVol      int                // >=0 when a scheduled task temporarily boosted volume
	volFadeGen          uint64             // bumped by every volume change outside the fader; cancels any in-flight fade
	micHoldUntil        time.Time
	echoGateHoldUntil   time.Time
	// preroll buffers tap frames from a wake/manual start until the
	// session can hear (setupComplete, plus the wake ack when one
	// runs); nil when the mic routes live. See preroll.go.
	preroll *prerollBuffer
	// wakeDiscardPreroll: on a wake start, ALL pre-roll audio is
	// discarded at flush — the wake word is a known local signal
	// and must never reach Gemini (it makes the model answer
	// "我在"). Only live audio after the session is ready (the
	// beep) is sent. Manual starts keep their pre-roll.
	wakeDiscardPreroll bool
	// wakeAckPending is set from wake start until setupComplete,
	// so pre-roll is not flushed before the local ack's mic hold.
	wakeAckPending bool
	// Latency instrumentation for the last cold start (latency.go).
	latencyTrace      *latencyTrace
	lastLatency       SessionLatency
	latencySeq        uint64
	volume            int
	session           *gemini.Session
	resumeHandle      string
	resumeHandleAt    time.Time
	reconnectAttempts int
	connectedAt       time.Time
	// lastError is the current-state banner text (plain language);
	// lastErrorDetail is the raw underlying error behind it. Both
	// are cleared whenever the condition resolves: a session
	// connects successfully, or the user saves config.
	lastError       string
	lastErrorDetail string
	// voiceFallbackModel/voiceFallbackVoice remember a (model,
	// voice) pair the server rejected as incompatible, so later
	// wakes substitute the classic fallback voice immediately
	// instead of failing setup first every time. The user's saved
	// config is never rewritten. Forgotten when model or voice
	// config changes. voiceFallbackDetail keeps the raw server
	// message for the banner tooltip.
	voiceFallbackModel  string
	voiceFallbackVoice  string
	voiceFallbackDetail string
	lastActivityAt      time.Time
	lastActivitySource  string
	micGate             activityGate // fixed-scale mic-activity detector (guarded by mu)
	lastTurnDoneAt      time.Time
	transcripts         []TranscriptEntry
	nextTranscriptID    int64
	activeUserIdx       int
	activeModelIdx      int

	sysMu     sync.RWMutex
	cachedSys system.Status
	cachedBT  bluetooth.Status

	clientsMu     sync.Mutex
	weatherClient *weather.Client
	searchClient  *search.Client
	deciderClient *decider.Client
	stockClient   *stockquote.Client
	forexClient   *forex.Client
	aqClient      *airquality.Client

	subMu       sync.Mutex
	subscribers map[chan SSEEvent]struct{}
	// Last meters push, for change-coalescing (housekeep goroutine only).
	lastMeterMic, lastMeterSpk float64
	lastMeterState             State
	lastMeterConnected         bool
	lastMeterAt                time.Time

	stopCh chan struct{}
	doneCh chan struct{}
	once   sync.Once
}

// The raw Master scale is 120..220: below ~120 is inaudible,
// 220 is the maximum. The AD82584F controls carry invert=1
// (register value rises as
// gain falls; verified on hardware 2026-12-11: init reads
// Master 228/Ch 231, 120 inaudible, 170 normal). A raw value of
// 0 is silence and stays allowed below the audible minimum.
const (
	volumeMin = 120
	volumeMax = 220
)

// VolumeRange reports the raw Master scale for the web UI.
func (c *Controller) VolumeRange() (min, max int) {
	return volumeMin, volumeMax
}

// clampVolume bounds a raw volume to what may reach the
// hardware: 0 (silence) up to volumeMax.
func clampVolume(vol int) int {
	if vol < 0 {
		return 0
	}
	if vol > volumeMax {
		return volumeMax
	}
	return vol
}

func volumeRawToPct(raw int) int {
	if raw <= 0 {
		return 0
	}
	if raw <= volumeMin {
		return 1
	}
	if raw >= volumeMax {
		return 100
	}
	return (raw - volumeMin) * 100 / (volumeMax - volumeMin)
}

func volumePctToRaw(pct int) int {
	if pct <= 0 {
		return 0
	}
	if pct >= 100 {
		return volumeMax
	}
	return volumeMin + pct*(volumeMax-volumeMin)/100
}

func NewController(cfgMgr *config.Manager, hardwareEnabled bool) *Controller {
	cfg := cfgMgr.Get()
	audio.SetMixerControl(cfg.Audio.MixerControl)
	vol := clampVolume(cfg.Audio.Volume)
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
		musicClient:    music.NewClient(cfg.Music.URL),
		musicPlayer:    music.NewLocalPlayer(hardwareEnabled),
		ttsClient:      tts.NewClient(),
		mcpClients:     mcpclient.NewManager(),
		state:          StateIdle,
		volume:         vol,
		taskRestoreVol: -1,
		activeUserIdx:  -1,
		activeModelIdx: -1,
		subscribers:    make(map[chan SSEEvent]struct{}),
		stopCh:         make(chan struct{}),
		doneCh:         make(chan struct{}),
	}
	c.ledCtrl.SetVolumeLevel((volumeRawToPct(vol)*255 + 50) / 100)

	c.playback.OnTaggedWrite = c.onPlaybackTaggedWrite

	c.musicPlayer.SetCallbacks(
		func(bands [6]float64) {
			c.ledCtrl.SetMusicSpectrum(bands)
		},
		func(_ bool) {
			c.syncLEDState()
		},
		c.onMusicTrackFinished,
	)

	if hardwareEnabled {
		c.buttons = input.NewWatcher("", c.onButtonEvent)
		c.wakeClient = &wake.Client{
			Socket:  cfg.Audio.WakeSocket,
			OnWake:  c.onWakeWord,
			OnFrame: c.onMicFrame,
		}
		// Stock turenproc backport: same callbacks, active only
		// in frontend_mode=turen (mutually exclusive mic owners;
		// the mode gate also stops delivery during switch overlap).
		c.turenClient = &turen.Client{
			Enabled: func() bool {
				return c.cfgMgr.Get().WakeWord.FrontendMode == "turen"
			},
			// Session gate, mirroring syncWakeMode's
			// SetMode("session") for xiaoya-frontend: while a
			// conversation owns the mic, LocalAwake is ignored
			// in the client and never reaches onWakeWord.
			WakeAllowed: func() bool {
				c.mu.Lock()
				defer c.mu.Unlock()
				return c.state == StateIdle && c.session == nil &&
					!c.muted && !c.btMgr.IsActive()
			},
			OnWake:  c.onWakeWord,
			OnFrame: c.onMicFrame,
		}
	}

	c.cachedSys = system.Collect()
	tasksPath := ""
	if p := cfgMgr.Path(); p != "" {
		tasksPath = filepath.Join(filepath.Dir(p), "tasks.json")
	}
	c.taskMgr = tasks.NewManager(tasksPath, c.executeScheduledTask, func() {
		c.broadcast("tasks", c.taskMgr.List())
	})
	c.mcpServer = c.initMCPServer()
	c.mcpClients.Configure(cfg.MCP.Clients)
	if len(cfg.MCP.Clients) > 0 {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			c.mcpClients.RefreshAll(ctx)
		}()
	}
	return c
}

func (c *Controller) Start() {
	if !c.cfgMgr.Get().Audio.GreetingEnabled {
		c.ledCtrl.Start()
	}
	c.playback.Start()
	// The wake daemon is the only mic path: it brings wake hits
	// and streams AEC-cleaned audio (see onMicFrame for the
	// routing policy).
	if c.wakeClient != nil {
		go c.wakeClient.Run(c.stopCh)
	}
	if c.turenClient != nil {
		go c.turenClient.Run(c.stopCh)
	}
	if c.buttons != nil {
		c.buttons.Start()
	}
	c.syncLEDState()
	if c.wakeClient != nil {
		go c.syncBluetoothOnStart()
	}
	go c.housekeepLoop()
	go c.playBootSound()
	go c.playStartupGreeting()
}

func (c *Controller) Stop() {
	c.once.Do(func() {
		close(c.stopCh)
	})
	c.StopAlarm()
	if c.taskMgr != nil {
		c.taskMgr.Stop()
	}
	c.closeSession()
	if c.buttons != nil {
		c.buttons.Stop()
	}
	c.playback.Stop()
	c.musicPlayer.Stop()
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

// hasSubscribers reports whether any web client is listening;
// periodic pushes skip all work (collect/marshal) when none is.
func (c *Controller) hasSubscribers() bool {
	c.subMu.Lock()
	defer c.subMu.Unlock()
	return len(c.subscribers) > 0
}

// RefreshSystemStatus recollects cached system/bluetooth status;
// called on web connect so skipping periodic collection while no
// client listens never serves stale data.
func (c *Controller) RefreshSystemStatus() { c.refreshSysStatus() }

func (c *Controller) broadcast(typ string, data any) {
	if !c.hasSubscribers() {
		return
	}
	payload, err := json.Marshal(data)
	if err != nil {
		return
	}
	ev := SSEEvent{Type: typ, Data: data, Payload: payload}
	c.subMu.Lock()
	for ch := range c.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
	c.subMu.Unlock()
}

// bumpActivityLocked records session activity and what caused it.
// Caller must hold c.mu. The source tag is debug instrumentation for
// the web UI's idle countdown; it does not affect timeout behavior.
func (c *Controller) bumpActivityLocked(source string) {
	c.lastActivityAt = time.Now()
	c.lastActivitySource = source
}

// setLastErrorLocked records the banner text and the raw detail
// behind it. Caller must hold c.mu.
func (c *Controller) setLastErrorLocked(msg, detail string) {
	c.lastError = msg
	c.lastErrorDetail = detail
}

// clearLastErrorLocked drops the banner: it reflects current state,
// never history. Called when a session connects successfully and
// when config is saved. Caller must hold c.mu.
func (c *Controller) clearLastErrorLocked() {
	c.lastError = ""
	c.lastErrorDetail = ""
}

// setErrorLocked surfaces err on the banner in plain language,
// keeping the raw text as detail (tooltip) — it is also in the log
// at every call site. Caller must hold c.mu.
func (c *Controller) setErrorLocked(err error) {
	c.setLastErrorLocked(userFacingError(err), err.Error())
}

// userFacingError maps a structured Gemini error to a plain-Chinese
// banner line. Unknown or unclassified errors keep their raw text.
func userFacingError(err error) string {
	switch gemini.KindOf(err) {
	case gemini.ErrKindVoiceUnavailable:
		return "所选音色不适用于当前模型，请改选经典音色或更换模型"
	case gemini.ErrKindAuth:
		return "Gemini API Key 无效或无权限，请在后台检查 API Key 配置"
	case gemini.ErrKindQuota:
		return "Gemini API 配额不足或请求过于频繁，请稍后再试"
	case gemini.ErrKindSessionConflict:
		return "Gemini 会话冲突，请重新唤醒再试"
	case gemini.ErrKindTransient:
		return "网络连接异常，暂时无法连接 Gemini，请检查网络后重试"
	default:
		return err.Error()
	}
}

// classicFallbackVoice is substituted when the configured voice is
// not available for the configured model. It is the seed default
// voice, one of the classic catalog voices every Live model
// accepts.
var classicFallbackVoice = config.DefaultConfig().Gemini.Voice

// effectiveVoiceLocked returns the voice to dial with for the
// configured (model, voice) pair: the classic fallback when that
// exact pair was previously rejected by the server, otherwise the
// configured voice. Caller must hold c.mu.
func (c *Controller) effectiveVoiceLocked(model, voice string) (effective string, substituted bool) {
	if c.voiceFallbackVoice != "" && c.voiceFallbackModel == model && c.voiceFallbackVoice == voice && voice != classicFallbackVoice {
		return classicFallbackVoice, true
	}
	return voice, false
}

// rememberVoiceFallbackLocked records a server-rejected (model,
// voice) pair. Caller must hold c.mu.
func (c *Controller) rememberVoiceFallbackLocked(model, voice, detail string) {
	c.voiceFallbackModel = model
	c.voiceFallbackVoice = voice
	c.voiceFallbackDetail = detail
}

// noteConfigSavedLocked applies the banner/fallback-memory side of
// a config save: the banner clears (the user may have just fixed
// whatever it described — a stale error must not survive), and the
// remembered incompatible pair is forgotten when model or voice
// changed, so the new pair gets a fair trial. Caller must hold c.mu.
func (c *Controller) noteConfigSavedLocked(oldCfg, newCfg config.Config) {
	c.clearLastErrorLocked()
	if oldCfg.Gemini.Model != newCfg.Gemini.Model || oldCfg.Gemini.Voice != newCfg.Gemini.Voice {
		c.voiceFallbackModel = ""
		c.voiceFallbackVoice = ""
		c.voiceFallbackDetail = ""
	}
}

// voiceFallbackNotice is the banner line shown while a classic
// voice is being substituted for an incompatible configured voice.
func (c *Controller) voiceFallbackNotice(model, voice string) string {
	dir := ""
	if c.cfgMgr != nil {
		dir = filepath.Dir(c.cfgMgr.Path())
	}
	name := catalog.LookupVoiceDisplayName(dir, voice)
	return fmt.Sprintf("音色 %s 不适用于模型 %s，已临时改用经典音色 %s；换回支持该音色的模型或改选经典音色可恢复",
		name, model, classicFallbackVoice)
}

func idleStatusAt(now time.Time, connected bool, timeoutSec int, lastActivityAt time.Time, source string, playing bool) IdleStatus {
	status := IdleStatus{
		TimeoutSec:         timeoutSec,
		RemainingSec:       -1,
		LastActivitySource: source,
	}
	if !connected {
		return status
	}
	status.HeldByPlayback = playing
	if timeoutSec <= 0 {
		return status
	}
	remaining := time.Duration(timeoutSec)*time.Second - now.Sub(lastActivityAt)
	if remaining <= 0 {
		status.RemainingSec = 0
		return status
	}
	status.RemainingSec = int(math.Ceil(remaining.Seconds()))
	if status.RemainingSec > timeoutSec {
		status.RemainingSec = timeoutSec
	}
	return status
}

// Snapshot returns the full current state for GET /api/status.
func (c *Controller) Snapshot() StatusSnapshot {
	c.mu.Lock()
	st := c.state
	vol := c.volume
	muted := c.muted
	connected := c.session != nil
	lastActivityAt := c.lastActivityAt
	lastActivitySource := c.lastActivitySource
	lastErr := c.lastError
	lastErrDetail := c.lastErrorDetail
	alarming := c.alarming
	alarmTitle := c.alarmTitle
	nightSleeping := c.nightSleeping
	tx := make([]TranscriptEntry, len(c.transcripts))
	copy(tx, c.transcripts)
	c.mu.Unlock()

	micLevel := normalizeRMS(c.micRMS())
	c.syncWakeMode()

	c.sysMu.RLock()
	sys := c.cachedSys
	bt := c.cachedBT
	c.sysMu.RUnlock()

	cfg := c.cfgMgr.Get()
	return StatusSnapshot{
		State:           st,
		Volume:          vol,
		VolumeMin:       volumeMin,
		VolumeMax:       volumeMax,
		Muted:           muted,
		BluetoothActive: c.btMgr.IsActive(),
		Bluetooth:       bt,
		GeminiConnected: connected,
		Idle: idleStatusAt(time.Now(), connected, cfg.Gemini.SessionIdleTimeoutSec,
			lastActivityAt, lastActivitySource, c.playback.IsPlaying()),
		LastError:       lastErr,
		MicLevel:        micLevel,
		SpeakerLevel:    c.playback.OutputLevel(),
		WakeWord:        c.wakeStatus(),
		Debug:           c.debugInfo(),
		System:          sys,
		Config:          cfg.Masked(),
		Presets:         config.BuiltInPresets(),
		Voices:          config.AvailableVoices(),
		Transcripts:     tx,
		Alarming:        alarming,
		AlarmTitle:      alarmTitle,
		NightSleeping:   nightSleeping,
		LastErrorDetail: lastErrDetail,
	}
}

// StartConversation connects to Gemini Live (if not already connected) and starts listening.
func (c *Controller) StartConversation() error {
	return c.startConversation("start", time.Now(), false)
}

// startConversation is StartConversation with an origin for latency
// measurement and, for wake starts, the local spoken ack. Feedback
// is two-stage and truthful: flashing-blue connecting from the wake
// event ("heard you, connecting"), then - only after setupComplete
// proves Gemini is really connected - the local stock wake response
// (or the ready beep when the ack is disabled) and steady listening
// LED. A failed connect plays the local failure prompt instead, so
// the ack never lies about connectivity. Wake pre-roll audio is
// discarded (preroll.go); speech counts from the ready signal.
func (c *Controller) startConversation(source string, origin time.Time, wakeAck bool) error {
	c.mu.Lock()
	if c.muted {
		c.muted = false
	}
	if c.state == StateBluetooth {
		c.mu.Unlock()
		_ = c.setBluetooth(false, false)
		c.mu.Lock()
	}
	if c.session != nil {
		c.discardPrerollLocked()
		c.wakeAckPending = false
		if c.state == StateSpeaking {
			c.playback.Flush()
		}
		c.state = StateListening
		c.bumpActivityLocked("start")
		c.clearLastErrorLocked()
		c.mu.Unlock()
		c.syncLEDState()
		c.broadcastStatus()
		return nil
	}
	c.state = StateConnecting
	c.reconnectAttempts = 0
	c.clearLastErrorLocked()
	trace := c.beginLatencyTraceLocked(source, origin)
	if source != "text" && c.preroll == nil {
		c.preroll = &prerollBuffer{}
	}
	if wakeAck && c.wakeAckConfigured() {
		c.wakeAckPending = true
	}
	pauseMusic := c.musicPlayer != nil && c.musicPlayer.IsActive() && !c.musicPlayer.IsPaused()
	if pauseMusic {
		c.musicPausedByConv = true
	}
	c.mu.Unlock()

	// Flashing connecting indication first, before any synchronous
	// work (music pause) that could delay it.
	c.syncLEDState()
	if pauseMusic {
		c.pauseMusicPlayback()
	}
	c.broadcastStatus()

	connectStart := time.Now()
	c.mu.Lock()
	c.lastLatency.PreconnectMs = trace.since(connectStart)
	c.mu.Unlock()

	stats, attempts, err := c.connectSession()
	if err != nil {
		if errors.Is(err, errConnectSuperseded) {
			// The connect was overtaken while dialing (stop/mute/
			// Bluetooth, or the new session died before install).
			// If the user intervened, their state already stands:
			// no idle overwrite, no error banner, no failure
			// prompt for a conversation they deliberately ended.
			c.mu.Lock()
			intervened := c.state != StateConnecting || c.muted
			c.wakeAckPending = false
			c.discardPrerollLocked()
			c.recordConnectLatencyLocked(connectStart, stats, attempts)
			c.finishLatencyTraceLocked(trace, "connect-superseded")
			c.mu.Unlock()
			if intervened {
				c.syncLEDState()
				c.broadcastStatus()
				return nil
			}
			// Still connecting and nobody intervened: the session
			// died before it could be installed. That is a plain
			// connect failure; fall through to the error path.
		}
		c.mu.Lock()
		c.state = StateIdle
		c.wakeAckPending = false
		c.discardPrerollLocked()
		c.recordConnectLatencyLocked(connectStart, stats, attempts)
		c.setErrorLocked(err)
		c.finishLatencyTraceLocked(trace, "connect-error")
		c.mu.Unlock()
		c.ledCtrl.TriggerError()
		c.playConnectFailedPrompt()
		c.syncLEDState()
		c.broadcastStatus()
		return err
	}

	readyAt := time.Now()
	c.mu.Lock()
	ready := c.state == StateConnecting && !c.muted
	if ready {
		c.state = StateListening
	}
	trace.session = c.session
	sess := c.session
	c.recordConnectLatencyLocked(connectStart, stats, attempts)
	c.lastLatency.SetupCompleteMs = trace.since(readyAt)
	c.bumpActivityLocked("start")
	c.wakeAckPending = false
	if ready {
		c.flushPrerollLocked(sess)
	}
	c.mu.Unlock()
	if !ready {
		c.mu.Lock()
		c.discardPrerollLocked()
		c.wakeAckPending = false
		c.wakeAckActive = false
		c.mu.Unlock()
		c.syncLEDState()
		c.broadcastStatus()
		return nil
	}
	// The session can hear now: listening LED + ready signal, in
	// that order, only at this point (setupComplete). The local
	// stock wake response is the ready signal when enabled;
	// otherwise the beep. Mic stays held through the ack.
	c.syncLEDState()
	if !(wakeAck && c.playLocalWakeAck()) && c.cfgMgr.Get().Audio.ChimeEnabled {
		c.playback.PlayChime(audio.ChimeStart)
	}
	c.broadcastStatus()
	return nil
}

// recordConnectLatencyLocked stores the connect-stage breakdown.
// Caller holds c.mu.
func (c *Controller) recordConnectLatencyLocked(connectStart time.Time, stats gemini.ConnectStats, attempts int) {
	c.lastLatency.ConnectMs = time.Since(connectStart).Milliseconds()
	c.lastLatency.DialMs = stats.DialDuration.Milliseconds()
	c.lastLatency.DNSMs = stats.DNSDuration.Milliseconds()
	c.lastLatency.TCPMs = stats.TCPDuration.Milliseconds()
	c.lastLatency.TLSMs = stats.TLSDuration.Milliseconds()
	c.lastLatency.TLSResumed = stats.TLSResumed
	c.lastLatency.SetupMs = stats.SetupDuration.Milliseconds()
	c.lastLatency.SetupBytes = stats.SetupBytes
	c.lastLatency.ConnectAttempts = attempts
}

// StopConversation ends the active voice turn and disconnects Gemini Live.
func (c *Controller) StopConversation() {
	c.playback.Flush()
	c.StopAlarm()
	c.closeSession()
	c.restoreTaskVolume()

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
	c.activePersonaPrompt = ""
	c.echoGateHoldUntil = time.Time{}
	resumeMusic := c.musicPausedByConv && !c.btMgr.IsActive() && c.musicClient.Configured()
	c.musicPausedByConv = false
	c.mu.Unlock()

	// When music resumes it is the transition signal itself; a
	// stop chime first would grab the single playback device,
	// make the music sink die busy and retry, and sound abrupt
	// between the farewell and the music.
	if c.cfgMgr.Get().Audio.ChimeEnabled && !c.btMgr.IsActive() && !resumeMusic {
		c.playback.PlayChime(audio.ChimeStop)
	}
	if resumeMusic {
		c.musicPlayer.Resume()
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
		if err := c.startConversation("text", time.Now(), false); err != nil {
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
	c.bumpActivityLocked("speak")
	c.activeModelIdx = -1
	c.mu.Unlock()
	c.syncLEDState()
	c.broadcastStatus()

	if err := sess.SendText(text); err != nil {
		c.mu.Lock()
		c.setErrorLocked(err)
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
		c.StopAlarm()
		c.closeSession()
		c.restoreTaskVolume()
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

// SetVolume updates hardware Master volume, shows the LED bar,
// and updates config. The request is clamped to the raw scale
// and the applied value is returned, so callers must display
// the return value, not the request.
func (c *Controller) SetVolume(vol int, persist bool) (int, error) {
	vol = clampVolume(vol)
	_, hwErr := audio.SetMasterVolume(vol)
	if hwErr != nil {
		log.Printf("warn: amixer set Master %d: %v", vol, hwErr)
	}
	c.mu.Lock()
	c.volume = vol
	c.taskRestoreVol = -1 // user explicitly changed volume; don't revert it after task
	c.volFadeGen++        // an explicit volume change cancels any in-flight fade-in
	sendWakeVol := c.wakeClient != nil && c.wakeClient.Connected()
	if sendWakeVol {
		v := vol
		c.lastWakeVolume = &v
	}
	c.mu.Unlock()
	if sendWakeVol {
		c.wakeClient.SetVolume(vol)
	}

	c.ledCtrl.ShowVolumeOverlay((volumeRawToPct(vol)*255 + 50) / 100)
	var persistErr error
	if persist {
		_, persistErr = c.cfgMgr.Update(func(cfg *config.Config) {
			cfg.Audio.Volume = vol
		})
		if persistErr != nil {
			log.Printf("warn: persist volume %d: %v", vol, persistErr)
		}
	}
	c.broadcastStatus()
	// The applied value stands even when a leg failed (the UI must
	// show what was requested of the hardware); the joined error
	// tells the caller which leg(s) did not take.
	return vol, errors.Join(hwErr, persistErr)
}

// syncBluetoothOnStart applies the persisted bluetooth switch
// once at startup. Default is off, so a service left running by
// hand is stopped; an enabled switch brings the sink back after
// a reboot without touching the web UI.
func (c *Controller) syncBluetoothOnStart() {
	enabled := c.cfgMgr.Get().Bluetooth.Enabled
	if enabled {
		if err := c.btMgr.Enable(); err != nil {
			log.Printf("bluetooth: restore enabled state failed: %v", err)
			return
		}
		c.mu.Lock()
		if c.state == StateIdle {
			c.state = StateBluetooth
		}
		c.mu.Unlock()
	} else if err := c.btMgr.Disable(); err != nil {
		log.Printf("bluetooth: enforce disabled state failed: %v", err)
		return
	}
	c.refreshSysStatus()
	c.syncLEDState()
	c.broadcastStatus()
}

// SetBluetooth enables or disables A2DP Sink speaker mode and
// persists the switch, so it survives restarts. This is the
// web-switch / button path: explicit user intent.
func (c *Controller) SetBluetooth(enabled bool) error {
	return c.setBluetooth(enabled, true)
}

// setBluetooth actuates the service. persist=false is for
// temporary interruptions (wake/conversation taking over): the
// service stops but the user's switch stays as configured.
func (c *Controller) setBluetooth(enabled, persist bool) error {
	if enabled {
		c.playback.Flush()
		c.StopAlarm()
		c.closeSession()
		c.restoreTaskVolume()
		if c.cfgMgr.Get().Audio.ChimeEnabled {
			c.playback.PlayChime(audio.ChimeBTOn)
			time.Sleep(280 * time.Millisecond)
		}
		if err := c.btMgr.Enable(); err != nil {
			c.mu.Lock()
			c.setLastErrorLocked(err.Error(), "")
			c.mu.Unlock()
			c.ledCtrl.TriggerError()
			c.broadcastStatus()
			return err
		}
		c.mu.Lock()
		c.state = StateBluetooth
		c.clearLastErrorLocked()
		c.musicPausedByConv = false
		c.mu.Unlock()
		c.musicPlayer.Stop()
		if persist {
			c.persistBluetooth(true)
		}
	} else {
		if err := c.btMgr.Disable(); err != nil {
			return err
		}
		if persist {
			c.persistBluetooth(false)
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

func (c *Controller) persistBluetooth(enabled bool) {
	if _, err := c.cfgMgr.Update(func(cfg *config.Config) {
		cfg.Bluetooth.Enabled = enabled
	}); err != nil {
		log.Printf("bluetooth: persist enabled=%v failed: %v", enabled, err)
	}
}

// ApplyConfig applies updated configuration to live subsystems and resets Gemini session if needed.
func (c *Controller) ApplyConfig(oldCfg, newCfg config.Config) {
	// A config save clears the error banner (the user may have just
	// fixed what it described; with no session active nothing else
	// would ever clear it) and forgets any remembered incompatible
	// voice/model pair the save superseded.
	c.mu.Lock()
	c.noteConfigSavedLocked(oldCfg, newCfg)
	c.mu.Unlock()
	if newCfg.Audio.Volume != oldCfg.Audio.Volume {
		_, _ = c.SetVolume(newCfg.Audio.Volume, true)
	}
	c.ledCtrl.UpdateConfig(newCfg.LED)
	if c.mcpClients != nil {
		c.mcpClients.Configure(newCfg.MCP.Clients)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			c.mcpClients.RefreshAll(ctx)
		}()
	}
	if oldCfg.Bluetooth.Enabled != newCfg.Bluetooth.Enabled {
		// Config already persisted by the save; just actuate.
		// Async: bluez-service start/stop sleeps for seconds.
		go func(enabled bool) {
			if err := c.setBluetooth(enabled, false); err != nil {
				log.Printf("bluetooth: apply config enabled=%v: %v", enabled, err)
			}
		}(newCfg.Bluetooth.Enabled)
	}
	if newCfg.Music.URL != oldCfg.Music.URL {
		c.musicClient.SetURL(newCfg.Music.URL)
		if newCfg.Music.URL == "" {
			c.musicPlayer.Stop()
		}
	}
	if oldCfg.Gemini.ProxyURL != newCfg.Gemini.ProxyURL ||
		oldCfg.Gemini.SearchURL != newCfg.Gemini.SearchURL ||
		oldCfg.Gemini.APIKey != newCfg.Gemini.APIKey ||
		oldCfg.Gemini.APIBaseURL != newCfg.Gemini.APIBaseURL ||
		oldCfg.Gemini.AgentModel != newCfg.Gemini.AgentModel ||
		oldCfg.Gemini.SearchCooldownSec != newCfg.Gemini.SearchCooldownSec ||
		strings.Join(oldCfg.Gemini.AgentFallbackModels, ",") != strings.Join(newCfg.Gemini.AgentFallbackModels, ",") {
		c.resetOutboundClients()
	}
	// The wake enable toggle needs no live action: the daemon
	// runs permanently and onWakeWord checks the flag. The
	// sherpa-confirm switch is pushed by syncWakeMode's tick.
	// Frontend mode is different: xiaoya-frontend and the stock
	// turenproc backport both own the capture PCMs, so a mode
	// change starts the selected service (each service script
	// stops the other first). Async: service start/stop sleeps.
	if oldCfg.WakeWord.FrontendMode != newCfg.WakeWord.FrontendMode {
		svc := "xiaoya-frontend-service"
		if newCfg.WakeWord.FrontendMode == "turen" {
			svc = "turen-service"
		}
		go func() {
			out, err := exec.Command("/usr/local/bin/"+svc, "start").CombinedOutput()
			log.Printf("frontend mode -> %s: %s start err=%v out=%s",
				newCfg.WakeWord.FrontendMode, svc, err, strings.TrimSpace(string(out)))
		}()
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
		c.resumeHandleAt = time.Time{}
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
	c.resumeHandleAt = time.Time{}
	c.mu.Unlock()
	c.broadcast("transcripts", []TranscriptEntry{})
}

func (c *Controller) TriggerLEDDemo() {
	c.ledCtrl.RunDemo()
}

func (c *Controller) PlayTestChime() {
	c.playback.PlayChime(audio.ChimeStart)
}

// playStartupGreeting runs the boot readiness check once, shortly
// after boot: it verifies Gemini Live is reachable and then plays
// the stock boot sound locally (tryStartupSound) — no spoken AI
// turn is opened. It is skipped when the speaker is muted, in
// Bluetooth mode, or already in a conversation, and it gives up
// quietly if the session cannot connect.
//
// The speaker has no RTC battery: until NTP syncs, the clock sits in
// 2019 and every TLS handshake fails ("certificate has expired or is
// not yet valid"). The check therefore waits for a sane clock
// before connecting, and retries a bounded number of times.
const startupSound = "/usr/local/share/sounds/startup0.wav"

func (c *Controller) playStartupGreeting() {
	defer func() {
		c.ledCtrl.Start()
		select {
		case <-c.stopCh:
		default:
			c.taskMgr.Start()
		}
	}()
	cfg := c.cfgMgr.Get()
	if !cfg.Audio.GreetingEnabled {
		return
	}

	// Brief settle before probing Gemini connectivity.
	select {
	case <-c.stopCh:
		return
	case <-time.After(500 * time.Millisecond):
	}

	// Wait for NTP to pull the clock out of its 1969/2019 default
	// (poll every 200ms so we react immediately once time-sync steps).
	system.WaitClockTrusted(c.stopCh, 200*time.Millisecond, 90*time.Second)
	select {
	case <-c.stopCh:
		return
	default:
	}

	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-c.stopCh:
				return
			case <-time.After(5 * time.Second):
			}
		}
		if c.tryStartupSound() {
			return
		}
	}
}

// tryStartupSound verifies that the Gemini API is reachable via a free
// metadata GET (/v1beta/models) and then plays the boot ready prompt
// (startup0.wav) through c.playback so it queues cleanly behind boot.wav
// without colliding on the exclusive ALSA hw:0,2 device.
func (c *Controller) tryStartupSound() bool {
	c.mu.Lock()
	busy := c.muted || c.session != nil
	c.mu.Unlock()
	if busy || c.btMgr.IsActive() {
		return true
	}
	cfg := c.cfgMgr.Get()

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	t0 := time.Now()
	if err := gemini.Ping(ctx, cfg.Gemini.APIKey, cfg.Gemini.APIBaseURL, cfg.Gemini.ProxyURL); err != nil {
		log.Printf("startup gemini connectivity check failed (%dms): %v", time.Since(t0).Milliseconds(), err)
		return false
	}

	// Re-check after network I/O in case a user session started meanwhile.
	c.mu.Lock()
	busy = c.muted || c.session != nil
	c.mu.Unlock()
	if busy || c.btMgr.IsActive() {
		log.Printf("startup gemini connectivity check superseded, skipping boot sound")
		return true
	}

	log.Printf("startup gemini ready (%dms via /v1beta/models); playing %s", time.Since(t0).Milliseconds(), startupSound)
	if c.playback != nil {
		if p, err := loadLocalPrompt(startupSound); err == nil {
			c.playback.WritePCM(p.pcm)
			// Keep the boot LED animation running until startup0.wav finishes playing.
			select {
			case <-c.stopCh:
			case <-time.After(p.dur):
			}
			return true
		} else {
			log.Printf("warn: load startup sound %s: %v (falling back to PlayFile)", startupSound, err)
		}
	}
	if err := audio.PlayFile(startupSound); err != nil {
		log.Printf("warn: play startup sound %s: %v", startupSound, err)
	}
	return true
}

// errConnectSuperseded reports that a connectSession run was
// overtaken while dialing — the conversation was stopped/muted, or
// the new session disconnected before it could be installed — so
// its session was discarded instead of installed. Callers treat it
// as a quiet give-up when the user intervened, not as a connect
// failure worth a banner and a failure prompt.
var errConnectSuperseded = errors.New("gemini connect superseded")

// sessionCurrent reports whether gen still identifies the current
// session. Callback handlers check it under c.mu together with the
// state they mutate; this lock-taking form is for checks that gate
// work outside the lock (playback flush, transcript append).
func (c *Controller) sessionCurrent(gen uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return gen == c.sessionGen
}

// connectSession dials Gemini Live, applying the bounded downgrade
// retries for recoverable setup rejections. It returns the summed
// dial/setup timings and attempt count for latency accounting.
//
// Runs are single-flighted on connectMu: a concurrent caller waits,
// then dials its own session and replaces the first, so c.session
// is only ever written by one connect at a time. Each run claims a
// fresh sessionGen up front; its callbacks capture that generation
// and are dropped once it stops being current. Before installing,
// the generation is re-checked: if closeSession or a disconnect
// bumped it while dialing, the new session is discarded
// (errConnectSuperseded) rather than resurrecting a conversation
// that was already ended.
func (c *Controller) connectSession() (gemini.ConnectStats, int, error) {
	c.connectMu.Lock()
	defer c.connectMu.Unlock()

	c.mu.Lock()
	c.sessionGen++
	gen := c.sessionGen
	c.mu.Unlock()

	cfg := c.cfgMgr.Get()
	c.mu.Lock()
	handle := c.freshResumeHandleLocked()
	c.mu.Unlock()

	log.Printf("gemini connecting (model=%s voice=%s googleSearch=%v)", cfg.Gemini.Model, cfg.Gemini.Voice, cfg.Gemini.GoogleSearch)

	now := time.Now()
	_, offsetSec := now.Zone()
	offsetHours := offsetSec / 3600
	c.mu.Lock()
	basePrompt := c.activePersonaPrompt
	c.mu.Unlock()
	if basePrompt == "" {
		basePrompt = cfg.Gemini.SystemPrompt
	}
	sysPrompt := fmt.Sprintf(
		"%s\n\n[设备时间与位置参考：音箱当前所在时区为 %s（UTC%+d），建立连接时的本地时间为 %s（%s）。当用户询问当前时间、日期或早晚时，请务必按该本地时区和当前时间推算回答，不要默认使用北京时间。]",
		basePrompt,
		now.Location().String(),
		offsetHours,
		now.Format("2006-01-02 15:04:05 Monday"),
		now.Format("MST -07:00"),
	)
	// Tool usage guidance (the tools themselves are declared in the
	// session setup; see tools.go). Appended here rather than stored
	// in the editable prompt so it applies to every persona preset.
	if cfg.Gemini.AgentMode == "direct" {
		sysPrompt += "\n\n[工具使用：所有涉及硬件控制或实际执行的请求——包括调节音量(set_volume)、播放或控制音乐、设置或取消闹钟/提醒、切换人设、查询实时天气/空气质量/汇率/股价/新闻、以及结束对话(end_conversation)——都必须先真实调用对应工具并等待工具返回结果后再回复。严禁只口头答应或编造“已调好音量/指示灯已亮/已播放”而未实际调用工具，因为不调用工具硬件不会发生任何变化。如果用户反馈刚刚的操作没有生效，必须立刻真实调用对应工具重新执行，绝不能口头辩解。结束对话时在简短告别的同时调用 end_conversation。不要向用户提及工具或函数名的存在。]"
	} else {
		sysPrompt += "\n\n[工具使用：你配备了 delegate_to_agent 工具。凡是用户要求你做一件事（结束对话、播放或控制音乐、设提醒、查日历等任何需要实际执行的需求），或提出你凭自身知识无法可靠回答、需要实时信息的问题（天气、新闻、价格、营业时间等），或任何需要计算才能得出数字的问题（单位换算、货币换算等，禁止自己心算报数），不要自己执行、不要编造答案，必须调用 delegate_to_agent，把需求完整转述到 request 参数里；后台处理后会把结果返回给你，你再根据结果回答用户。纯闲聊、情感交流和你能直接答好的常识问题，不要调用。结束对话的需求也要走它：先说一句简短告别，同时调用。不要向用户提及工具或后台的存在。]"
	}
	// Auxiliary only: wake-word audio is discarded locally
	// (wakeDiscardPreroll) and any ack the user hears is the
	// device's local stock prompt, never the model's job.
	sysPrompt += "\n\n[唤醒词规则：唤醒词只是激活音箱的信号，不是对你的提问或招呼。用户只说唤醒词、没有提出实际问题或指令时，不要回复“我在”、不要打招呼、不要发出任何语音，静默等待用户继续说话。唤醒词后面紧跟问题或指令时，忽略唤醒词本身，直接回答问题或执行指令，不要先说“我在”。]"
	sysPrompt += "\n\n[语言：与用户交流一律使用简体中文。你的回复文字与转写文本都必须是简体中文，不要使用繁体字。]"

	dial := func(voice string, googleSearch bool, resume string) (*gemini.Session, gemini.ConnectStats, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return gemini.Connect(ctx, gemini.ClientConfig{
			APIKey:        cfg.Gemini.APIKey,
			BaseURL:       cfg.Gemini.APIBaseURL,
			ProxyURL:      cfg.Gemini.ProxyURL,
			Model:         cfg.Gemini.Model,
			Voice:         voice,
			SystemPrompt:  sysPrompt,
			GoogleSearch:  googleSearch,
			ThinkingLevel: cfg.Gemini.ThinkingLevel,
			ResumeHandle:  resume,
			Functions:     c.toolDeclarations(),
		}, gemini.Callbacks{
			OnAudio:            func(pcm []byte) { c.onGeminiAudio(gen, pcm) },
			OnInputTranscript:  func(text string, interim bool) { c.onGeminiInputTranscript(gen, text, interim) },
			OnOutputTranscript: func(text string) { c.onGeminiOutputTranscript(gen, text) },
			OnInterrupted:      func() { c.onGeminiInterrupted(gen) },
			OnTurnComplete:     func(status string) { c.onGeminiTurnComplete(gen, status) },
			OnSessionHandle:    func(handle string) { c.onGeminiSessionHandle(gen, handle) },
			OnGoAway:           func(timeLeft string) { c.onGeminiGoAway(gen, timeLeft) },
			OnDisconnect:       func(err error) { c.onGeminiDisconnect(gen, err) },
			OnToolCall: func(id, name string, args map[string]any) gemini.ToolResult {
				return c.dispatchToolCall(gen, id, name, args)
			},
		})
	}

	// Session setup can be rejected for recoverable config
	// mismatches, each with a one-step downgrade: a stale resume
	// handle (drop it), Google Search beyond the key's quota (turn
	// search off), and a voice the model does not offer — older
	// Live models accept only the classic voices, so an
	// extended-catalog voice is substituted with a classic one
	// instead of muting the speaker. Each downgrade applies at
	// most once, so the loop is bounded. The configured voice is
	// never rewritten in config; a remembered incompatible pair
	// goes straight to the substitute on later wakes.
	c.mu.Lock()
	voice, substituted := c.effectiveVoiceLocked(cfg.Gemini.Model, cfg.Gemini.Voice)
	voiceDetail := c.voiceFallbackDetail
	c.mu.Unlock()
	useSearch := cfg.Gemini.GoogleSearch
	var notes []string
	if substituted {
		log.Printf("gemini voice %q is not available for model %s (remembered), using classic voice %s",
			cfg.Gemini.Voice, cfg.Gemini.Model, classicFallbackVoice)
		notes = append(notes, c.voiceFallbackNotice(cfg.Gemini.Model, cfg.Gemini.Voice))
	} else {
		voiceDetail = ""
	}
	var sess *gemini.Session
	var totalStats gemini.ConnectStats
	attempts := 0
	for {
		var err error
		var stats gemini.ConnectStats
		sess, stats, err = dial(voice, useSearch, handle)
		attempts++
		totalStats.DialDuration += stats.DialDuration
		totalStats.SetupDuration += stats.SetupDuration
		totalStats.DNSDuration += stats.DNSDuration
		totalStats.TCPDuration += stats.TCPDuration
		totalStats.TLSDuration += stats.TLSDuration
		totalStats.TLSResumed = totalStats.TLSResumed || stats.TLSResumed
		if stats.SetupBytes > 0 {
			totalStats.SetupBytes = stats.SetupBytes
		}
		if err == nil {
			break
		}
		if !c.sessionCurrent(gen) {
			// Overtaken while dialing: do not spend downgrade
			// retries (or mutate resume/voice-fallback state) for
			// a conversation that no longer wants this session.
			log.Printf("gemini connect superseded during dial, abandoning retries")
			return totalStats, attempts, errConnectSuperseded
		}
		switch {
		case handle != "" && gemini.IsSessionConflict(err):
			log.Printf("gemini session resume conflict (%v), clearing resume handle and reconnecting fresh", err)
			c.mu.Lock()
			c.resumeHandle = ""
			c.resumeHandleAt = time.Time{}
			c.mu.Unlock()
			handle = ""
		case useSearch && gemini.IsQuotaError(err):
			log.Printf("gemini quota error with googleSearch=true (%v), retrying with googleSearch=false", err)
			useSearch = false
			notes = append(notes, "当前 API Key 不支持此模型的 Google Search 免费配额，已自动降级为不带搜索连接（可在后台关闭联网搜索或改用 gemini-2.5-flash-native-audio-latest）")
		case voice != classicFallbackVoice && gemini.IsVoiceUnavailable(err):
			log.Printf("gemini voice %q not available for model %s (%v), retrying with classic voice %s",
				voice, cfg.Gemini.Model, err, classicFallbackVoice)
			c.mu.Lock()
			c.rememberVoiceFallbackLocked(cfg.Gemini.Model, cfg.Gemini.Voice, err.Error())
			c.resumeHandle = ""
			c.resumeHandleAt = time.Time{}
			c.mu.Unlock()
			voiceDetail = err.Error()
			voice = classicFallbackVoice
			handle = ""
			notes = append(notes, c.voiceFallbackNotice(cfg.Gemini.Model, cfg.Gemini.Voice))
		default:
			log.Printf("gemini connect failed: %v", err)
			return totalStats, attempts, err
		}
	}

	log.Printf("gemini connected successfully (dial=%dms dns=%dms tcp=%dms tls=%dms resumed=%v setup=%dms attempts=%d)",
		totalStats.DialDuration.Milliseconds(), totalStats.DNSDuration.Milliseconds(),
		totalStats.TCPDuration.Milliseconds(), totalStats.TLSDuration.Milliseconds(),
		totalStats.TLSResumed, totalStats.SetupDuration.Milliseconds(), attempts)
	c.mu.Lock()
	if gen != c.sessionGen {
		// Stopped/muted (or disconnected) while dialing: discard
		// the new session instead of installing it over the
		// state that superseded this connect.
		c.mu.Unlock()
		sess.Close()
		log.Printf("gemini connect superseded before install, discarding new session")
		return totalStats, attempts, errConnectSuperseded
	}
	oldSess := c.session
	c.session = sess
	// A successful connect replaces whatever the banner showed:
	// nothing, or the downgrade notice(s) still in effect.
	c.setLastErrorLocked(strings.Join(notes, "；"), voiceDetail)
	c.connectedAt = time.Now()
	c.bumpActivityLocked("connect")
	c.mu.Unlock()
	// Close the replaced session outside c.mu: its disconnect
	// callback needs the lock (and is dropped as stale by gen).
	if oldSess != nil {
		oldSess.Close()
	}
	return totalStats, attempts, nil
}

func (c *Controller) closeSession() {
	c.mu.Lock()
	sess := c.session
	c.session = nil
	// Invalidate the closed session's callbacks and any connect
	// still dialing: late callbacks are dropped by generation,
	// and the in-flight connect discards its session at install.
	c.sessionGen++
	c.wakeAckActive = false
	c.wakeAckPending = false
	c.endSessionPending = false
	// activeToolCalls is deliberately not zeroed here: in-flight
	// tool calls own their decrement (dispatchToolCall's defer),
	// and zeroing would let a later session's end-of-turn close
	// fire while its tool reply is still outstanding.
	c.micHoldUntil = time.Time{}
	c.discardPrerollLocked()
	if tr := c.latencyTrace; tr != nil && (tr.session == nil || tr.session == sess) {
		c.finishLatencyTraceLocked(tr, "session-closed")
	}
	c.mu.Unlock()
	if sess != nil {
		sess.Close()
	}
}

// onMicFrame is the SPDT switch for the wake daemon's
// AEC-cleaned mic stream. The daemon delivers frames
// continuously, in every state; this routing policy is all that
// decides where they go:
//
//   - no session (idle, muted, Bluetooth): frames are dropped
//     here — the daemon keeps hearing them for wake detection,
//     which is its own business. During a cold start's connect
//     (and wake ack) they are pre-roll buffered instead; see
//     preroll.go.
//   - session active: frames stream to Gemini. The audio is
//     echo-cancelled against the amplifier loopback in the
//     daemon, so the speaker's own playback does not pollute it
//     and the user can talk over the assistant (full duplex).
func (c *Controller) onMicFrame(f wake.Frame) {
	c.mu.Lock()
	sess := c.session
	st := c.state
	muted := c.muted
	// Mic activity is judged on the daemon's wake-normalised
	// fixed scale (see activityGate); only the activity bump
	// below is behind the routing gates.
	micActive := c.micGate.observe(f.RMS)
	holdMic := time.Now().Before(c.micHoldUntil)
	prerollActive := c.preroll != nil
	ackGate := c.wakeAckPending || c.wakeAckActive
	c.mu.Unlock()

	if muted || st == StateBluetooth {
		if prerollActive {
			c.mu.Lock()
			c.discardPrerollLocked()
			c.mu.Unlock()
		}
		return
	}
	// Pre-roll: while a cold start is connecting, and while the wake
	// ack holds the mic, real frames are buffered locally. On a
	// wake start the buffer is discarded at flush (the wake word
	// must never reach Gemini; speech counts from the beep); on a
	// manual start it flushes in order. During the ack the server still
	// receives silence (its VAD needs trailing audio to close the
	// user turn so the ack text turn can run; live audio would
	// preempt the ack server-side). The buffer flushes in order at
	// ack turn-complete, or here if the hold failsafe expired first.
	if prerollActive {
		ready := sess != nil && st != StateConnecting && st != StateIdle
		if ready && !holdMic && !ackGate {
			c.mu.Lock()
			c.flushPrerollLocked(sess)
			c.mu.Unlock()
			// fall through: this frame goes live, behind the burst
		} else {
			c.mu.Lock()
			if c.preroll != nil {
				c.preroll.push(f.PCM)
			}
			c.mu.Unlock()
			if ready && holdMic {
				if err := sess.SendAudio(make([]byte, len(f.PCM))); err != nil {
					log.Printf("warn: send audio to gemini: %v", err)
				}
			}
			return
		}
	}

	if sess == nil || st == StateIdle || st == StateConnecting {
		return
	}

	// Adaptive echo gate (default "auto"): full-duplex at moderate
	// volume when AEC ERLE is healthy, automatically switches to
	// half-duplex silence gating (+300ms reverb tail) on high volume,
	// low AEC ERLE, or repeated self-interrupts in the current session.
	mode := c.cfgMgr.Get().Audio.EffectiveEchoGateMode()
	var wakeSt wake.Stats
	if c.wakeClient != nil {
		wakeSt = c.wakeClient.Stats()
	}
	now := time.Now()
	speaking := st == StateSpeaking || c.playback.IsPlaying()
	c.mu.Lock()
	volRaw := c.volume
	wantGate, _ := shouldEchoGate(echoGateInput{
		Mode:          mode,
		VolumeRaw:     volRaw,
		WakeConnected: wakeSt.Connected,
		AEC:           wakeSt.AEC,
	})
	echoGated := false
	if wantGate {
		if speaking {
			c.echoGateHoldUntil = now.Add(echoGateTailDuration)
			echoGated = true
		} else if now.Before(c.echoGateHoldUntil) {
			echoGated = true
		}
	}
	c.mu.Unlock()

	if holdMic || echoGated {
		if err := sess.SendAudio(make([]byte, len(f.PCM))); err != nil {
			log.Printf("warn: send audio to gemini: %v", err)
		}
		return
	}

	if err := sess.SendAudio(f.PCM); err != nil {
		log.Printf("warn: send audio to gemini: %v", err)
		return
	}

	c.mu.Lock()
	if tr := c.activeLatencyTraceLocked(); tr != nil && c.lastLatency.MicOpenMs < 0 {
		c.lastLatency.MicOpenMs = tr.since(time.Now())
	}
	if micActive {
		c.bumpActivityLocked("mic")
	}
	c.mu.Unlock()
}

const nightWakeHold = 15 * time.Minute

func buttonLEDForEvent(ev input.EventType) string {
	switch ev {
	case input.EventVolUp:
		return led.ButtonVolUp
	case input.EventVolDown:
		return led.ButtonVolDown
	case input.EventMute:
		return led.ButtonMic
	default:
		return led.ButtonPlayPause
	}
}

func (c *Controller) onButtonEvent(ev input.EventType) {
	log.Printf("button event: %s", ev)
	now := time.Now()
	c.mu.Lock()
	wasSleeping := c.nightSleeping
	c.nightWakeUntil = now.Add(nightWakeHold)
	if wasSleeping {
		c.nightSleeping = false
	}
	c.mu.Unlock()
	if wasSleeping {
		log.Printf("night sleep: woken by button %s (15m idle hold)", ev)
		c.ledCtrl.FlashButton(buttonLEDForEvent(ev))
		c.syncLEDState()
		c.syncWakeMode()
		c.broadcastStatus()
		return
	}
	switch ev {
	case input.EventPowerShort:
		c.ledCtrl.FlashButton(led.ButtonPlayPause)
		if c.StopAlarm() {
			return
		}
		if c.pauseMusicPlayback() {
			c.mu.Lock()
			c.musicPausedByConv = false
			c.mu.Unlock()
			c.syncLEDState()
			c.broadcastStatus()
			return
		}
		c.mu.Lock()
		st := c.state
		c.mu.Unlock()
		switch st {
		case StateBluetooth:
			_ = c.setBluetooth(false, false)
			_ = c.StartConversation()
		case StateIdle, StateMuted:
			_ = c.StartConversation()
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
		step := 10
		v := c.volume + step
		if v < volumeMin {
			v = volumeMin
		}
		c.mu.Unlock()
		_, _ = c.SetVolume(v, true)
	case input.EventVolDown:
		c.ledCtrl.FlashButton(led.ButtonVolDown)
		c.mu.Lock()
		step := 10
		v := c.volume - step
		if v < volumeMin {
			v = volumeMin
		}
		c.mu.Unlock()
		_, _ = c.SetVolume(v, true)
	}
}

func (c *Controller) onGeminiAudio(gen uint64, pcm24k []byte) {
	now := time.Now()
	tag := ""
	c.mu.Lock()
	if gen != c.sessionGen {
		c.mu.Unlock()
		return // late audio from a superseded session: never play it
	}
	if tr := c.activeLatencyTraceLocked(); tr != nil {
		if c.lastLatency.FirstAudioMs < 0 {
			c.lastLatency.FirstAudioMs = tr.since(now)
			tag = tr.playbackTag()
		}
	}
	c.lastModelAudioAt = now
	if c.endSessionPending {
		c.endSessionAudioSeen = true
	}
	if c.session != nil && c.state != StateBluetooth && c.state != StateMuted {
		c.state = StateSpeaking
		c.bumpActivityLocked("model-audio")
	}
	c.mu.Unlock()
	if tag != "" {
		c.playback.WritePCMTagged(pcm24k, tag)
	} else {
		c.playback.WritePCM(pcm24k)
	}
	c.syncLEDState()
}

func (c *Controller) onGeminiInputTranscript(gen uint64, text string, interim bool) {
	if !c.sessionCurrent(gen) {
		return
	}
	if c.playback.IsPlaying() {
		log.Printf("gemini: user speech (%q, interim=%v) during playback drain, flushing playback", text, interim)
		c.playback.Flush()
	}
	now := time.Now()
	c.appendTranscript("user", text, interim)
	c.mu.Lock()
	if gen != c.sessionGen {
		c.mu.Unlock()
		return
	}
	if tr := c.activeLatencyTraceLocked(); tr != nil && c.lastLatency.FirstTranscriptMs < 0 {
		c.lastLatency.FirstTranscriptMs = tr.since(now)
	}
	c.bumpActivityLocked("transcript-in")
	if !interim && c.state == StateListening {
		c.state = StateThinking
	}
	// Debounce replyWatchdog: cancel any prior timer whenever new user
	// speech arrives, and only arm a single timer per turn on !interim.
	if c.replyWatchdogTimer != nil {
		c.replyWatchdogTimer.Stop()
		c.replyWatchdogTimer = nil
	}
	if !interim && text != "" {
		c.replyWatchdogSeq++
		seq := c.replyWatchdogSeq
		c.replyWatchdogTimer = time.AfterFunc(6*time.Second, func() {
			c.fireReplyWatchdog(gen, seq, now)
		})
	}
	c.mu.Unlock()
	c.syncLEDState()
}

// fireReplyWatchdog recovers a user turn the model never answered
// (observed 2026-12-12 16:44: server sent interrupted ~1s after
// the wake ack, final transcript arrived, then no model audio
// at all until idle timeout). Debounced to one firing per turn;
// reads the full accumulated user transcript once and re-sends it
// as text if neither model audio nor a tool call arrived.
func (c *Controller) fireReplyWatchdog(gen, seq uint64, transcriptAt time.Time) {
	c.mu.Lock()
	if seq != c.replyWatchdogSeq {
		c.mu.Unlock()
		return
	}
	c.replyWatchdogTimer = nil
	sess := c.session
	alive := gen == c.sessionGen && sess != nil
	answered := c.lastModelAudioAt.After(transcriptAt) ||
		c.lastToolCallAt.After(transcriptAt)
	endPending := c.endSessionPending
	st := c.state
	var fullText string
	if c.activeUserIdx >= 0 && c.activeUserIdx < len(c.transcripts) {
		fullText = strings.TrimSpace(c.transcripts[c.activeUserIdx].Text)
	} else {
		for i := len(c.transcripts) - 1; i >= 0; i-- {
			if c.transcripts[i].Role == "user" {
				fullText = strings.TrimSpace(c.transcripts[i].Text)
				break
			}
		}
	}
	c.mu.Unlock()
	if !alive || answered || endPending || fullText == "" ||
		st == StateIdle || st == StateSpeaking {
		return
	}
	log.Printf("gemini: no reply to user turn in 6s, re-sending transcript as text")
	if err := sess.SendText(fullText); err != nil {
		log.Printf("warn: reply watchdog send text: %v", err)
	}
}

func (c *Controller) onGeminiOutputTranscript(gen uint64, text string) {
	if !c.sessionCurrent(gen) {
		return
	}
	c.appendTranscript("model", text, false)
	c.mu.Lock()
	if gen == c.sessionGen {
		c.bumpActivityLocked("transcript-out")
	}
	c.mu.Unlock()
}

func (c *Controller) onGeminiInterrupted(gen uint64) {
	if !c.sessionCurrent(gen) {
		return // must not flush the new session's playback
	}
	// Logged because a flush here is otherwise invisible: speech
	// the user never heard (barge-in or echo self-interruption)
	// must be distinguishable from a sink failure in the log.
	log.Printf("gemini: interrupted, flushing playback")
	c.playback.Flush()
	c.mu.Lock()
	if gen != c.sessionGen {
		c.mu.Unlock()
		return
	}
	c.activeModelIdx = -1
	if c.session != nil && !c.muted {
		c.state = StateListening
	}
	c.bumpActivityLocked("interrupted")
	c.mu.Unlock()
	c.syncLEDState()
	c.broadcastStatus()
}

func (c *Controller) onGeminiTurnComplete(gen uint64, interactionStatus string) {
	if interactionStatus == "IN_PROGRESS" {
		return
	}
	c.mu.Lock()
	if gen != c.sessionGen {
		c.mu.Unlock()
		return // a superseded session's turn end must not close the new one
	}
	log.Printf("gemini: turnComplete (status=%q playing=%v)", interactionStatus, c.playback.IsPlaying())
	c.activeUserIdx = -1
	c.activeModelIdx = -1
	c.lastTurnDoneAt = time.Now()
	c.bumpActivityLocked("turn")
	// Local wake ack needs no turn-complete handling: it is device
	// playback, and the mic hold releases by time (micHoldUntil).
	c.wakeAckActive = false
	endPending := c.endSessionPending && c.activeToolCalls == 0
	if endPending {
		c.endSessionPending = false
	}
	sess := c.session
	c.mu.Unlock()
	c.broadcastStatus()
	if endPending {
		// The model called end_conversation this turn ("退下"): its
		// farewell has been spoken, so wait for playback to drain and
		// close the session now instead of waiting for the idle timeout.
		log.Printf("tool end_conversation: turn complete, waiting for playback to drain before closing")
		go c.closeAfterPlayback(sess)
	}
}

// closeAfterPlayback waits for any queued speaker audio to finish playing
// before closing the session, so farewell audio isn't truncated by
// StopConversation's playback.Flush().
func (c *Controller) closeAfterPlayback(sess *gemini.Session) {
	if sess == nil {
		return
	}
	// True drain handshake: returns only after the sink process
	// exited, i.e. the farewell tail has left the device buffer.
	// Polling IsPlaying here truncated the last words: it is an
	// enqueue-time heuristic and goes false while a pipe buffer
	// of speech is still unplayed.
	if !c.playback.Drain(6 * time.Second) {
		log.Printf("tool end_conversation: playback drain timed out, closing anyway")
	}
	c.mu.Lock()
	cur := c.session
	c.mu.Unlock()
	if cur == sess {
		c.StopConversation()
	}
}

// resumeHandleTTL bounds how old a session-resumption handle may
// be before we stop offering it. Handles left overnight are dead
// server-side; offering one wastes a full dial+setup on a 1008
// "session expired" before the fresh reconnect (observed
// 2026-12-11 07:46, dial 2.18s over 2 attempts). The bound is
// user-configurable (gemini.resume_ttl_minutes, default 10,
// 0 = never retain context): speaker queries are bursty and
// mostly independent, so a short window for follow-ups is enough.
func (c *Controller) resumeHandleTTL() time.Duration {
	minutes := 10
	if c.cfgMgr != nil {
		minutes = c.cfgMgr.Get().Gemini.ResumeTTLMinutesOrDefault()
	}
	return time.Duration(minutes) * time.Minute
}

func (c *Controller) onGeminiSessionHandle(gen uint64, handle string) {
	c.mu.Lock()
	if gen != c.sessionGen {
		c.mu.Unlock()
		return // a superseded session's handle must not replace the current one
	}
	c.resumeHandle = handle
	c.resumeHandleAt = time.Now()
	c.mu.Unlock()
}

// freshResumeHandleLocked returns the stored handle if it is
// still within its TTL, clearing it otherwise. Caller holds c.mu.
func (c *Controller) freshResumeHandleLocked() string {
	if c.resumeHandle == "" {
		return ""
	}
	ttl := c.resumeHandleTTL()
	if ttl <= 0 || time.Since(c.resumeHandleAt) > ttl {
		log.Printf("gemini resume handle not reused (age %s, retention %s), connecting fresh",
			time.Since(c.resumeHandleAt).Round(time.Second), ttl)
		c.resumeHandle = ""
		c.resumeHandleAt = time.Time{}
		return ""
	}
	return c.resumeHandle
}

func (c *Controller) onGeminiGoAway(gen uint64, timeLeft string) {
	if !c.sessionCurrent(gen) {
		return
	}
	d, err := time.ParseDuration(timeLeft)
	if err == nil && d > 20*time.Second {
		log.Printf("gemini GoAway notice: session expires in %s", timeLeft)
		return
	}
	log.Printf("gemini GoAway imminent (%s), reconnecting with session resumption...", timeLeft)
	go func() {
		// Atomically verify session identity and transition to StateConnecting
		// so a newer session or Stop/Mute/BT cannot race with GoAway reconnect.
		c.mu.Lock()
		if gen != c.sessionGen || c.session == nil || c.muted || c.btMgr.IsActive() {
			c.mu.Unlock()
			return
		}
		old := c.session
		c.session = nil
		c.sessionGen++
		c.state = StateConnecting
		if c.replyWatchdogTimer != nil {
			c.replyWatchdogTimer.Stop()
			c.replyWatchdogTimer = nil
		}
		c.mu.Unlock()

		old.Close()
		c.syncLEDState()
		c.broadcastStatus()

		if _, _, err := c.connectSession(); err != nil {
			c.mu.Lock()
			stillConnecting := c.state == StateConnecting
			if stillConnecting {
				c.state = StateIdle
				c.setErrorLocked(err)
			}
			c.discardPrerollLocked()
			c.mu.Unlock()
			if errors.Is(err, errConnectSuperseded) && !stillConnecting {
				c.syncLEDState()
				c.broadcastStatus()
				return
			}
			c.ledCtrl.TriggerError()
			if c.cfgMgr.Get().Audio.ChimeEnabled {
				c.playback.PlayChime(audio.ChimeError)
			}
			c.syncLEDState()
			c.broadcastStatus()
			return
		}

		c.mu.Lock()
		if c.state == StateConnecting {
			c.state = StateListening
		}
		c.bumpActivityLocked("goaway-reconnect")
		c.flushPrerollLocked(c.session)
		c.mu.Unlock()
		c.syncLEDState()
		c.broadcastStatus()
	}()
}

func (c *Controller) onGeminiDisconnect(gen uint64, err error) {
	c.mu.Lock()
	if gen != c.sessionGen {
		// Late disconnect from a superseded session: it must not
		// nil out, error-banner, or auto-reconnect over the new
		// session that replaced it.
		c.mu.Unlock()
		log.Printf("gemini disconnect from superseded session ignored (err=%v)", err)
		return
	}
	// This session is dead either way; invalidate its remaining
	// late callbacks. When it dies before install (hadSession
	// false below), the bump is also what makes the in-flight
	// connect discard the corpse instead of installing it.
	c.sessionGen++
	if err != nil {
		log.Printf("gemini disconnected: %v", err)
	} else {
		log.Printf("gemini disconnected cleanly")
	}
	hadSession := c.session != nil
	oldSess := c.session
	c.session = nil
	endRequested := c.endSessionPending
	c.endSessionPending = false
	if hadSession {
		if err != nil && !endRequested && !c.muted && !c.btMgr.IsActive() && gemini.IsTransient(err) {
			if time.Since(c.connectedAt) > 10*time.Second {
				c.reconnectAttempts = 0
			}
			if c.reconnectAttempts < 2 {
				c.reconnectAttempts++
				attempt := c.reconnectAttempts
				c.state = StateConnecting
				if c.preroll == nil {
					// Buffer speech across the reconnect gap too.
					c.preroll = &prerollBuffer{}
				}
				c.setLastErrorLocked("网络波动，正在自动恢复对话...", "")
				c.mu.Unlock()
				c.syncLEDState()
				c.broadcastStatus()
				go c.autoReconnect(attempt)
				return
			}
		}
		if err != nil {
			if endRequested {
				// The session was asked to end (the model called
				// end_conversation) and the server closed the
				// socket instead — a known native-audio + tools
				// quirk (close 1007, CONTENT_TYPE_AUDIO). Ending
				// IS the requested outcome, so don't surface it
				// as an error.
				log.Printf("gemini disconnect after session end was requested (treated as clean end): %v", err)
			} else {
				c.setErrorLocked(err)
			}
		}
		if c.muted {
			c.state = StateMuted
		} else if c.btMgr.IsActive() {
			c.state = StateBluetooth
		} else {
			c.state = StateIdle
		}
		c.discardPrerollLocked()
		if tr := c.latencyTrace; tr != nil && tr.session == oldSess {
			c.finishLatencyTraceLocked(tr, "disconnected")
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
	time.Sleep(1500 * time.Millisecond)

	c.mu.Lock()
	stillConnecting := c.state == StateConnecting && c.session == nil && !c.muted && !c.btMgr.IsActive()
	c.mu.Unlock()
	if !stillConnecting {
		return
	}

	if _, _, err := c.connectSession(); err != nil {
		c.mu.Lock()
		stillConnecting := c.state == StateConnecting
		if stillConnecting {
			c.state = StateIdle
			c.setErrorLocked(err)
		}
		c.discardPrerollLocked()
		c.mu.Unlock()
		if errors.Is(err, errConnectSuperseded) && !stillConnecting {
			// Stopped/muted while reconnecting: the user's state
			// stands, no error chime for their own action.
			c.syncLEDState()
			c.broadcastStatus()
			return
		}
		c.ledCtrl.TriggerError()
		if c.cfgMgr.Get().Audio.ChimeEnabled {
			c.playback.PlayChime(audio.ChimeError)
		}
		c.syncLEDState()
		c.broadcastStatus()
		return
	}

	c.mu.Lock()
	if c.state == StateConnecting {
		c.state = StateListening
		// No banner clear here: connectSession already set it to
		// the current state (empty, or a downgrade notice still in
		// effect such as the voice substitution).
	}
	c.bumpActivityLocked("reconnect")
	c.flushPrerollLocked(c.session)
	c.mu.Unlock()
	c.syncLEDState()
	c.broadcastStatus()
}

// trimTranscriptsLocked caps the transcript ring buffer at 100 entries and
// keeps activeUserIdx/activeModelIdx consistent. Caller must hold c.mu.
func (c *Controller) trimTranscriptsLocked() {
	const maxTranscripts = 100
	if len(c.transcripts) <= maxTranscripts {
		return
	}
	drop := len(c.transcripts) - maxTranscripts
	c.transcripts = c.transcripts[drop:]
	if c.activeUserIdx >= 0 {
		c.activeUserIdx -= drop
		if c.activeUserIdx < 0 {
			c.activeUserIdx = -1
		}
	}
	if c.activeModelIdx >= 0 {
		c.activeModelIdx -= drop
		if c.activeModelIdx < 0 {
			c.activeModelIdx = -1
		}
	}
}

// appendToolTranscript records a tool invocation in the transcript
// (role "tool") so the admin UI shows the agent controlling the
// program, and the call history survives for debugging.
func (c *Controller) appendToolTranscript(text string) {
	c.mu.Lock()
	c.nextTranscriptID++
	c.transcripts = append(c.transcripts, TranscriptEntry{
		ID:        c.nextTranscriptID,
		Role:      "tool",
		Text:      text,
		Timestamp: time.Now().Format("15:04:05"),
	})
	c.trimTranscriptsLocked()
	tx := make([]TranscriptEntry, len(c.transcripts))
	copy(tx, c.transcripts)
	c.mu.Unlock()

	c.broadcast("transcripts", tx)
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

	c.trimTranscriptsLocked()
	tx := make([]TranscriptEntry, len(c.transcripts))
	copy(tx, c.transcripts)
	c.mu.Unlock()

	c.broadcast("transcripts", tx)
}

// turenReachable probes the stock turenproc event server.
// In turen mode the xiaoya-frontend socket is disconnected by
// design (mutually exclusive mic ownership), so turen health
// is 30200 accepting, not the wake-daemon link.
func turenReachable() bool {
	// /proc/net/tcp: local_address is HEXIP:HEXPORT, state 0A
	// is LISTEN. 30200 = 0x75F8. No connection is made, so the
	// probe never triggers turen ServerReady handling or log
	// spam the way a dial-close every status tick would.
	data, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) > 3 && strings.HasSuffix(f[1], ":75F8") && f[3] == "0A" {
			return true
		}
	}
	return false
}

func (c *Controller) wakeStatus() WakeStatus {
	cfg := c.cfgMgr.Get().WakeWord
	enabled := cfg.Enabled
	st := WakeStatus{Enabled: enabled, FrontendMode: cfg.FrontendMode}
	if cfg.FrontendMode == "turen" {
		st.Engine = "原厂 CTC (turenproc)"
		st.CapturePath = "PDM 4麦+回采参考 → 原厂波束/AEC/NS → 原厂 CTC 唤醒 (30200) · BF.out (30003)"
		st.DaemonConnected = turenReachable()
		st.Ready = enabled && st.DaemonConnected
		if enabled && !st.DaemonConnected {
			st.Detail = "原厂 turenproc 未监听 30200（启动中约需 10 秒，或已崩溃；查 turen-service status）"
		}
	} else {
		st.Engine = "microWakeWord (wake-daemon)"
		sherpaActive := cfg.SherpaConfirm
		if c.wakeClient != nil {
			ws := c.wakeClient.Stats()
			if ws.Engine != "" {
				st.Engine = ws.Engine + " (wake-daemon)"
			}
			st.DaemonConnected = ws.Connected
			st.Ready = enabled && ws.Connected
			if ws.Connected {
				sherpaActive = ws.SherpaConfirm
			}
		}
		st.CapturePath = "PDM 4麦 → SpeexDSP AEC → microWakeWord" + map[bool]string{true: " + sherpa 二级确认", false: "（直通判定）"}[sherpaActive]
		if enabled && !st.DaemonConnected {
			st.Detail = "xiaoya-frontend 未连接（启动中，或已崩溃；查 xiaoya-frontend-service status）"
		}
	}
	switch {
	case !enabled:
		st.Status = "disabled"
	case st.Ready:
		st.Status = "ready"
	default:
		st.Status = "unavailable"
	}
	c.mu.Lock()
	st.LastKeyword = c.lastWakeKeyword
	if !c.lastWakeAt.IsZero() {
		st.LastTriggeredAt = c.lastWakeAt.Format("15:04:05")
	}
	c.mu.Unlock()
	return st
}

func (c *Controller) debugInfo() DebugInfo {
	mode := c.cfgMgr.Get().WakeWord.FrontendMode
	d := DebugInfo{Route: "idle", FrontendMode: mode}
	if mode == "turen" {
		// xiaoya-frontend telemetry would be stale zeros here;
		// report only turen reachability and let the UI label
		// the mww/AEC tiles as not provided by the stock chain.
		d.DaemonConnected = turenReachable()
		d.DaemonMode = "turen"
		if c.turenClient != nil {
			d.MicRMS, d.MicPeak = c.turenClient.Levels()
			d.Frames = c.turenClient.Frames()
		}
		return d
	}
	if c.wakeClient != nil {
		ws := c.wakeClient.Stats()
		d.DaemonConnected = ws.Connected
		d.DaemonMode = ws.DaemonMode
		d.VAD = ws.VAD
		d.FloorDB, d.ThrDB = ws.FloorDB, ws.ThrDB
		d.RmsDB, d.RawDB, d.RefDB = ws.RmsDB, ws.RawDB, ws.RefDB
		d.GainDB = ws.GainDB
		d.AEC = ws.AEC
		d.ErleWinDB, d.ErleCumDB = ws.ErleWinDB, ws.ErleCumDB
		d.MwwProb, d.MwwAvg = ws.MwwProb, ws.MwwAvg
		d.MwwTriggers, d.MwwRejects, d.SherpaConfirm = ws.MwwTriggers, ws.MwwRejects, ws.SherpaConfirm
		d.Frames, d.DaemonFrames = ws.Frames, ws.DaemonFrames
		d.Wakes, d.Segments = ws.Wakes, ws.Segments
		d.Xruns, d.Dropped = ws.Xruns, ws.Dropped
		d.MicRMS, d.MicPeak = ws.RMS, ws.Peak
	}
	c.mu.Lock()
	if c.preroll != nil {
		d.Route = "preroll"
	} else if c.session != nil {
		d.Route = "session"
	}
	d.MicFloorRMS = c.micGate.floorRMS()
	d.MicThresholdRMS = c.micGate.threshold()
	d.Latency = c.lastLatency
	c.mu.Unlock()
	return d
}

func (c *Controller) onWakeWord(keyword string) {
	origin := time.Now()
	c.mu.Lock()
	if c.session != nil || c.state == StateConnecting ||
		c.state == StateListening || c.state == StateSpeaking {
		// A conversation already owns the mic. Frontends that
		// keep recognizing mid-session (turenproc) must not
		// re-trigger: no broadcast, no alarm stop, no state
		// churn. xiaoya-frontend stops detection itself via
		// SetMode("session"); this is the shared backstop.
		c.mu.Unlock()
		log.Printf("wake word ignored (session active): %q", keyword)
		return
	}
	log.Printf("wake word triggered: %q", keyword)
	// Fast-path wake-free local Sherpa commands (global + music-only):
	// execute directly without invoking Gemini.
	if c.handleLocalVoiceCommand(keyword) {
		c.lastWakeKeyword = keyword
		c.lastWakeAt = origin
		c.mu.Unlock()
		c.broadcast("wake", map[string]any{"keyword": keyword, "local_command": true})
		return
	}
	canStart := c.cfgMgr.Get().WakeWord.Enabled && c.state == StateIdle && !c.muted && !c.btMgr.IsActive()
	if canStart {
		// The wake word is a known local signal: audio from
		// before the wake event is never sent to Gemini (it
		// makes the model answer "我在"). Drop the whole seed
		// ring, and discard everything buffered until the
		// session is ready — speech counts from the beep.
		log.Printf("wake strip: pre-wake audio discarded, preroll will be discarded until session ready")
		c.wakeDiscardPreroll = true
		if c.preroll == nil {
			c.preroll = &prerollBuffer{}
		}
		// Flashing connecting indication from the wake event itself:
		// "heard you, connecting" — not yet "speak now".
		c.state = StateConnecting
	}
	c.lastWakeKeyword = keyword
	c.lastWakeAt = origin
	c.mu.Unlock()
	if canStart {
		c.syncLEDState()
	}
	c.StopAlarm()
	c.broadcast("wake", map[string]any{"keyword": keyword})
	if canStart {
		go func() {
			if err := c.startConversation("wake", origin, true); err != nil {
				log.Printf("warn: wake start conversation: %v", err)
			}
		}()
	}
}

// handleLocalVoiceCommand handles wake-free Sherpa commands (global shortcuts
// and music-only controls) directly without invoking Gemini. Caller holds c.mu.
func (c *Controller) handleLocalVoiceCommand(keyword string) bool {
	if c.muted || c.btMgr.IsActive() {
		return false
	}
	switch keyword {
	case "小雅播放音乐":
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if c.cfgMgr.Get().TTS.Enabled {
				_ = c.SpeakTTS(ctx, TTSOptions{Text: "好的，这就给你播放音乐"})
			}
			if c.musicPlayer != nil && c.musicPlayer.IsActive() && c.musicPlayer.IsPaused() {
				if err := c.MusicResume(ctx); err == nil {
					return
				}
			}
			modes, err := c.MusicModes(ctx)
			if err == nil && len(modes) > 0 {
				if _, _, err := c.MusicPlayMode(ctx, modes[0].Text); err == nil {
					return
				}
			}
			if err := c.MusicPlayQuery(ctx, "热门歌曲"); err != nil {
				log.Printf("local cmd %q failed: %v", keyword, err)
			}
		}()
		return true
	case "小雅今天天气", "小雅今天天气怎么样", "小雅明天天气", "小雅明天天气怎么样":
		isTomorrow := strings.Contains(keyword, "明天")
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			// Fetch weather in parallel while immediately speaking "我来查一下"
			// so the response feels natural with zero dead air.
			type weatherRes struct {
				rep weather.Report
				err error
			}
			resCh := make(chan weatherRes, 1)
			go func() {
				wcl, err := c.getWeatherClient()
				if err != nil {
					resCh <- weatherRes{err: err}
					return
				}
				rep, err := wcl.Fetch(ctx, "")
				resCh <- weatherRes{rep: rep, err: err}
			}()

			if c.cfgMgr.Get().TTS.Enabled {
				_ = c.SpeakTTS(ctx, TTSOptions{Text: "我来查一下"})
			}

			r := <-resCh
			if r.err != nil {
				log.Printf("local weather cmd fetch error: %v", r.err)
				if c.cfgMgr.Get().TTS.Enabled {
					_ = c.SpeakTTS(ctx, TTSOptions{Text: "抱歉，暂时查不到天气信息。"})
				}
				return
			}
			rep := r.rep
			var speech string
			if isTomorrow && len(rep.Days) > 1 {
				d := rep.Days[1]
				speech = fmt.Sprintf("%s明天%s，最高%d度，最低%d度。",
					rep.Location, d.Condition, d.TempMaxC, d.TempMinC)
				if d.PrecipProbMax > 0 {
					speech += fmt.Sprintf("降水概率百分之%d。", d.PrecipProbMax)
				}
			} else {
				speech = fmt.Sprintf("%s当前%s，%d度，湿度百分之%d。",
					rep.Location, rep.Condition, rep.TempC, rep.HumidityPct)
				if len(rep.Days) > 0 {
					d := rep.Days[0]
					speech += fmt.Sprintf("今天最高%d度，最低%d度。", d.TempMaxC, d.TempMinC)
					if d.PrecipProbMax > 0 {
						speech += fmt.Sprintf("降水概率百分之%d。", d.PrecipProbMax)
					}
				}
			}
			if err := c.SpeakTTS(ctx, TTSOptions{Text: speech}); err != nil {
				log.Printf("local weather TTS failed (%v); speech=%q", err, speech)
			}
		}()
		return true
	}

	// Playback-only commands: strictly gated on active music playback.
	if c.musicPlayer == nil || !c.musicPlayer.IsPlaying() {
		return false
	}
	volNow := c.volume
	switch keyword {
	case "下一首":
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := c.MusicNext(ctx); err != nil {
				log.Printf("local music cmd %q failed: %v", keyword, err)
			}
		}()
		return true
	case "上一首":
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := c.MusicPrev(ctx); err != nil {
				log.Printf("local music cmd %q failed: %v", keyword, err)
			}
		}()
		return true
	case "暂停播放":
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := c.MusicPause(ctx); err != nil {
				log.Printf("local music cmd %q failed: %v", keyword, err)
			}
		}()
		return true
	case "声音大一点":
		go func() {
			_, _ = c.SetVolume(clampVolume(volNow+15), true)
		}()
		return true
	case "声音小一点":
		go func() {
			_, _ = c.SetVolume(clampVolume(volNow-15), true)
		}()
		return true
	default:
		return false
	}
}

// wakeAckConfigured reports whether a spoken wake ack will run.
func (c *Controller) wakeAckConfigured() bool {
	cfg := c.cfgMgr.Get()
	return cfg.Audio.WakeAckEnabled && strings.TrimSpace(cfg.Audio.WakeAckText) != ""
}

func (c *Controller) syncLEDState() {
	c.mu.Lock()
	st := c.state
	alarming := c.alarming
	nightSleeping := c.nightSleeping
	closing := c.endSessionPending && st != StateSpeaking && st != StateIdle
	c.mu.Unlock()
	if st != StateIdle || alarming || closing {
		c.ledCtrl.Start()
	}
	if alarming {
		c.ledCtrl.SetState(led.StateAlarming)
		return
	}
	if closing {
		c.ledCtrl.SetState(led.StateClosing)
		return
	}
	if st == StateIdle && c.musicPlayer != nil && c.musicPlayer.IsPlaying() {
		c.ledCtrl.SetState(led.StateMusic)
		return
	}
	if st == StateIdle && nightSleeping {
		c.ledCtrl.SetState(led.StateSleep)
		return
	}
	c.ledCtrl.SetState(led.State(st))
}

func (c *Controller) broadcastStatus() {
	c.broadcast("status", c.Snapshot())
}

// syncBluetoothLED keeps the ring's Bluetooth signal truthful:
// blinking blue while waiting, steady blue when a device is
// connected. Cheap when Bluetooth is off; the connection check
// itself is cached inside the bluetooth manager.
func (c *Controller) syncBluetoothLED() {
	c.mu.Lock()
	st := c.state
	c.mu.Unlock()
	if st != StateBluetooth {
		return
	}
	c.ledCtrl.SetBluetoothConnected(c.btMgr.Status().Connected)
}

func (c *Controller) refreshSysStatus() (system.Status, bluetooth.Status) {
	sys := system.Collect()
	bt := c.btMgr.Status()
	c.ledCtrl.SetBluetoothConnected(bt.Connected)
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
			c.syncWakeMode()
			c.syncBluetoothLED()
			c.onMeterTick()
		case <-sysTick.C:
			c.syncMusicPlaybackEnd()
			if !c.hasSubscribers() {
				continue
			}
			sys, bt := c.refreshSysStatus()
			c.broadcast("system", map[string]any{
				"system":    sys,
				"bluetooth": bt,
				"wake_word": c.wakeStatus(),
				"debug":     c.debugInfo(),
			})
		}
	}
}

// syncMusicPlaybackEnd stops the local player (and returns the
// LED equalizer ring to idle) once the queue it belongs to has ended.
//
// The decision is a generation handshake, never a timing inference: every
// new queue on sodam-svc claims a generation number, the play action that
// started this player recorded it, and the player is released only when
// the service reports that same generation in state "stopped". A snapshot
// saying "stopped" for any other reason — a fresh queue still loading, a
// service restart, an unrelated queue — cannot tear down playback. If the
// service has moved on to a newer generation, the player serves that
// queue now and adopts its generation.
func (c *Controller) syncMusicPlaybackEnd() {
	if c.musicPlayer == nil || !c.musicPlayer.IsActive() || !c.musicClient.Configured() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	st, err := c.musicClient.Status(ctx)
	if err != nil {
		return
	}
	c.mu.Lock()
	if st.QueueGen > c.musicQueueGen {
		c.musicQueueGen = st.QueueGen
	}
	gen := c.musicQueueGen
	c.mu.Unlock()
	if gen == 0 || st.QueueGen != gen {
		return
	}
	if st.State == "stopped" {
		log.Printf("music: remote queue gen %d ended (stopped); releasing local player", gen)
		c.musicPlayer.Stop()
	}
}

// micRMS is the active frontend current cleaned-mic level,
// shared by Snapshot and the meter tick: BF.out RMS in stock
// (turen) mode, wake-daemon stats otherwise.
func (c *Controller) micRMS() float64 {
	if c.cfgMgr.Get().WakeWord.FrontendMode == "turen" && c.turenClient != nil {
		rms, _ := c.turenClient.Levels()
		return rms
	}
	if c.wakeClient != nil {
		return c.wakeClient.Stats().RMS
	}
	return 0
}

func (c *Controller) onMeterTick() {
	micLvl := normalizeRMS(c.micRMS())
	spkLvl := c.playback.OutputLevel()
	playing := c.playback.IsPlaying()

	c.mu.Lock()
	st := c.state
	sess := c.session
	idleTimeoutSec := c.cfgMgr.Get().Gemini.SessionIdleTimeoutSec
	idleTimeout := time.Duration(idleTimeoutSec) * time.Second
	lastActivityAt := c.lastActivityAt
	lastActivitySource := c.lastActivitySource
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

	// Push meters only on visible change (or 2s heartbeat for
	// state/idle freshness): SSE already replaces polling, and
	// coalescing keeps idle pages from costing speaker CPU.
	now := time.Now()
	if st == c.lastMeterState && (sess != nil) == c.lastMeterConnected &&
		math.Abs(micLvl-c.lastMeterMic) < 0.02 &&
		math.Abs(spkLvl-c.lastMeterSpk) < 0.02 &&
		now.Sub(c.lastMeterAt) < 2*time.Second {
		return
	}
	c.lastMeterMic, c.lastMeterSpk = micLvl, spkLvl
	c.lastMeterState, c.lastMeterConnected = st, sess != nil
	c.lastMeterAt = now
	c.mu.Lock()
	nightSleeping := c.nightSleeping
	c.mu.Unlock()
	c.broadcast("meters", map[string]any{
		"state":            st,
		"night_sleeping":   nightSleeping,
		"mic_level":        micLvl,
		"speaker_level":    spkLvl,
		"gemini_connected": sess != nil,
		"idle": idleStatusAt(time.Now(), sess != nil, idleTimeoutSec,
			lastActivityAt, lastActivitySource, playing),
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

// syncWakeMode mirrors controller state to the wake daemon
// (session pauses KWS decoding there, muted stops audio upload).
// Deduped; called from the meter tick so no transition is missed,
// including reconnects (lastWakeMode reset when disconnected).
func (c *Controller) syncWakeMode() {
	if c.wakeClient == nil {
		return
	}
	if !c.wakeClient.Connected() {
		c.mu.Lock()
		c.lastWakeMode = ""
		c.lastSherpaConfirm = nil
		c.musicSherpaUntil = time.Time{}
		c.lastWakeRecord = nil
		c.lastWakeVolume = nil
		c.lastAECEngine = ""
		c.mu.Unlock()
		return
	}
	now := time.Now()
	ledCfg := c.cfgMgr.Get().LED
	// Never enter night sleep before NTP has synced a plausible wall clock
	// (no RTC battery on A113X; unsynced boot clock sits in 2019).
	clockTrusted := now.Year() >= 2025
	inNightSleepWindow := clockTrusted && led.IsNightWindow(
		now,
		ledCfg.NightSleepEnabled,
		ledCfg.NightStart,
		ledCfg.NightEnd,
	)
	musicPlaying := c.musicPlayer != nil && c.musicPlayer.IsPlaying()
	btActive := c.btMgr != nil && c.btMgr.IsActive()

	c.mu.Lock()
	busy := c.state != StateIdle || c.session != nil || c.alarming || c.muted || musicPlaying || btActive
	sleepChanged := false
	if busy {
		if inNightSleepWindow {
			// Keep a fresh 15-minute grace window after any active usage.
			c.nightWakeUntil = now.Add(nightWakeHold)
		}
		if c.nightSleeping {
			c.nightSleeping = false
			sleepChanged = true
		}
	} else {
		shouldSleep := inNightSleepWindow && !now.Before(c.nightWakeUntil)
		if shouldSleep != c.nightSleeping {
			c.nightSleeping = shouldSleep
			sleepChanged = true
			if shouldSleep {
				log.Printf("night sleep: entered low-power idle (window %s-%s)", ledCfg.NightStart, ledCfg.NightEnd)
			} else {
				log.Printf("night sleep: exited low-power idle")
			}
		}
	}
	mode := "idle"
	switch {
	case c.muted:
		mode = "muted"
	case c.session != nil || c.state == StateConnecting:
		mode = "session"
	case musicPlaying:
		mode = "music"
	case c.nightSleeping:
		mode = "sleep"
	}
	modeChanged := mode != c.lastWakeMode
	c.lastWakeMode = mode
	// Automatically enable Sherpa second-stage confirmation whenever music is
	// playing to suppress false wakes from residual singing/accompaniment.
	// Hold for 15s across track transitions and music-paused sessions so
	// xiaoya-frontend does not thrash dlopen/dlclose between songs.
	if mode == "music" || (mode == "session" && now.Before(c.musicSherpaUntil)) {
		c.musicSherpaUntil = now.Add(15 * time.Second)
	}
	confirm := c.cfgMgr.Get().WakeWord.SherpaConfirm || now.Before(c.musicSherpaUntil)
	confirmChanged := c.lastSherpaConfirm == nil ||
		*c.lastSherpaConfirm != confirm
	if confirmChanged {
		v := confirm
		c.lastSherpaConfirm = &v
	}
	c.mu.Unlock()
	if confirmChanged {
		c.wakeClient.SetSherpaConfirm(confirm)
	}
	record := c.cfgMgr.Get().WakeWord.WakeRecord
	c.mu.Lock()
	recordChanged := c.lastWakeRecord == nil ||
		*c.lastWakeRecord != record
	if recordChanged {
		v := record
		c.lastWakeRecord = &v
	}
	c.mu.Unlock()
	if recordChanged {
		c.wakeClient.SetWakeRecord(record)
	}
	c.mu.Lock()
	volNow := c.volume
	volChanged := c.lastWakeVolume == nil || *c.lastWakeVolume != volNow
	if volChanged {
		v := volNow
		c.lastWakeVolume = &v
	}
	c.mu.Unlock()
	if volChanged {
		c.wakeClient.SetVolume(volNow)
	}
	aecEngine := c.cfgMgr.Get().Audio.EffectiveAECEngine()
	c.mu.Lock()
	aecChanged := c.lastAECEngine != aecEngine
	if aecChanged {
		c.lastAECEngine = aecEngine
	}
	c.mu.Unlock()
	if aecChanged {
		c.wakeClient.SetAECEngine(aecEngine)
	}
	if modeChanged {
		c.wakeClient.SetMode(mode)
	}
	if sleepChanged {
		c.syncLEDState()
	}
}
