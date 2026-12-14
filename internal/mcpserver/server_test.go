package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"xiaoya-ai/internal/mcpproto"
)

func postRPC(t *testing.T, h http.Handler, token string, req mcpproto.Request) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestServerLifecycleAndAuth(t *testing.T) {
	srv := New(Options{
		Name:    "xiaoya-test",
		Version: "1.0",
		Enabled: func() bool { return true },
		Token:   func() string { return "tok-123" },
	})
	srv.RegisterTool(mcpproto.Tool{
		Name:        "echo",
		Description: "echo input",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"msg": map[string]any{"type": "string"},
			},
			"required": []string{"msg"},
		},
	}, func(ctx context.Context, args map[string]any) (string, error) {
		msg, _ := args["msg"].(string)
		return "echo:" + msg, nil
	})
	srv.RegisterResource(mcpproto.Resource{
		URI:      "xiaoya://status",
		Name:     "Status",
		MimeType: "application/json",
	}, func(ctx context.Context) (string, string, error) {
		return "application/json", `{"state":"idle"}`, nil
	})

	// Unauthorized request must fail with 401.
	w := postRPC(t, srv, "", mcpproto.Request{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  "ping",
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}

	// Empty server token must fail closed (401) so MCP is never exposed unauthenticated.
	noTokSrv := New(Options{
		Name:    "xiaoya-notok",
		Enabled: func() bool { return true },
		Token:   func() string { return "" },
	})
	w = postRPC(t, noTokSrv, "", mcpproto.Request{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  "ping",
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when server token empty, got %d", w.Code)
	}

	// Initialize.
	w = postRPC(t, srv, "tok-123", mcpproto.Request{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  "initialize",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("initialize status=%d", w.Code)
	}

	// Notification returns 202.
	w = postRPC(t, srv, "tok-123", mcpproto.Request{
		JSONRPC: "2.0",
		Method:  "notifications/initialized",
	})
	if w.Code != http.StatusAccepted {
		t.Fatalf("notification status=%d want 202", w.Code)
	}

	// tools/call.
	params, _ := json.Marshal(mcpproto.CallToolParams{
		Name:      "echo",
		Arguments: map[string]any{"msg": "hi"},
	})
	w = postRPC(t, srv, "tok-123", mcpproto.Request{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`2`),
		Method:  "tools/call",
		Params:  params,
	})
	var resp struct {
		Result mcpproto.CallToolResult `json:"result"`
		Error  *mcpproto.RPCError      `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Error != nil || resp.Result.IsError || len(resp.Result.Content) != 1 || resp.Result.Content[0].Text != "echo:hi" {
		t.Fatalf("unexpected tools/call resp: %+v", resp)
	}

	// resources/read.
	rparams, _ := json.Marshal(mcpproto.ReadResourceParams{URI: "xiaoya://status"})
	w = postRPC(t, srv, "tok-123", mcpproto.Request{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`3`),
		Method:  "resources/read",
		Params:  rparams,
	})
	var rresp struct {
		Result mcpproto.ReadResourceResult `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rresp); err != nil {
		t.Fatal(err)
	}
	if len(rresp.Result.Contents) != 1 || rresp.Result.Contents[0].Text != `{"state":"idle"}` {
		t.Fatalf("unexpected resources/read resp: %+v", rresp)
	}
}
