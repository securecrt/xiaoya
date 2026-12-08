package gemini

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBuildSetupMessageSchema(t *testing.T) {
	msg := BuildSetupMessage(SetupOptions{
		Model:         "gemini-3.8-live",
		Voice:         "Aoede",
		SystemPrompt:  "你好小雅",
		GoogleSearch:  true,
		ThinkingLevel: "low",
		ResumeHandle:  "hdl_123",
	})

	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal setup: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("unmarshal setup: %v", err)
	}
	setup := decoded["setup"].(map[string]any)
	if setup["model"] != "models/gemini-3.8-live" {
		t.Fatalf("unexpected model: %v", setup["model"])
	}
	// Verify responseModalities and speechConfig are inside generationConfig (not top-level)
	if _, exists := setup["responseModalities"]; exists {
		t.Fatal("responseModalities must be nested inside generationConfig")
	}
	genCfg := setup["generationConfig"].(map[string]any)
	mods := genCfg["responseModalities"].([]any)
	if len(mods) != 1 || mods[0] != "AUDIO" {
		t.Fatalf("unexpected responseModalities: %v", mods)
	}
	if _, hasThinking := genCfg["thinkingConfig"]; hasThinking {
		t.Fatal("thinkingConfig should only be set for extended-thinking models")
	}
	tools := setup["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool (googleSearch), got %d", len(tools))
	}
	res := setup["sessionResumption"].(map[string]any)
	if res["handle"] != "hdl_123" {
		t.Fatalf("unexpected resume handle: %v", res["handle"])
	}
}

func TestBuildWSURL(t *testing.T) {
	u, err := buildWSURL("https://my-proxy.lan:8443", "SECRET")
	if err != nil {
		t.Fatalf("buildWSURL failed: %v", err)
	}
	if !strings.HasPrefix(u, "wss://my-proxy.lan:8443/ws/") || !strings.Contains(u, "key=SECRET") {
		t.Fatalf("unexpected ws URL: %s", u)
	}
}
