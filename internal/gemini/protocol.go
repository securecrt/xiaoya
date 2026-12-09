// Package gemini implements the Gemini Live API (BidiGenerateContent) WebSocket protocol.
package gemini

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// Client messages

type SetupMessage struct {
	Setup BidiSetup `json:"setup"`
}

type BidiSetup struct {
	Model                    string                    `json:"model"`
	GenerationConfig         *GenerationConfig         `json:"generationConfig,omitempty"`
	SystemInstruction        *Content                  `json:"systemInstruction,omitempty"`
	Tools                    []Tool                    `json:"tools,omitempty"`
	SessionResumption        *SessionResumptionConfig  `json:"sessionResumption,omitempty"`
	ContextWindowCompression *ContextWindowCompression `json:"contextWindowCompression,omitempty"`
	InputAudioTranscription  *AudioTranscriptionConfig `json:"inputAudioTranscription,omitempty"`
	OutputAudioTranscription *AudioTranscriptionConfig `json:"outputAudioTranscription,omitempty"`
	RealtimeInputConfig      *RealtimeInputConfig      `json:"realtimeInputConfig,omitempty"`
}

type RealtimeInputConfig struct {
	AutomaticActivityDetection *AutomaticActivityDetection `json:"automaticActivityDetection,omitempty"`
}

type AutomaticActivityDetection struct {
	StartOfSpeechSensitivity string `json:"startOfSpeechSensitivity,omitempty"`
	PrefixPaddingMs          int    `json:"prefixPaddingMs,omitempty"`
	EndOfSpeechSensitivity   string `json:"endOfSpeechSensitivity,omitempty"`
	SilenceDurationMs        int    `json:"silenceDurationMs,omitempty"`
}

type GenerationConfig struct {
	ResponseModalities []string        `json:"responseModalities,omitempty"`
	SpeechConfig       *SpeechConfig   `json:"speechConfig,omitempty"`
	ThinkingConfig     *ThinkingConfig `json:"thinkingConfig,omitempty"`
}

type ThinkingConfig struct {
	ThinkingLevel string `json:"thinkingLevel,omitempty"`
}

type SpeechConfig struct {
	VoiceConfig *VoiceConfig `json:"voiceConfig,omitempty"`
}

type VoiceConfig struct {
	PrebuiltVoiceConfig *PrebuiltVoiceConfig `json:"prebuiltVoiceConfig,omitempty"`
}

type PrebuiltVoiceConfig struct {
	VoiceName string `json:"voiceName"`
}

type Content struct {
	Role  string `json:"role,omitempty"`
	Parts []Part `json:"parts"`
}

type Part struct {
	Text         string        `json:"text,omitempty"`
	InlineData   *InlineBlob   `json:"inlineData,omitempty"`
	FunctionCall *FunctionCall `json:"functionCall,omitempty"`
}

type InlineBlob struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

type Tool struct {
	GoogleSearch         *GoogleSearch         `json:"googleSearch,omitempty"`
	FunctionDeclarations []FunctionDeclaration `json:"functionDeclarations,omitempty"`
}

type GoogleSearch struct{}

// FunctionDeclaration declares one callable tool in the setup
// message. The model invokes it by sending a toolCall message; the
// client answers with a toolResponse (see ToolResponseMessage).
type FunctionDeclaration struct {
	Name        string  `json:"name"`
	Description string  `json:"description,omitempty"`
	Parameters  *Schema `json:"parameters,omitempty"`
}

// Schema is the subset of JSON Schema the Live API accepts for
// function parameters.
type Schema struct {
	Type        string             `json:"type"`
	Description string             `json:"description,omitempty"`
	Properties  map[string]*Schema `json:"properties,omitempty"`
	Required    []string           `json:"required,omitempty"`
	Enum        []string           `json:"enum,omitempty"`
	Items       *Schema            `json:"items,omitempty"`
}

type SessionResumptionConfig struct {
	Handle string `json:"handle,omitempty"`
}

type ContextWindowCompression struct {
	SlidingWindow *SlidingWindow `json:"slidingWindow,omitempty"`
}

type SlidingWindow struct{}

type AudioTranscriptionConfig struct{}

type RealtimeInputMessage struct {
	RealtimeInput RealtimeInput `json:"realtimeInput"`
}

type RealtimeInput struct {
	Audio          *InlineBlob `json:"audio,omitempty"`
	Text           string      `json:"text,omitempty"`
	AudioStreamEnd bool        `json:"audioStreamEnd,omitempty"`
}

// ToolResponseMessage answers a server toolCall. Every function
// call must get exactly one response with the same id and name, or
// the model's turn stalls.
type ToolResponseMessage struct {
	ToolResponse ToolResponse `json:"toolResponse"`
}

type ToolResponse struct {
	FunctionResponses []FunctionResponse `json:"functionResponses"`
}

type FunctionResponse struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
	// Scheduling controls when the model is shown the result:
	// "" (server default, interrupt and respond), "WHEN_IDLE",
	// or "SILENT" (the model never generates a reply to the
	// result — right for tools like end_conversation whose
	// farewell was already spoken before the call).
	Scheduling string `json:"scheduling,omitempty"`
}

// Server messages

type ServerMessage struct {
	SetupComplete           *json.RawMessage         `json:"setupComplete,omitempty"`
	ServerContent           *ServerContent           `json:"serverContent,omitempty"`
	SessionResumptionUpdate *SessionResumptionUpdate `json:"sessionResumptionUpdate,omitempty"`
	GoAway                  *GoAway                  `json:"goAway,omitempty"`
	ToolCall                *ToolCall                `json:"toolCall,omitempty"`
	ToolCallCancellation    *ToolCallCancellation    `json:"toolCallCancellation,omitempty"`
}

// ToolCall carries the model's function invocations for this turn.
type ToolCall struct {
	FunctionCalls []FunctionCall `json:"functionCalls"`
}

type FunctionCall struct {
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

// ToolCallCancellation withdraws earlier function calls (e.g. the
// user interrupted before the client answered).
type ToolCallCancellation struct {
	IDs []string `json:"ids"`
}

type ServerContent struct {
	ModelTurn                 *Content       `json:"modelTurn,omitempty"`
	InputTranscription        *Transcription `json:"inputTranscription,omitempty"`
	InterimInputTranscription *Transcription `json:"interimInputTranscription,omitempty"`
	OutputTranscription       *Transcription `json:"outputTranscription,omitempty"`
	Interrupted               bool           `json:"interrupted,omitempty"`
	GenerationComplete        bool           `json:"generationComplete,omitempty"`
	TurnComplete              bool           `json:"turnComplete,omitempty"`
	WaitingForInput           bool           `json:"waitingForInput,omitempty"`
	InteractionStatus         string         `json:"interactionStatus,omitempty"`
}

type Transcription struct {
	Text string `json:"text,omitempty"`
}

type SessionResumptionUpdate struct {
	NewHandle string `json:"newHandle,omitempty"`
	Resumable bool   `json:"resumable,omitempty"`
}

type GoAway struct {
	TimeLeft string `json:"timeLeft,omitempty"`
}

// SetupOptions defines parameters for constructing a BidiGenerateContentSetup payload.
type SetupOptions struct {
	Model         string
	Voice         string
	SystemPrompt  string
	GoogleSearch  bool
	ThinkingLevel string
	ResumeHandle  string
	Functions     []FunctionDeclaration
}

// BuildSetupMessage creates the initial WebSocket setup message.
func BuildSetupMessage(opts SetupOptions) SetupMessage {
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = "gemini-3.8-live"
	}
	if !strings.HasPrefix(model, "models/") {
		model = "models/" + model
	}

	genCfg := &GenerationConfig{
		ResponseModalities: []string{"AUDIO"},
	}
	if strings.TrimSpace(opts.Voice) != "" {
		genCfg.SpeechConfig = &SpeechConfig{
			VoiceConfig: &VoiceConfig{
				PrebuiltVoiceConfig: &PrebuiltVoiceConfig{
					VoiceName: strings.TrimSpace(opts.Voice),
				},
			},
		}
	}
	if strings.Contains(model, "extended-thinking") && opts.ThinkingLevel != "" {
		genCfg.ThinkingConfig = &ThinkingConfig{ThinkingLevel: opts.ThinkingLevel}
	}

	setup := BidiSetup{
		Model:                    model,
		GenerationConfig:         genCfg,
		InputAudioTranscription:  &AudioTranscriptionConfig{},
		OutputAudioTranscription: &AudioTranscriptionConfig{},
		RealtimeInputConfig: &RealtimeInputConfig{
			AutomaticActivityDetection: &AutomaticActivityDetection{
				EndOfSpeechSensitivity: "END_SENSITIVITY_LOW",
				SilenceDurationMs:      1200,
			},
		},
		ContextWindowCompression: &ContextWindowCompression{SlidingWindow: &SlidingWindow{}},
		SessionResumption:        &SessionResumptionConfig{Handle: opts.ResumeHandle},
	}

	if strings.TrimSpace(opts.SystemPrompt) != "" {
		setup.SystemInstruction = &Content{
			Parts: []Part{{Text: opts.SystemPrompt}},
		}
	}
	if opts.GoogleSearch {
		setup.Tools = append(setup.Tools, Tool{GoogleSearch: &GoogleSearch{}})
	}
	if len(opts.Functions) > 0 {
		setup.Tools = append(setup.Tools, Tool{FunctionDeclarations: opts.Functions})
	}

	return SetupMessage{Setup: setup}
}

// BuildAudioMessage encodes raw 16kHz S16_LE mono PCM into a realtimeInput audio message.
func BuildAudioMessage(pcm16k []byte) RealtimeInputMessage {
	return RealtimeInputMessage{
		RealtimeInput: RealtimeInput{
			Audio: &InlineBlob{
				MIMEType: "audio/pcm;rate=16000",
				Data:     base64.StdEncoding.EncodeToString(pcm16k),
			},
		},
	}
}

// BuildTextMessage creates a realtimeInput text message.
func BuildTextMessage(text string) RealtimeInputMessage {
	return RealtimeInputMessage{
		RealtimeInput: RealtimeInput{
			Text: text,
		},
	}
}

// BuildAudioEndMessage creates a realtimeInput audioStreamEnd signal.
func BuildAudioEndMessage() RealtimeInputMessage {
	return RealtimeInputMessage{
		RealtimeInput: RealtimeInput{
			AudioStreamEnd: true,
		},
	}
}
