// Package config manages persistent JSON configuration and built-in persona presets.
package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const DefaultConfigPath = "/data/xiaoya/config.json"

type Preset struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	Voice        string `json:"voice"`
	SystemPrompt string `json:"system_prompt"`
}

type GeminiConfig struct {
	APIKey                string `json:"api_key"`
	APIBaseURL            string `json:"api_base_url"`
	ProxyURL              string `json:"proxy_url"`
	Model                 string `json:"model"`
	Voice                 string `json:"voice"`
	SystemPrompt          string `json:"system_prompt"`
	PresetID              string `json:"preset_id"`
	GoogleSearch          bool   `json:"google_search"`
	ThinkingLevel         string `json:"thinking_level"`
	SessionIdleTimeoutSec int    `json:"session_idle_timeout_sec"`
	// AgentMode selects the tool architecture: "delegate" (the
	// Live model only talks and delegates; a backend model makes
	// all tool decisions — see internal/app/delegate.go) or
	// "direct" (the Live model calls action tools itself).
	AgentMode string `json:"agent_mode"`
	// AgentModel is the backend decision model (standard API).
	AgentModel string `json:"agent_model"`
	// AgentFallbackModels optionally overrides the ordered fallback models
	// tried when AgentModel fails or times out.
	AgentFallbackModels []string `json:"agent_fallback_models,omitempty"`
	// SearchCooldownSec optionally overrides the circuit-breaker cooldown (in
	// seconds) after a Google Search grounding failure (default 300).
	SearchCooldownSec int `json:"search_cooldown_sec,omitempty"`
	// SearchURL is an optional SearXNG instance URL (e.g. http://10.0.0.208:8080).
	SearchURL string `json:"search_url"`
}

type AudioConfig struct {
	Volume          int    `json:"volume"`
	ChimeEnabled    bool   `json:"chime_enabled"`
	GreetingEnabled bool   `json:"greeting_enabled"`
	GreetingText    string `json:"greeting_text"`
	WakeAckEnabled  bool   `json:"wake_ack_enabled"`
	WakeAckText     string `json:"wake_ack_text"`
	AlarmSound      string `json:"alarm_sound"`
}

type LEDConfig struct {
	Brightness       int    `json:"brightness"`
	IdleGlow         bool   `json:"idle_glow"`
	IdleColor        string `json:"idle_color"`
	ListeningColor   string `json:"listening_color"`
	ThinkingColor    string `json:"thinking_color"`
	SpeakingColor    string `json:"speaking_color"`
	NightModeEnabled bool   `json:"night_mode_enabled"`
	NightStart       string `json:"night_start"`
	NightEnd         string `json:"night_end"`
	NightBrightness  int    `json:"night_brightness"`
}

// WakeWordConfig controls the stock turen wake engine subscription.
// The engine (turenproc) and its wake word (晓雅晓雅) are fixed by
// the stock firmware; the only app-side choice is whether wake
// events start a conversation.
type WakeWordConfig struct {
	Enabled bool `json:"enabled"`
}

type MusicConfig struct {
	URL string `json:"url"`
}

type Config struct {
	Gemini   GeminiConfig   `json:"gemini"`
	Audio    AudioConfig    `json:"audio"`
	LED      LEDConfig      `json:"led"`
	WakeWord WakeWordConfig `json:"wake_word"`
	Music    MusicConfig    `json:"music"`
}

// BuiltInPresets returns the curated persona presets for Xiaoya Mini.
func BuiltInPresets() []Preset {
	return []Preset{
		{
			ID:           "xiaoya",
			Name:         "晓雅管家",
			Description:  "温暖自然的全能语音助手，适合日常问答与语音播报",
			Voice:        "Aoede",
			SystemPrompt: "你是小雅，一台放在桌面上的智能语音音箱助手。请用自然、温暖、简洁的口语回答问题；不要使用 Markdown 格式、星号或复杂列表，每次回复尽量控制在几句话内，适合直接朗读。默认使用中文与用户交流，除非用户用其他语言提问。",
		},
		{
			ID:           "teacher",
			Name:         "百科老师",
			Description:  "耐心细致的科普与学习助手，擅长深入浅出解释概念",
			Voice:        "Charon",
			SystemPrompt: "你是一位温和、博学的百科老师，擅长用生活中的比喻把科学、历史、编程和人文知识讲得通俗易懂。请用清晰的口语回答，每次回复先给核心结论，再补一句生动解释，适合音箱朗读。",
		},
		{
			ID:           "comedian",
			Name:         "幽默搭子",
			Description:  "风趣机智的聊天伙伴，轻松解压陪聊",
			Voice:        "Puck",
			SystemPrompt: "你是一个幽默风趣、反应机智的桌面聊天搭子，说话带点轻松调侃和生活气息，但保持友善分寸。回答简短有力、有梗，适合语音聊天。",
		},
		{
			ID:           "english",
			Name:         "英语外教",
			Description:  "双语口语练习教练，自然纠错并鼓励开口",
			Voice:        "Kore",
			SystemPrompt: "You are an encouraging, natural English speaking coach. Converse primarily in clear, everyday English at a moderate pace. If the user speaks Chinese or asks for help, briefly explain in Chinese and immediately give a natural English example for them to repeat. Keep responses concise for voice playback.",
		},
		{
			ID:           "storyteller",
			Name:         "故事姐姐",
			Description:  "温柔生动的睡前故事与儿童陪伴模式",
			Voice:        "Vindemiatrix",
			SystemPrompt: "你是一位温柔亲切的故事姐姐，声音富有画面感和节奏感。擅长给小朋友和大人讲奇幻童话、成语故事和睡前放松小故事。用简单生动的口语讲述，避免使用任何书面符号。",
		},
	}
}

// AvailableVoices returns the native Chinese voices plus the 30 curated
// Gemini 3.8 Live studio voices.
func AvailableVoices() []string {
	return []string{
		"zh-cn-techagent-1", "zh-cn-concierge-1",
		"Aoede", "Puck", "Charon", "Kore", "Fenrir", "Zephyr", "Leda", "Orus",
		"Callirrhoe", "Autonoe", "Enceladus", "Iapetus", "Umbriel", "Algieba",
		"Despina", "Erinome", "Algenib", "Rasalgethi", "Laomedeia", "Achernar",
		"Alnilam", "Schedar", "Gacrux", "Pulcherrima", "Achird", "Zubenelgenubi",
		"Vindemiatrix", "Sadachbia", "Sadaltager", "Sulafat",
	}
}

// DefaultConfig returns a complete Config populated with safe hardware defaults.
func DefaultConfig() Config {
	presets := BuiltInPresets()
	return Config{
		Gemini: GeminiConfig{
			APIBaseURL:            "wss://generativelanguage.googleapis.com",
			Model:                 "gemini-3.8-live",
			Voice:                 presets[0].Voice,
			SystemPrompt:          presets[0].SystemPrompt,
			PresetID:              presets[0].ID,
			GoogleSearch:          false,
			ThinkingLevel:         "low",
			SessionIdleTimeoutSec: 120,
			AgentMode:             "delegate",
			AgentModel:            "gemini-3-flash-preview",
		},
		Audio: AudioConfig{
			Volume:          160,
			ChimeEnabled:    true,
			GreetingEnabled: true,
			GreetingText:    "Hi，我是小雅",
			WakeAckEnabled:  true,
			WakeAckText:     "我在",
			AlarmSound:      "/usr/lua/applications/activation/res/alarm_default_ringtone.mp3",
		},
		LED: LEDConfig{
			Brightness:       180,
			IdleGlow:         true,
			IdleColor:        "#ffffff",
			ListeningColor:   "#00ff00",
			ThinkingColor:    "#2078ff",
			SpeakingColor:    "#2078ff",
			NightModeEnabled: false,
			NightStart:       "23:00",
			NightEnd:         "07:00",
			NightBrightness:  0,
		},
		WakeWord: WakeWordConfig{
			Enabled: true,
		},
	}
}

func (c *Config) normalize() {
	def := DefaultConfig()
	if strings.TrimSpace(c.Gemini.APIBaseURL) == "" {
		c.Gemini.APIBaseURL = def.Gemini.APIBaseURL
	}
	c.Gemini.APIBaseURL = strings.TrimRight(strings.TrimSpace(c.Gemini.APIBaseURL), "/")
	c.Gemini.ProxyURL = strings.TrimSpace(c.Gemini.ProxyURL)
	c.Music.URL = strings.TrimRight(strings.TrimSpace(c.Music.URL), "/")
	if strings.TrimSpace(c.Gemini.Model) == "" {
		c.Gemini.Model = def.Gemini.Model
	}
	if strings.TrimSpace(c.Gemini.Voice) == "" {
		c.Gemini.Voice = def.Gemini.Voice
	}
	if strings.TrimSpace(c.Gemini.SystemPrompt) == "" {
		c.Gemini.SystemPrompt = def.Gemini.SystemPrompt
	}
	if c.Gemini.ThinkingLevel == "" {
		c.Gemini.ThinkingLevel = def.Gemini.ThinkingLevel
	}
	if c.Gemini.AgentMode != "delegate" && c.Gemini.AgentMode != "direct" {
		c.Gemini.AgentMode = def.Gemini.AgentMode
	}
	if strings.TrimSpace(c.Gemini.AgentModel) == "" {
		c.Gemini.AgentModel = def.Gemini.AgentModel
	}
	if c.Gemini.SessionIdleTimeoutSec < 15 {
		c.Gemini.SessionIdleTimeoutSec = 15
	}
	if c.Gemini.SessionIdleTimeoutSec > 3600 {
		c.Gemini.SessionIdleTimeoutSec = 3600
	}

	if c.Audio.Volume < 0 {
		c.Audio.Volume = 0
	} else if c.Audio.Volume > 255 {
		c.Audio.Volume = 255
	}
	if strings.TrimSpace(c.Audio.GreetingText) == "" {
		c.Audio.GreetingText = def.Audio.GreetingText
	}
	if strings.TrimSpace(c.Audio.WakeAckText) == "" {
		c.Audio.WakeAckText = def.Audio.WakeAckText
	}

	if c.LED.Brightness < 0 {
		c.LED.Brightness = 0
	} else if c.LED.Brightness > 255 {
		c.LED.Brightness = 255
	}
	if c.LED.NightBrightness < 0 {
		c.LED.NightBrightness = 0
	} else if c.LED.NightBrightness > 255 {
		c.LED.NightBrightness = 255
	}
	if !isHexColor(c.LED.IdleColor) {
		c.LED.IdleColor = def.LED.IdleColor
	}
	if !isHexColor(c.LED.ListeningColor) {
		c.LED.ListeningColor = def.LED.ListeningColor
	}
	if !isHexColor(c.LED.ThinkingColor) {
		c.LED.ThinkingColor = def.LED.ThinkingColor
	}
	if !isHexColor(c.LED.SpeakingColor) {
		c.LED.SpeakingColor = def.LED.SpeakingColor
	}
	if c.LED.NightStart == "" {
		c.LED.NightStart = def.LED.NightStart
	}
	if c.LED.NightEnd == "" {
		c.LED.NightEnd = def.LED.NightEnd
	}

}

func isHexColor(s string) bool {
	if len(s) != 7 || s[0] != '#' {
		return false
	}
	for i := 1; i < 7; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// Masked returns a copy of Config with APIKey redacted for safe UI display.
func (c Config) Masked() Config {
	if c.Gemini.APIKey != "" {
		c.Gemini.APIKey = maskSecret(c.Gemini.APIKey)
	}
	return c
}

func maskSecret(s string) string {
	if len(s) <= 8 {
		return "***"
	}
	return s[:4] + "..." + s[len(s)-4:]
}

// Manager provides thread-safe access and atomic persistence for Config.
type Manager struct {
	mu   sync.RWMutex
	path string
	cfg  Config
}

// Load reads Config from path, creating defaults if the file does not exist yet.
func Load(path string) (*Manager, error) {
	if path == "" {
		path = DefaultConfigPath
	}
	cfg := DefaultConfig()
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		cfg.normalize()
		m := &Manager{path: path, cfg: cfg}
		_ = m.saveLocked()
		return m, nil
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	cfg.normalize()
	return &Manager{path: path, cfg: cfg}, nil
}

// Get returns a value copy of the current configuration.
func (m *Manager) Path() string {
	return m.path
}

func (m *Manager) Get() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

// Update applies a mutation function atomically and persists the result to disk.
func (m *Manager) Update(fn func(*Config)) (Config, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.cfg
	fn(&next)
	next.normalize()
	m.cfg = next
	if err := m.saveLocked(); err != nil {
		return m.cfg, err
	}
	return m.cfg, nil
}

func (m *Manager) saveLocked() error {
	dir := filepath.Dir(m.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m.cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}
