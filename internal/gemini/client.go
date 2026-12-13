package gemini

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"xiaoya-ai/internal/netutil"
)

const defaultWSBase = "wss://generativelanguage.googleapis.com"
const liveWSPath = "/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"

type ClientConfig struct {
	APIKey        string
	BaseURL       string
	ProxyURL      string
	Model         string
	Voice         string
	SystemPrompt  string
	GoogleSearch  bool
	ThinkingLevel string
	ResumeHandle  string
	Functions     []FunctionDeclaration
}

type Callbacks struct {
	OnAudio            func(pcm24k []byte)
	OnInputTranscript  func(text string, interim bool)
	OnOutputTranscript func(text string)
	OnInterrupted      func()
	OnTurnComplete     func(interactionStatus string)
	OnSessionHandle    func(handle string)
	OnGoAway           func(timeLeft string)
	OnDisconnect       func(err error)
	// OnToolCall executes one model function invocation asynchronously
	// in its own goroutine and returns the result sent back to the
	// model. A nil callback (or a nil Response) answers the call with
	// an error payload so the model's turn never stalls.
	OnToolCall func(id, name string, args map[string]any) ToolResult
}

// ToolResult is what an OnToolCall handler returns: the response
// payload for the model plus how the result should be scheduled.
type ToolResult struct {
	Response   map[string]any
	Scheduling string // "", "WHEN_IDLE", or "SILENT"
}

// ConnectStats breaks one connection attempt into the transport
// dial (DNS/TCP/TLS/WebSocket upgrade, through any proxy) and the
// setup handshake (setup message write to setupComplete). It is
// returned on failure too, so callers can account for downgrade
// retries that each pay a fresh dial+setup.
type ConnectStats struct {
	DialDuration  time.Duration
	SetupDuration time.Duration
	SetupBytes    int
	// Dial segment breakdown (direct connections only; zero when a
	// proxy is in use). WSDuration is the remainder of DialDuration
	// after DNS+TCP+TLS, i.e. the WebSocket upgrade round trip.
	DNSDuration time.Duration
	TCPDuration time.Duration
	TLSDuration time.Duration
	TLSResumed  bool
}

type Session struct {
	conn      *websocket.Conn
	writeMu   sync.Mutex
	audioCh   chan []byte
	closeOnce sync.Once
	closedCh  chan struct{}
	cb        Callbacks
	// answeredCalls deduplicates function calls by id across the
	// two delivery paths (toolCall message and functionCall parts
	// in serverContent); guarded by callsMu. Sessions are
	// short-lived, so the map is never pruned.
	callsMu       sync.Mutex
	answeredCalls map[string]bool
}

// Connect dials the Gemini Live WebSocket endpoint, performs the Setup handshake,
// and starts the background message receive loop.
func Connect(ctx context.Context, cfg ClientConfig, cb Callbacks) (*Session, ConnectStats, error) {
	var stats ConnectStats
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, stats, &Error{Kind: ErrKindConfig, Message: "gemini api_key is not configured"}
	}
	wsURL, err := buildWSURL(cfg.BaseURL, cfg.APIKey)
	if err != nil {
		return nil, stats, &Error{Kind: ErrKindConfig, Op: "build ws url", Err: err}
	}

	dialer, err := buildDialer(cfg.ProxyURL, &stats)
	if err != nil {
		return nil, stats, &Error{Kind: ErrKindConfig, Op: "build dialer", Err: err}
	}

	dialStart := time.Now()
	conn, resp, err := dialer.DialContext(ctx, wsURL, nil)
	stats.DialDuration = time.Since(dialStart)
	if err != nil {
		return nil, stats, classifyDialError(resp, err)
	}

	// Cancelling ctx during the setup handshake must not wait out
	// the setup read deadline: closing the conn unblocks the
	// pending write/read at once. The watcher exits when Connect
	// returns, so cancelling ctx afterwards does not kill the
	// established session.
	setupDone := make(chan struct{})
	defer close(setupDone)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-setupDone:
		}
	}()

	s := &Session{
		conn: conn,
		// Sized to hold a full pre-roll burst (5 s of 40 ms frames
		// buffered during connect) plus live margin, so flushing it
		// cannot drop its own head.
		audioCh:       make(chan []byte, 160),
		closedCh:      make(chan struct{}),
		cb:            cb,
		answeredCalls: make(map[string]bool),
	}

	setupMsg := BuildSetupMessage(SetupOptions{
		Model:         cfg.Model,
		Voice:         cfg.Voice,
		SystemPrompt:  cfg.SystemPrompt,
		GoogleSearch:  cfg.GoogleSearch,
		ThinkingLevel: cfg.ThinkingLevel,
		ResumeHandle:  cfg.ResumeHandle,
		Functions:     cfg.Functions,
	})
	setupStart := time.Now()
	setupRaw, err := json.Marshal(setupMsg)
	if err != nil {
		_ = conn.Close()
		return nil, stats, fmt.Errorf("marshal setup: %w", err)
	}
	setupRaw = append(setupRaw, '\n')
	stats.SetupBytes = len(setupRaw)
	if err := s.writeRaw(setupRaw); err != nil {
		stats.SetupDuration = time.Since(setupStart)
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, stats, fmt.Errorf("send setup: %w", ctx.Err())
		}
		return nil, stats, fmt.Errorf("send setup: %w", err)
	}

	// Wait for setupComplete before returning the active session.
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			stats.SetupDuration = time.Since(setupStart)
			_ = conn.Close()
			if ctx.Err() != nil {
				return nil, stats, fmt.Errorf("wait setupComplete: %w", ctx.Err())
			}
			return nil, stats, classifyWSError("wait setupComplete", err, cfg.ResumeHandle != "")
		}
		var msg ServerMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg.SetupComplete != nil {
			break
		}
	}
	stats.SetupDuration = time.Since(setupStart)
	const wsReadTimeout = 65 * time.Second
	_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
		return nil
	})

	go s.writeLoop()
	go s.readLoop()
	return s, stats, nil
}

func (s *Session) SendAudio(pcm16k []byte) error {
	if len(pcm16k) == 0 {
		return nil
	}
	select {
	case <-s.closedCh:
		return errors.New("session closed")
	default:
	}
	cp := make([]byte, len(pcm16k))
	copy(cp, pcm16k)
	select {
	case s.audioCh <- cp:
	default:
		// Drop oldest queued frame so audio capture never blocks on slow sockets.
		select {
		case <-s.audioCh:
		default:
		}
		select {
		case s.audioCh <- cp:
		default:
		}
	}
	return nil
}

func (s *Session) SendText(text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return s.writeJSON(BuildTextMessage(text))
}

func (s *Session) Close() {
	s.closeOnce.Do(func() {
		close(s.closedCh)
		s.writeMu.Lock()
		_ = s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(500*time.Millisecond))
		s.writeMu.Unlock()
		_ = s.conn.Close()
	})
}

func (s *Session) writeJSON(v any) error {
	if s.conn == nil {
		return errors.New("session not connected")
	}
	select {
	case <-s.closedCh:
		return errors.New("session closed")
	default:
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(8 * time.Second))
	return s.conn.WriteJSON(v)
}

func (s *Session) writeRaw(raw []byte) error {
	if s.conn == nil {
		return errors.New("session not connected")
	}
	select {
	case <-s.closedCh:
		return errors.New("session closed")
	default:
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(8 * time.Second))
	return s.conn.WriteMessage(websocket.TextMessage, raw)
}

func (s *Session) writeLoop() {
	pingTicker := time.NewTicker(20 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-s.closedCh:
			return
		case pcm := <-s.audioCh:
			if err := s.writeJSON(BuildAudioMessage(pcm)); err != nil {
				_ = s.conn.Close()
				return
			}
		case <-pingTicker.C:
			s.writeMu.Lock()
			err := s.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
			s.writeMu.Unlock()
			if err != nil {
				_ = s.conn.Close()
				return
			}
		}
	}
}

func (s *Session) readLoop() {
	var disconnectErr error
	defer func() {
		s.closeOnce.Do(func() {
			close(s.closedCh)
			_ = s.conn.Close()
		})
		if s.cb.OnDisconnect != nil {
			s.cb.OnDisconnect(disconnectErr)
		}
	}()

	for {
		_, data, err := s.conn.ReadMessage()
		if err != nil {
			select {
			case <-s.closedCh:
				return
			default:
				disconnectErr = classifyWSError("read", err, false)
				return
			}
		}
		_ = s.conn.SetReadDeadline(time.Now().Add(65 * time.Second))

		var msg ServerMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}

		if msg.SessionResumptionUpdate != nil && msg.SessionResumptionUpdate.NewHandle != "" {
			if s.cb.OnSessionHandle != nil {
				s.cb.OnSessionHandle(msg.SessionResumptionUpdate.NewHandle)
			}
		}
		if msg.GoAway != nil {
			if s.cb.OnGoAway != nil {
				s.cb.OnGoAway(msg.GoAway.TimeLeft)
			}
		}
		if msg.ToolCall != nil {
			s.handleToolCall(msg.ToolCall)
		}
		if msg.ToolCallCancellation != nil {
			log.Printf("gemini: tool call(s) cancelled by server: %v", msg.ToolCallCancellation.IDs)
		}
		if msg.ServerContent != nil {
			s.handleServerContent(msg.ServerContent)
		}
	}
}

// handleToolCall dispatches every function call in the message to
// the OnToolCall callback and sends one combined toolResponse.
// Calls without a handler get an error payload — leaving a call
// unanswered would stall the model's turn indefinitely.
func (s *Session) handleToolCall(tc *ToolCall) {
	go s.answerFunctionCalls(tc.FunctionCalls)
}

// answerFunctionCalls is the shared dispatch for both function-call
// delivery paths: the top-level toolCall message and functionCall
// parts inside serverContent model turns (some models use the
// latter). Calls are deduplicated by id across both paths —
// executing a tool twice (e.g. "next track") would be a bug.
func (s *Session) answerFunctionCalls(calls []FunctionCall) {
	responses := make([]FunctionResponse, 0, len(calls))
	for _, fc := range calls {
		if fc.ID != "" {
			s.callsMu.Lock()
			dup := s.answeredCalls[fc.ID]
			if !dup {
				s.answeredCalls[fc.ID] = true
			}
			s.callsMu.Unlock()
			if dup {
				log.Printf("gemini: duplicate function call %s (%s) ignored", fc.ID, fc.Name)
				continue
			}
		}
		var res ToolResult
		if s.cb.OnToolCall != nil {
			res = s.cb.OnToolCall(fc.ID, fc.Name, fc.Args)
		}
		if res.Response == nil {
			res.Response = map[string]any{"error": "tool not handled: " + fc.Name}
		}
		responses = append(responses, FunctionResponse{ID: fc.ID, Name: fc.Name, Response: res.Response, Scheduling: res.Scheduling})
	}
	if len(responses) == 0 {
		return
	}
	if err := s.writeJSON(ToolResponseMessage{ToolResponse: ToolResponse{FunctionResponses: responses}}); err != nil {
		log.Printf("gemini: send toolResponse failed: %v", err)
	}
}

func (s *Session) handleServerContent(sc *ServerContent) {
	if sc.Interrupted && s.cb.OnInterrupted != nil {
		s.cb.OnInterrupted()
	}

	if sc.InterimInputTranscription != nil && sc.InterimInputTranscription.Text != "" {
		if s.cb.OnInputTranscript != nil {
			s.cb.OnInputTranscript(sc.InterimInputTranscription.Text, true)
		}
	}
	if sc.InputTranscription != nil && sc.InputTranscription.Text != "" {
		if s.cb.OnInputTranscript != nil {
			s.cb.OnInputTranscript(sc.InputTranscription.Text, false)
		}
	}

	if sc.ModelTurn != nil {
		var fnCalls []FunctionCall
		for _, part := range sc.ModelTurn.Parts {
			if part.InlineData != nil && part.InlineData.Data != "" && strings.HasPrefix(part.InlineData.MIMEType, "audio/") {
				raw, err := base64.StdEncoding.DecodeString(part.InlineData.Data)
				if err == nil && len(raw) > 0 && s.cb.OnAudio != nil {
					s.cb.OnAudio(raw)
				}
			}
			if part.FunctionCall != nil {
				fnCalls = append(fnCalls, *part.FunctionCall)
			}
		}
		if len(fnCalls) > 0 {
			go s.answerFunctionCalls(fnCalls)
		}
	}

	if sc.OutputTranscription != nil && sc.OutputTranscription.Text != "" {
		if s.cb.OnOutputTranscript != nil {
			s.cb.OnOutputTranscript(sc.OutputTranscription.Text)
		}
	}

	if sc.TurnComplete && s.cb.OnTurnComplete != nil {
		s.cb.OnTurnComplete(sc.InteractionStatus)
	}
}

func buildWSURL(base, apiKey string) (string, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		base = defaultWSBase
	}
	base = strings.TrimRight(base, "/")
	if strings.HasPrefix(base, "https://") {
		base = "wss://" + strings.TrimPrefix(base, "https://")
	} else if strings.HasPrefix(base, "http://") {
		base = "ws://" + strings.TrimPrefix(base, "http://")
	}

	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("invalid api_base_url: %w", err)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = liveWSPath
	}
	q := u.Query()
	q.Set("key", strings.TrimSpace(apiKey))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func buildDialer(proxyURL string, stats *ConnectStats) (*websocket.Dialer, error) {
	netDialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 15 * time.Second,
	}
	proxyFn, dialFn, err := netutil.ResolveProxy(proxyURL, netDialer)
	if err != nil {
		return nil, err
	}
	d := &websocket.Dialer{
		HandshakeTimeout: 15 * time.Second,
		Proxy:            proxyFn,
		NetDialContext:   dialFn,
		TLSClientConfig:  netutil.TLSConfig(),
	}
	if proxyFn == nil && strings.TrimSpace(proxyURL) == "" {
		// Direct connection: dial TCP+TLS ourselves so the dial
		// segments (DNS/TCP/TLS) are measurable, resolving IPv4
		// first via netutil's cache. The home router's AAAA path
		// costs ~850ms; IPv4 answers in ~10ms (2026-12-11).
		d.NetDialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			t0 := time.Now()
			var raw net.Conn
			if ip := net.ParseIP(host); ip != nil {
				raw, err = netDialer.DialContext(ctx, network, addr)
				stats.TCPDuration = time.Since(t0)
			} else {
				ips, lerr := netutil.LookupIPv4(ctx, host)
				stats.DNSDuration = time.Since(t0)
				if lerr == nil && len(ips) > 0 {
					t1 := time.Now()
					for _, ip := range ips {
						raw, err = netDialer.DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
						if err == nil {
							break
						}
						if ctx.Err() != nil {
							break
						}
					}
					stats.TCPDuration = time.Since(t1)
					if raw == nil {
						netutil.InvalidateDNS(host)
					}
				} else {
					err = lerr
				}
				if raw == nil {
					// IPv4 path failed: standard dual-stack dial.
					t1 := time.Now()
					raw, err = netDialer.DialContext(ctx, network, addr)
					stats.TCPDuration += time.Since(t1)
					if err != nil {
						return nil, err
					}
				}
			}
			if err != nil {
				return nil, err
			}
			tlsCfg := netutil.TLSConfig()
			tlsCfg.ServerName = host
			tconn := tls.Client(raw, tlsCfg)
			t2 := time.Now()
			if err := tconn.HandshakeContext(ctx); err != nil {
				_ = raw.Close()
				return nil, err
			}
			stats.TLSDuration = time.Since(t2)
			stats.TLSResumed = tconn.ConnectionState().DidResume
			return tconn, nil
		}
	}
	return d, nil
}

// Ping verifies network connectivity, proxy reachability, and API key validity
// via a free metadata GET (/v1beta/models?pageSize=1) without opening a Gemini
// Live session or consuming any tokens.
func Ping(ctx context.Context, apiKey, baseURL, proxyURL string) error {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return errors.New("gemini api key is empty")
	}
	base := strings.TrimSpace(baseURL)
	if base == "" {
		base = "https://generativelanguage.googleapis.com"
	} else if strings.HasPrefix(base, "wss://") {
		base = "https://" + strings.TrimPrefix(base, "wss://")
	} else if strings.HasPrefix(base, "ws://") {
		base = "http://" + strings.TrimPrefix(base, "ws://")
	}
	u, err := url.Parse(base)
	if err != nil {
		return fmt.Errorf("invalid api_base_url: %w", err)
	}
	u.Path = "/v1beta/models"
	q := u.Query()
	q.Set("pageSize", "1")
	u.RawQuery = q.Encode()

	netDialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 15 * time.Second,
	}
	proxyFn, dialFn, err := netutil.ResolveProxy(proxyURL, netDialer)
	if err != nil {
		return err
	}
	tr := &http.Transport{
		Proxy:           proxyFn,
		DialContext:     dialFn,
		TLSClientConfig: netutil.TLSConfig(),
	}
	defer tr.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("x-goog-api-key", apiKey)

	client := &http.Client{Transport: tr, Timeout: 12 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gemini ping http %d", resp.StatusCode)
	}
	return nil
}
