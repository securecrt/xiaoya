// Package mcpserver implements a lightweight Model Context Protocol (MCP)
// Streamable HTTP server (JSON-RPC 2.0 over POST /mcp) with optional Bearer
// token authentication.
package mcpserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"xiaoya-ai/internal/mcpproto"
)

// ToolHandler executes one MCP tool call and returns plain text output.
type ToolHandler func(ctx context.Context, args map[string]any) (string, error)

// ResourceHandler reads one MCP resource and returns its MIME type and text.
type ResourceHandler func(ctx context.Context) (mimeType string, text string, err error)

type registeredTool struct {
	spec mcpproto.Tool
	run  ToolHandler
}

type registeredResource struct {
	spec mcpproto.Resource
	read ResourceHandler
}

// Options configures server identity and dynamic auth/enablement callbacks.
type Options struct {
	Name    string
	Version string
	Enabled func() bool
	Token   func() string
}

// Server serves MCP Streamable HTTP requests over net/http.
type Server struct {
	opts Options

	mu        sync.RWMutex
	toolOrder []string
	tools     map[string]registeredTool
	resOrder  []string
	resources map[string]registeredResource
}

// New creates a new MCP Streamable HTTP server.
func New(opts Options) *Server {
	if opts.Name == "" {
		opts.Name = "xiaoya-mini"
	}
	if opts.Version == "" {
		opts.Version = "1.0.0"
	}
	return &Server{
		opts:      opts,
		tools:     make(map[string]registeredTool),
		resources: make(map[string]registeredResource),
	}
}

// RegisterTool registers a tool and its handler.
func (s *Server) RegisterTool(spec mcpproto.Tool, run ToolHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.tools[spec.Name]; !exists {
		s.toolOrder = append(s.toolOrder, spec.Name)
	}
	if spec.InputSchema == nil {
		spec.InputSchema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	s.tools[spec.Name] = registeredTool{spec: spec, run: run}
}

// RegisterResource registers a read-only resource and its reader.
func (s *Server) RegisterResource(spec mcpproto.Resource, read ResourceHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.resources[spec.URI]; !exists {
		s.resOrder = append(s.resOrder, spec.URI)
	}
	s.resources[spec.URI] = registeredResource{spec: spec, read: read}
}

// ServeHTTP handles MCP Streamable HTTP requests on /mcp.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.opts.Enabled != nil && !s.opts.Enabled() {
		http.Error(w, "MCP server is disabled", http.StatusServiceUnavailable)
		return
	}
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="xiaoya-mcp"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	switch r.Method {
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet:
		// Streamable HTTP allows GET for optional server-initiated SSE streams;
		// we are stateless request/response so return 405 per MCP spec.
		http.Error(w, "use POST for MCP JSON-RPC requests", http.StatusMethodNotAllowed)
		return
	case http.MethodPost:
		// handled below
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeRPC(w, mcpproto.Response{
			JSONRPC: mcpproto.JSONRPCVersion,
			Error:   &mcpproto.RPCError{Code: mcpproto.CodeParseError, Message: "read body failed"},
		})
		return
	}

	var req mcpproto.Request
	if err := json.Unmarshal(body, &req); err != nil {
		writeRPC(w, mcpproto.Response{
			JSONRPC: mcpproto.JSONRPCVersion,
			Error:   &mcpproto.RPCError{Code: mcpproto.CodeParseError, Message: "invalid JSON"},
		})
		return
	}
	if req.JSONRPC != "" && req.JSONRPC != mcpproto.JSONRPCVersion {
		writeRPC(w, mcpproto.Response{
			JSONRPC: mcpproto.JSONRPCVersion,
			ID:      req.ID,
			Error:   &mcpproto.RPCError{Code: mcpproto.CodeInvalidRequest, Message: "unsupported jsonrpc version"},
		})
		return
	}

	// JSON-RPC notifications have no id and expect 202 Accepted with empty body.
	if len(req.ID) == 0 || string(req.ID) == "null" {
		if strings.HasPrefix(req.Method, "notifications/") {
			w.WriteHeader(http.StatusAccepted)
			return
		}
	}

	resp := s.dispatch(r.Context(), req)
	writeRPC(w, resp)
}

func (s *Server) authorized(r *http.Request) bool {
	if s.opts.Token == nil {
		return false
	}
	want := strings.TrimSpace(s.opts.Token())
	if want == "" {
		// Fail closed: never expose MCP endpoints unauthenticated on the LAN.
		return false
	}
	got := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if !strings.HasPrefix(got, prefix) {
		return false
	}
	token := strings.TrimSpace(got[len(prefix):])
	return subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1
}

func (s *Server) dispatch(ctx context.Context, req mcpproto.Request) mcpproto.Response {
	resp := mcpproto.Response{
		JSONRPC: mcpproto.JSONRPCVersion,
		ID:      req.ID,
	}

	switch req.Method {
	case "initialize":
		resp.Result = mcpproto.InitializeResult{
			ProtocolVersion: mcpproto.ProtocolVersion,
			Capabilities: map[string]any{
				"tools":     map[string]any{"listChanged": false},
				"resources": map[string]any{"subscribe": false, "listChanged": false},
			},
			ServerInfo: mcpproto.Implementation{
				Name:    s.opts.Name,
				Version: s.opts.Version,
			},
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		s.mu.RLock()
		list := make([]mcpproto.Tool, 0, len(s.toolOrder))
		for _, name := range s.toolOrder {
			list = append(list, s.tools[name].spec)
		}
		s.mu.RUnlock()
		resp.Result = mcpproto.ListToolsResult{Tools: list}
	case "tools/call":
		var params mcpproto.CallToolParams
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
			resp.Error = &mcpproto.RPCError{Code: mcpproto.CodeInvalidParams, Message: "invalid tools/call params"}
			return resp
		}
		s.mu.RLock()
		tool, ok := s.tools[params.Name]
		s.mu.RUnlock()
		if !ok {
			resp.Error = &mcpproto.RPCError{Code: mcpproto.CodeInvalidParams, Message: fmt.Sprintf("unknown tool %q", params.Name)}
			return resp
		}
		text, err := tool.run(ctx, params.Arguments)
		if err != nil {
			resp.Result = mcpproto.CallToolResult{
				Content: []mcpproto.ContentBlock{{Type: "text", Text: err.Error()}},
				IsError: true,
			}
			return resp
		}
		resp.Result = mcpproto.CallToolResult{
			Content: []mcpproto.ContentBlock{{Type: "text", Text: text}},
		}
	case "resources/list":
		s.mu.RLock()
		list := make([]mcpproto.Resource, 0, len(s.resOrder))
		for _, uri := range s.resOrder {
			list = append(list, s.resources[uri].spec)
		}
		s.mu.RUnlock()
		resp.Result = mcpproto.ListResourcesResult{Resources: list}
	case "resources/read":
		var params mcpproto.ReadResourceParams
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.URI) == "" {
			resp.Error = &mcpproto.RPCError{Code: mcpproto.CodeInvalidParams, Message: "invalid resources/read params"}
			return resp
		}
		s.mu.RLock()
		res, ok := s.resources[params.URI]
		s.mu.RUnlock()
		if !ok {
			resp.Error = &mcpproto.RPCError{Code: mcpproto.CodeInvalidParams, Message: fmt.Sprintf("unknown resource %q", params.URI)}
			return resp
		}
		mime, text, err := res.read(ctx)
		if err != nil {
			resp.Error = &mcpproto.RPCError{Code: mcpproto.CodeInternalError, Message: err.Error()}
			return resp
		}
		if mime == "" {
			mime = "application/json"
		}
		resp.Result = mcpproto.ReadResourceResult{
			Contents: []mcpproto.ResourceContents{{
				URI:      params.URI,
				MimeType: mime,
				Text:     text,
			}},
		}
	default:
		resp.Error = &mcpproto.RPCError{
			Code:    mcpproto.CodeMethodNotFound,
			Message: fmt.Sprintf("method %q not found", req.Method),
		}
	}
	return resp
}

func writeRPC(w http.ResponseWriter, resp mcpproto.Response) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}
