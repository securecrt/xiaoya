package mcpclient

import (
	"context"
	"net/http/httptest"
	"testing"

	"xiaoya-ai/internal/config"
	"xiaoya-ai/internal/mcpproto"
	"xiaoya-ai/internal/mcpserver"
)

func TestClientConnectsToServerAndCallsTool(t *testing.T) {
	srv := mcpserver.New(mcpserver.Options{
		Name:    "ha-mock",
		Version: "1.0",
		Token:   func() string { return "secret" },
	})
	srv.RegisterTool(mcpproto.Tool{
		Name:        "turn_off_light",
		Description: "Turn off a room light",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"room": map[string]any{"type": "string", "description": "room name"},
			},
			"required": []string{"room"},
		},
	}, func(ctx context.Context, args map[string]any) (string, error) {
		room, _ := args["room"].(string)
		return "turned off " + room, nil
	})
	srv.RegisterTool(mcpproto.Tool{
		Name:        "dangerous_reset",
		Description: "Should be filtered by allowlist",
	}, func(ctx context.Context, args map[string]any) (string, error) {
		return "reset", nil
	})

	ts := httptest.NewServer(srv)
	defer ts.Close()

	mgr := NewManager()
	mgr.Configure([]config.MCPClientConfig{
		{
			Name:         "Home Assistant",
			URL:          ts.URL,
			Token:        "secret",
			Enabled:      true,
			TimeoutSec:   5,
			AllowedTools: []string{"turn_off_light"},
		},
	})
	statuses := mgr.RefreshAll(context.Background())
	if len(statuses) != 1 || !statuses[0].Connected || statuses[0].ToolCount != 1 {
		t.Fatalf("unexpected statuses: %+v", statuses)
	}

	tools := mgr.BoundTools()
	if len(tools) != 1 {
		t.Fatalf("expected 1 bound tool, got %d", len(tools))
	}
	if tools[0].Decl.Name != "mcp_home_assistant_turn_off_light" {
		t.Fatalf("unexpected namespaced tool name: %q", tools[0].Decl.Name)
	}
	if tools[0].Decl.Parameters == nil || tools[0].Decl.Parameters.Type != "OBJECT" {
		t.Fatalf("unexpected converted schema: %+v", tools[0].Decl.Parameters)
	}

	out, err := mgr.CallTool(context.Background(), "Home Assistant", "turn_off_light", map[string]any{"room": "bedroom"})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if out != "turned off bedroom" {
		t.Fatalf("CallTool output=%q want 'turned off bedroom'", out)
	}
}
