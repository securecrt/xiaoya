// Package mcpclient manages external MCP Streamable HTTP servers, discovers
// their tools via tools/list, converts JSON Schemas to Gemini FunctionDeclarations,
// and executes remote tools/call requests with per-server timeouts and fault isolation.
package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"xiaoya-ai/internal/config"
	"xiaoya-ai/internal/gemini"
	"xiaoya-ai/internal/mcpproto"
)

// ServerStatus summarizes one configured external MCP server for the admin UI.
type ServerStatus struct {
	Name      string   `json:"name"`
	URL       string   `json:"url"`
	Enabled   bool     `json:"enabled"`
	Connected bool     `json:"connected"`
	ToolCount int      `json:"tool_count"`
	Tools     []string `json:"tools,omitempty"`
	LastError string   `json:"last_error,omitempty"`
	UpdatedAt string   `json:"updated_at,omitempty"`
}

// BoundTool pairs a Gemini FunctionDeclaration with the remote MCP server and
// original tool name needed to invoke it.
type BoundTool struct {
	ServerName string
	RemoteName string
	Decl       gemini.FunctionDeclaration
}

type cachedServer struct {
	cfg       config.MCPClientConfig
	sessionID string
	tools     []BoundTool
	connected bool
	lastErr   string
	updatedAt time.Time
}

// Manager holds discovered tools from external MCP servers.
type Manager struct {
	httpClient *http.Client
	reqID      atomic.Int64

	mu      sync.RWMutex
	configs []config.MCPClientConfig
	servers map[string]*cachedServer
}

// NewManager creates an external MCP client manager.
func NewManager() *Manager {
	return &Manager{
		httpClient: &http.Client{Timeout: 15 * time.Second},
		servers:    make(map[string]*cachedServer),
	}
}

// Configure replaces the configured server list and triggers a background
// refresh for enabled servers.
func (m *Manager) Configure(clients []config.MCPClientConfig) {
	m.mu.Lock()
	m.configs = append([]config.MCPClientConfig(nil), clients...)
	active := make(map[string]bool, len(clients))
	for _, c := range clients {
		key := sanitizeIdent(c.Name)
		if key == "" {
			continue
		}
		active[key] = true
		if cs, ok := m.servers[key]; ok {
			cs.cfg = c
			if !c.Enabled {
				cs.connected = false
				cs.tools = nil
				cs.lastErr = ""
			}
		} else {
			m.servers[key] = &cachedServer{cfg: c}
		}
	}
	for k := range m.servers {
		if !active[k] {
			delete(m.servers, k)
		}
	}
	m.mu.Unlock()
}

// TestOne performs a live initialize + tools/list probe against a single
// MCPClientConfig without mutating the manager's active server registry.
func (m *Manager) TestOne(ctx context.Context, cfg config.MCPClientConfig) ServerStatus {
	st := ServerStatus{
		Name:    cfg.Name,
		URL:     cfg.URL,
		Enabled: cfg.Enabled,
	}
	if strings.TrimSpace(cfg.URL) == "" {
		st.LastError = "URL 不能为空"
		return st
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	initParams, _ := json.Marshal(mcpproto.InitializeParams{
		ProtocolVersion: mcpproto.ProtocolVersion,
		Capabilities:    map[string]any{},
		ClientInfo:      mcpproto.Implementation{Name: "xiaoya-mini", Version: "1.0.0"},
	})
	_, sessionID, err := m.rpcCall(tctx, cfg, "", "initialize", initParams)
	if err != nil {
		st.LastError = fmt.Sprintf("initialize: %v", err)
		return st
	}
	rawResult, _, err := m.rpcCall(tctx, cfg, sessionID, "tools/list", nil)
	if err != nil {
		st.LastError = fmt.Sprintf("tools/list: %v", err)
		return st
	}
	var listRes mcpproto.ListToolsResult
	if err := json.Unmarshal(rawResult, &listRes); err != nil {
		st.LastError = fmt.Sprintf("decode tools/list: %v", err)
		return st
	}
	st.Connected = true
	st.ToolCount = len(listRes.Tools)
	st.UpdatedAt = time.Now().Format(time.RFC3339)
	for _, t := range listRes.Tools {
		st.Tools = append(st.Tools, t.Name)
	}
	return st
}

// RefreshAll queries initialize + tools/list on every enabled external MCP server.
func (m *Manager) RefreshAll(ctx context.Context) []ServerStatus {
	m.mu.RLock()
	cfgs := append([]config.MCPClientConfig(nil), m.configs...)
	m.mu.RUnlock()

	var wg sync.WaitGroup
	for _, c := range cfgs {
		if !c.Enabled || strings.TrimSpace(c.URL) == "" || sanitizeIdent(c.Name) == "" {
			continue
		}
		wg.Add(1)
		go func(cfg config.MCPClientConfig) {
			defer wg.Done()
			m.refreshOne(ctx, cfg)
		}(c)
	}
	wg.Wait()
	return m.Statuses()
}

func (m *Manager) refreshOne(parent context.Context, cfg config.MCPClientConfig) {
	key := sanitizeIdent(cfg.Name)
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	// 1. initialize handshake (best-effort session ID capture).
	initParams, _ := json.Marshal(mcpproto.InitializeParams{
		ProtocolVersion: mcpproto.ProtocolVersion,
		Capabilities:    map[string]any{},
		ClientInfo:      mcpproto.Implementation{Name: "xiaoya-mini", Version: "1.0.0"},
	})
	_, sessionID, err := m.rpcCall(ctx, cfg, "", "initialize", initParams)
	if err != nil {
		m.recordError(key, cfg, fmt.Errorf("initialize: %w", err))
		return
	}

	// 2. tools/list.
	rawResult, sessionID, err := m.rpcCall(ctx, cfg, sessionID, "tools/list", nil)
	if err != nil {
		m.recordError(key, cfg, fmt.Errorf("tools/list: %w", err))
		return
	}
	var listRes mcpproto.ListToolsResult
	if err := json.Unmarshal(rawResult, &listRes); err != nil {
		m.recordError(key, cfg, fmt.Errorf("decode tools/list: %w", err))
		return
	}

	allow := make(map[string]bool, len(cfg.AllowedTools))
	for _, a := range cfg.AllowedTools {
		if t := strings.TrimSpace(a); t != "" {
			allow[t] = true
		}
	}

	bound := make([]BoundTool, 0, len(listRes.Tools))
	for _, t := range listRes.Tools {
		if len(allow) > 0 && !allow[t.Name] {
			continue
		}
		declName := fmt.Sprintf("mcp_%s_%s", key, sanitizeIdent(t.Name))
		desc := strings.TrimSpace(t.Description)
		if desc == "" {
			desc = fmt.Sprintf("调用外部 MCP 服务 %s 的工具 %s", cfg.Name, t.Name)
		} else {
			desc = fmt.Sprintf("[外部MCP:%s] %s", cfg.Name, desc)
		}
		bound = append(bound, BoundTool{
			ServerName: cfg.Name,
			RemoteName: t.Name,
			Decl: gemini.FunctionDeclaration{
				Name:        declName,
				Description: desc,
				Parameters:  convertJSONSchema(t.InputSchema),
			},
		})
	}

	m.mu.Lock()
	m.servers[key] = &cachedServer{
		cfg:       cfg,
		sessionID: sessionID,
		tools:     bound,
		connected: true,
		lastErr:   "",
		updatedAt: time.Now(),
	}
	m.mu.Unlock()
	log.Printf("mcpclient: connected to %q (%s), loaded %d tools", cfg.Name, cfg.URL, len(bound))
}

func (m *Manager) recordError(key string, cfg config.MCPClientConfig, err error) {
	m.mu.Lock()
	m.servers[key] = &cachedServer{
		cfg:       cfg,
		connected: false,
		lastErr:   err.Error(),
		updatedAt: time.Now(),
	}
	m.mu.Unlock()
	log.Printf("mcpclient: %q (%s) failed: %v", cfg.Name, cfg.URL, err)
}

// BoundTools returns a snapshot of all currently loaded external MCP tools.
func (m *Manager) BoundTools() []BoundTool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []BoundTool
	for _, cfg := range m.configs {
		if !cfg.Enabled {
			continue
		}
		key := sanitizeIdent(cfg.Name)
		if cs, ok := m.servers[key]; ok && cs.connected {
			out = append(out, cs.tools...)
		}
	}
	return out
}

// Statuses returns per-server connection status for the Web UI.
func (m *Manager) Statuses() []ServerStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ServerStatus, 0, len(m.configs))
	for _, cfg := range m.configs {
		st := ServerStatus{
			Name:    cfg.Name,
			URL:     cfg.URL,
			Enabled: cfg.Enabled,
		}
		if cs, ok := m.servers[sanitizeIdent(cfg.Name)]; ok {
			st.Connected = cs.connected
			st.ToolCount = len(cs.tools)
			st.LastError = cs.lastErr
			if !cs.updatedAt.IsZero() {
				st.UpdatedAt = cs.updatedAt.Format(time.RFC3339)
			}
			for _, bt := range cs.tools {
				st.Tools = append(st.Tools, bt.RemoteName)
			}
		}
		out = append(out, st)
	}
	return out
}

// CallTool invokes a remote tool on the named external MCP server.
func (m *Manager) CallTool(ctx context.Context, serverName, remoteTool string, args map[string]any) (string, error) {
	key := sanitizeIdent(serverName)
	m.mu.RLock()
	cs, ok := m.servers[key]
	if !ok || !cs.cfg.Enabled {
		m.mu.RUnlock()
		return "", fmt.Errorf("mcp server %q is not enabled", serverName)
	}
	cfg := cs.cfg
	sid := cs.sessionID
	m.mu.RUnlock()

	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	params, err := json.Marshal(mcpproto.CallToolParams{
		Name:      remoteTool,
		Arguments: args,
	})
	if err != nil {
		return "", err
	}
	rawResult, _, err := m.rpcCall(callCtx, cfg, sid, "tools/call", params)
	if err != nil {
		return "", err
	}
	var res mcpproto.CallToolResult
	if err := json.Unmarshal(rawResult, &res); err != nil {
		return "", fmt.Errorf("decode tools/call result: %w", err)
	}
	var parts []string
	for _, block := range res.Content {
		if strings.TrimSpace(block.Text) != "" {
			parts = append(parts, strings.TrimSpace(block.Text))
		}
	}
	joined := strings.Join(parts, "\n")
	if res.IsError {
		if joined == "" {
			joined = "remote MCP tool returned an error"
		}
		return "", fmt.Errorf("%s", joined)
	}
	return joined, nil
}

func (m *Manager) rpcCall(ctx context.Context, cfg config.MCPClientConfig, sessionID, method string, params json.RawMessage) (json.RawMessage, string, error) {
	id := m.reqID.Add(1)
	reqBody, err := json.Marshal(mcpproto.Request{
		JSONRPC: mcpproto.JSONRPCVersion,
		ID:      json.RawMessage(fmt.Sprintf("%d", id)),
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, sessionID, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(cfg.URL), bytes.NewReader(reqBody))
	if err != nil {
		return nil, sessionID, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if tok := strings.TrimSpace(cfg.Token); tok != "" {
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	}
	if sessionID != "" {
		httpReq.Header.Set("Mcp-Session-Id", sessionID)
	}

	resp, err := m.httpClient.Do(httpReq)
	if err != nil {
		return nil, sessionID, err
	}
	defer resp.Body.Close()

	if sid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); sid != "" {
		sessionID = sid
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, sessionID, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBytes)))
	}

	var payload []byte
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		payload, err = readFirstSSEData(resp.Body)
	} else {
		payload, err = io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	}
	if err != nil {
		return nil, sessionID, err
	}

	var rpcResp struct {
		Result json.RawMessage    `json:"result"`
		Error  *mcpproto.RPCError `json:"error"`
	}
	if err := json.Unmarshal(payload, &rpcResp); err != nil {
		return nil, sessionID, fmt.Errorf("invalid JSON-RPC response: %w", err)
	}
	if rpcResp.Error != nil {
		return nil, sessionID, fmt.Errorf("RPC error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	return rpcResp.Result, sessionID, nil
}

func readFirstSSEData(r io.Reader) ([]byte, error) {
	sc := bufio.NewScanner(io.LimitReader(r, 2<<20))
	var lines []string
	for sc.Scan() {
		line := sc.Text()
		if line == "" && len(lines) > 0 {
			break
		}
		if strings.HasPrefix(line, "data:") {
			lines = append(lines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("empty SSE stream")
	}
	return []byte(strings.Join(lines, "\n")), nil
}

var identBadChars = regexp.MustCompile(`[^a-zA-Z0-9_]+`)

func sanitizeIdent(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = identBadChars.ReplaceAllString(s, "_")
	return strings.Trim(s, "_")
}

// convertJSONSchema maps a standard MCP JSON Schema object into Gemini's
// uppercase Schema format.
func convertJSONSchema(raw map[string]any) *gemini.Schema {
	if raw == nil {
		return &gemini.Schema{Type: "OBJECT", Properties: map[string]*gemini.Schema{}}
	}
	s := &gemini.Schema{}
	if t, ok := raw["type"].(string); ok && t != "" {
		s.Type = strings.ToUpper(t)
	} else {
		s.Type = "OBJECT"
	}
	if d, ok := raw["description"].(string); ok {
		s.Description = d
	}
	if props, ok := raw["properties"].(map[string]any); ok {
		s.Properties = make(map[string]*gemini.Schema, len(props))
		for k, v := range props {
			if vm, ok := v.(map[string]any); ok {
				s.Properties[k] = convertJSONSchema(vm)
			}
		}
	}
	if req, ok := raw["required"].([]any); ok {
		for _, item := range req {
			if str, ok := item.(string); ok {
				s.Required = append(s.Required, str)
			}
		}
	}
	if enumVals, ok := raw["enum"].([]any); ok {
		for _, item := range enumVals {
			if str, ok := item.(string); ok {
				s.Enum = append(s.Enum, str)
			}
		}
	}
	if items, ok := raw["items"].(map[string]any); ok {
		s.Items = convertJSONSchema(items)
	}
	return s
}
