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

func TestBuildSetupMessageWithFunctions(t *testing.T) {
	msg := BuildSetupMessage(SetupOptions{
		Model:        "gemini-2.5-flash-native-audio-latest",
		GoogleSearch: true,
		Functions: []FunctionDeclaration{{
			Name:        "end_conversation",
			Description: "结束会话",
			Parameters: &Schema{
				Type: "OBJECT",
				Properties: map[string]*Schema{
					"farewell": {Type: "STRING", Description: "告别语"},
				},
			},
		}},
	})
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal setup: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("unmarshal setup: %v", err)
	}
	tools := decoded["setup"].(map[string]any)["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("expected 2 tool entries (search + functions), got %d", len(tools))
	}
	decls := tools[1].(map[string]any)["functionDeclarations"].([]any)
	fn := decls[0].(map[string]any)
	if fn["name"] != "end_conversation" {
		t.Fatalf("unexpected function name: %v", fn["name"])
	}
	params := fn["parameters"].(map[string]any)
	if params["type"] != "OBJECT" {
		t.Fatalf("unexpected parameters type: %v", params["type"])
	}
	props := params["properties"].(map[string]any)
	if props["farewell"].(map[string]any)["type"] != "STRING" {
		t.Fatalf("unexpected farewell schema: %v", props["farewell"])
	}
}

func TestToolCallParsingAndResponseShape(t *testing.T) {
	raw := `{"toolCall":{"functionCalls":[{"id":"call_1","name":"end_conversation","args":{"farewell":"回见"}}]}}`
	var msg ServerMessage
	if err := json.Unmarshal([]byte(raw), &msg); err != nil {
		t.Fatalf("unmarshal toolCall: %v", err)
	}
	if msg.ToolCall == nil || len(msg.ToolCall.FunctionCalls) != 1 {
		t.Fatalf("toolCall not parsed: %+v", msg)
	}
	fc := msg.ToolCall.FunctionCalls[0]
	if fc.ID != "call_1" || fc.Name != "end_conversation" || fc.Args["farewell"] != "回见" {
		t.Fatalf("unexpected function call: %+v", fc)
	}

	resp := ToolResponseMessage{ToolResponse: ToolResponse{FunctionResponses: []FunctionResponse{
		{ID: "call_1", Name: "end_conversation", Response: map[string]any{"result": "ok"}},
	}}}
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal toolResponse: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("unmarshal toolResponse: %v", err)
	}
	fr := decoded["toolResponse"].(map[string]any)["functionResponses"].([]any)[0].(map[string]any)
	if fr["id"] != "call_1" || fr["name"] != "end_conversation" || fr["response"].(map[string]any)["result"] != "ok" {
		t.Fatalf("unexpected functionResponse shape: %v", fr)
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
