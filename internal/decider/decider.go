// Package decider is the backend decision layer of the hybrid
// architecture: the Gemini Live model only talks, while this
// client asks a stronger text model (standard generateContent
// API) to make every tool decision.
//
// Decide forces a structured outcome: the model is called with
// toolConfig mode=ANY over the action-tool declarations plus two
// pseudo-tools (answer_question, no_action), so it must return
// exactly one function call — there is no "just chat and forget
// the tool" failure mode, and every decision is a loggable,
// testable artifact. AnswerWithSearch produces a grounded answer
// (Google Search) for questions that need live information.
package decider

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/net/proxy"

	"xiaoya-ai/internal/certs"
	"xiaoya-ai/internal/gemini"
)

// Message is one conversation turn for context (role "user" or
// "model").
type Message struct {
	Role string
	Text string
}

// ToolCall represents a single action tool invocation returned by the decider.
type ToolCall struct {
	Name string
	Args map[string]any
}

// Decision is the decider's structured verdict for one request.
type Decision struct {
	Kind        string         // "tool" | "answer" | "no_action"
	ToolName    string         // Kind == "tool" (first tool, for compatibility)
	Args        map[string]any // Kind == "tool" (first tool's args)
	ToolCalls   []ToolCall     // Kind == "tool" (all parallel tool calls in this turn)
	Answer      string         // Kind == "answer", when NeedsSearch is false
	NeedsSearch bool           // Kind == "answer": answer via AnswerWithSearch
	SearchQuery string         // Kind == "answer" && NeedsSearch
}

// Pseudo-tool names the decider adds next to the action tools.
const (
	ToolAnswerQuestion = "answer_question"
	ToolNoAction       = "no_action"
)

var pseudoTools = []gemini.FunctionDeclaration{
	{
		Name: "answer_question",
		Description: "当用户在提问题、且不需要执行任何动作工具时调用。凭常识能可靠回答的，把简短答案写进 answer（口语化、适合朗读）；" +
			"涉及实时信息（天气、新闻、价格、营业时间、赛况等）或你不确定的事实时，把 needs_search 设为 true 并在 search_query 里写清要查什么，不要编造答案。",
		Parameters: &gemini.Schema{
			Type: "OBJECT",
			Properties: map[string]*gemini.Schema{
				"answer":       {Type: "STRING", Description: "不需要查实时信息时，直接写出完整答案"},
				"needs_search": {Type: "BOOLEAN", Description: "是否需要联网搜索实时信息才能回答"},
				"search_query": {Type: "STRING", Description: "需要搜索时，要查询的内容（一句话，带地点等关键限定）"},
			},
		},
	},
	{
		Name:        "no_action",
		Description: "当用户的需求是纯闲聊、情感交流、讲笑话，或不需要任何动作与外部信息时调用。",
		Parameters:  &gemini.Schema{Type: "OBJECT"},
	},
}

type Client struct {
	apiKey              string
	model               string
	base                string
	http                *http.Client
	searchCooldownUntil atomic.Int64
}

// New builds a decider client. baseURL accepts the same forms as
// the Live config (wss://, ws://, https://, http://, with or
// without the Live path); only scheme and host are used.
func New(apiKey, model, baseURL, proxyURL string) (*Client, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("decider: api key is not configured")
	}
	if strings.TrimSpace(model) == "" {
		model = "gemini-3-flash-preview"
	}
	base := strings.TrimSpace(baseURL)
	if base == "" {
		base = "https://generativelanguage.googleapis.com"
	}
	switch {
	case strings.HasPrefix(base, "wss://"):
		base = "https://" + strings.TrimPrefix(base, "wss://")
	case strings.HasPrefix(base, "ws://"):
		base = "http://" + strings.TrimPrefix(base, "ws://")
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("decider: invalid api base url %q", baseURL)
	}
	base = u.Scheme + "://" + u.Host

	transport := &http.Transport{
		DialContext: (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		TLSClientConfig: &tls.Config{
			RootCAs:    certs.RootCAs(),
			MinVersion: tls.VersionTLS12,
		},
		ResponseHeaderTimeout: 20 * time.Second,
	}
	if err := applyProxy(transport, proxyURL); err != nil {
		return nil, err
	}

	return &Client{
		apiKey: apiKey,
		model:  model,
		base:   base,
		http:   &http.Client{Transport: transport, Timeout: 30 * time.Second},
	}, nil
}

func applyProxy(t *http.Transport, proxyURL string) error {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return nil
	}
	u, err := url.Parse(proxyURL)
	if err != nil {
		return fmt.Errorf("decider: invalid proxy url: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		t.Proxy = http.ProxyURL(u)
	case "socks5", "socks5h":
		var auth *proxy.Auth
		if u.User != nil {
			pw, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: pw}
		}
		sd, err := proxy.SOCKS5("tcp", u.Host, auth, proxy.Direct)
		if err != nil {
			return fmt.Errorf("decider: invalid socks5 proxy: %w", err)
		}
		t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if cd, ok := sd.(proxy.ContextDialer); ok {
				return cd.DialContext(ctx, network, addr)
			}
			return sd.Dial(network, addr)
		}
	default:
		return fmt.Errorf("decider: unsupported proxy scheme %q", u.Scheme)
	}
	return nil
}

// --- wire types ---

type genPart struct {
	Text         string        `json:"text,omitempty"`
	FunctionCall *functionCall `json:"functionCall,omitempty"`
}

type functionCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type genContent struct {
	Role  string    `json:"role,omitempty"`
	Parts []genPart `json:"parts"`
}

type genRequest struct {
	SystemInstruction *genContent  `json:"systemInstruction,omitempty"`
	Contents          []genContent `json:"contents"`
	Tools             []genTool    `json:"tools,omitempty"`
	ToolConfig        *genToolCfg  `json:"toolConfig,omitempty"`
}

type genTool struct {
	FunctionDeclarations []gemini.FunctionDeclaration `json:"functionDeclarations,omitempty"`
	GoogleSearch         *struct{}                    `json:"googleSearch,omitempty"`
}

type genToolCfg struct {
	FunctionCallingConfig struct {
		Mode                 string   `json:"mode"`
		AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
	} `json:"functionCallingConfig"`
}

type genResponse struct {
	Candidates []struct {
		Content      genContent `json:"content"`
		FinishReason string     `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback,omitempty"`
	Error *struct {
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error,omitempty"`
}

// candidateModels mirrors timectl's _gemini_candidate_models fallback order.
func candidateModels(primary string) []string {
	models := []string{primary}
	for _, fb := range []string{"gemini-3-flash-preview", "gemini-flash-lite-latest", "gemini-flash-latest"} {
		found := false
		for _, m := range models {
			if m == fb {
				found = true
				break
			}
		}
		if !found {
			models = append(models, fb)
		}
	}
	return models
}

func (c *Client) generate(ctx context.Context, req genRequest) (*genResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, model := range candidateModels(c.model) {
		attemptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		out, err := c.generateOnce(attemptCtx, model, body)
		cancel()
		if err == nil {
			return out, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, lastErr
		}
	}
	return nil, lastErr
}

func (c *Client) generateOnce(ctx context.Context, model string, body []byte) (*genResponse, error) {
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent?key=%s",
		c.base, url.PathEscape(model), url.QueryEscape(c.apiKey))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("decider: request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var out genResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decider: HTTP %d with unparseable response", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		msg := ""
		if out.Error != nil {
			msg = out.Error.Message
		}
		return nil, fmt.Errorf("decider: HTTP %d: %s", resp.StatusCode, msg)
	}
	if out.Error != nil {
		return nil, fmt.Errorf("decider: %s: %s", out.Error.Status, out.Error.Message)
	}
	return &out, nil
}

// Decide asks the backend model for one structured decision. The
// action tools are the caller's declarations; the decider adds
// answer_question and no_action and forces mode=ANY over all of
// them, so the model cannot silently skip deciding.
func (c *Client) Decide(ctx context.Context, systemPrompt string, history []Message, userText string, actionTools []gemini.FunctionDeclaration) (Decision, error) {
	decls := make([]gemini.FunctionDeclaration, 0, len(actionTools)+len(pseudoTools))
	decls = append(decls, actionTools...)
	decls = append(decls, pseudoTools...)
	names := make([]string, 0, len(decls))
	for _, d := range decls {
		names = append(names, d.Name)
	}

	contents := make([]genContent, 0, len(history)+1)
	for _, m := range history {
		role := m.Role
		if role != "user" && role != "model" {
			continue
		}
		contents = append(contents, genContent{Role: role, Parts: []genPart{{Text: m.Text}}})
	}
	contents = append(contents, genContent{Role: "user", Parts: []genPart{{Text: userText}}})

	var toolCfg genToolCfg
	toolCfg.FunctionCallingConfig.Mode = "ANY"
	toolCfg.FunctionCallingConfig.AllowedFunctionNames = names

	req := genRequest{
		Contents:   contents,
		Tools:      []genTool{{FunctionDeclarations: decls}},
		ToolConfig: &toolCfg,
	}
	if strings.TrimSpace(systemPrompt) != "" {
		req.SystemInstruction = &genContent{Parts: []genPart{{Text: systemPrompt}}}
	}

	resp, err := c.generate(ctx, req)
	if err != nil {
		return Decision{}, err
	}
	if len(resp.Candidates) == 0 {
		reason := ""
		if resp.PromptFeedback != nil {
			reason = resp.PromptFeedback.BlockReason
		}
		return Decision{}, fmt.Errorf("decider: no candidates (block: %s)", reason)
	}
	var text strings.Builder
	var toolCalls []ToolCall
	var pseudo *Decision
	for _, part := range resp.Candidates[0].Content.Parts {
		if part.FunctionCall != nil {
			fc := part.FunctionCall
			switch fc.Name {
			case ToolAnswerQuestion:
				if pseudo == nil {
					d := Decision{Kind: "answer"}
					d.Answer, _ = fc.Args["answer"].(string)
					d.NeedsSearch, _ = fc.Args["needs_search"].(bool)
					d.SearchQuery, _ = fc.Args["search_query"].(string)
					pseudo = &d
				}
			case ToolNoAction:
				if pseudo == nil {
					d := Decision{Kind: "no_action"}
					pseudo = &d
				}
			default:
				toolCalls = append(toolCalls, ToolCall{Name: fc.Name, Args: fc.Args})
			}
		}
		if part.Text != "" {
			text.WriteString(part.Text)
		}
	}
	if len(toolCalls) > 0 {
		return Decision{
			Kind:      "tool",
			ToolName:  toolCalls[0].Name,
			Args:      toolCalls[0].Args,
			ToolCalls: toolCalls,
		}, nil
	}
	if pseudo != nil {
		return *pseudo, nil
	}
	// mode=ANY should always yield a function call; if the model
	// answered in plain text anyway, treat the text as the answer
	// rather than failing the request.
	if t := strings.TrimSpace(text.String()); t != "" {
		return Decision{Kind: "answer", Answer: t}, nil
	}
	return Decision{}, fmt.Errorf("decider: empty response (finish: %s)", resp.Candidates[0].FinishReason)
}

// AnswerWithSearch answers a question with Google Search
// grounding and returns the answer text, phrased per the given
// system prompt (the caller asks for short, speakable answers).
func (c *Client) AnswerWithSearch(ctx context.Context, systemPrompt, query string) (string, error) {
	req := genRequest{
		Contents: []genContent{{Role: "user", Parts: []genPart{{Text: query}}}},
	}
	if strings.TrimSpace(systemPrompt) != "" {
		req.SystemInstruction = &genContent{Parts: []genPart{{Text: systemPrompt}}}
	}

	var resp *genResponse
	var err error
	if time.Now().UnixNano() >= c.searchCooldownUntil.Load() {
		searchReq := req
		searchReq.Tools = []genTool{{GoogleSearch: &struct{}{}}}
		if body, mErr := json.Marshal(searchReq); mErr == nil {
			attemptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			resp, err = c.generateOnce(attemptCtx, c.model, body)
			cancel()
			if err != nil {
				// Free-tier keys reject googleSearch grounding (HTTP 429);
				// pause search grounding attempts for 5 minutes so we don't
				// waste round-trips on every question.
				c.searchCooldownUntil.Store(time.Now().Add(5 * time.Minute).UnixNano())
				resp = nil
			}
		}
	}
	if resp == nil {
		resp, err = c.generate(ctx, req)
		if err != nil {
			return "", err
		}
	}
	if len(resp.Candidates) == 0 {
		return "", fmt.Errorf("decider: search returned no candidates")
	}
	var text strings.Builder
	for _, part := range resp.Candidates[0].Content.Parts {
		text.WriteString(part.Text)
	}
	answer := strings.TrimSpace(text.String())
	if answer == "" {
		return "", fmt.Errorf("decider: search returned an empty answer")
	}
	return answer, nil
}
