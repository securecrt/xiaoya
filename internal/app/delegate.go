package app

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"xiaoya-ai/internal/decider"
	"xiaoya-ai/internal/gemini"
)

// Hybrid decision architecture: the Live voice model is the mouth
// and ears — it chats, and when the user wants something DONE or
// looked up, it calls its single tool, delegate_to_agent. The
// actual decision — which action tool, with what arguments, or
// whether a web search is needed — is made by a stronger backend
// text model (internal/decider) that sees the user's own words,
// the recent conversation, and the action-tool registry, and must
// answer with one structured decision (the decider call forces
// function-calling mode ANY). The program then executes the
// decision deterministically and hands the outcome back to the
// Live model to speak.
//
// Why: native-audio Live models are comparatively weak and flaky
// at tool calling (missed calls, and a server-side close-1007
// quirk around post-tool audio generation), and the Live model
// with Google Search enabled is a weaker model still. Moving the
// decision to a text model makes tool use accurate, observable
// (every decision is logged and shown in the transcript), and
// testable offline against recorded utterances.

// delegateDeclaration is the only tool the Live model sees in
// delegate mode. Written to the four-part declaration standard
// (see actionTools).
var delegateDeclaration = gemini.FunctionDeclaration{
	Name: "delegate_to_agent",
	Description: "把用户的需求转交给后台处理。你自己不执行任何实际动作，也没有实时信息；凡是需要「做事」或「查证」的需求都必须通过本工具转交。\n" +
		"① 用户要求执行某个动作：结束对话、播放/暂停/控制音乐、设置提醒、查询日历等任何需要实际执行的需求；② 用户提出需要实时信息、或你凭自身知识无法可靠回答的问题：天气、新闻、价格、营业时间、赛况、汇率等；③ 任何答案是一个需要计算的数字的问题：单位换算（盎司、液盎司、华氏度、psi、平方英尺等）、货币金额换算等——这类数字极易记错或算错，永远不要自己报，必须转交。把用户的需求完整、原意不变地写进 request 参数（带上地点、对象、时间等必要上下文）。\n" +
		"纯闲聊、情感交流、讲笑话、以及你凭常识能可靠答好的问题，不要调用。注意：答案是一个具体数字的问题不算常识问题，按 ②③ 转交。\n" +
		"问题类需求：不要先自行回答，调用后以后台返回的结果为准作答，不要增删或编造结果中没有的信息。结束对话类需求：先用一句话简短告别，同时调用本工具。不要向用户提及工具或后台的存在。",
	Parameters: &gemini.Schema{
		Type: "OBJECT",
		Properties: map[string]*gemini.Schema{
			"request": {Type: "STRING", Description: "用户的需求：一句话完整转述，保留地点、对象、时间等关键信息"},
		},
		Required: []string{"request"},
	},
}

// agentDeciderPrompt instructs the backend decision model. The
// last rule is the heart of the design: decisions follow the
// user's intent, never the mere presence of a word.
const agentDeciderPrompt = "你是智能音箱的后台执行大脑。音箱本体只负责语音对话；凡是需要实际执行或查证的需求都转交给你决定。你必须通过函数调用作出结构化决定：\n" +
	"1. 用户要求执行某个动作、且工具列表里有对应工具时，调用该工具并准确填写参数；如果用户一句话里包含多个独立的动作需求，可以在同一轮并行调用多个动作工具，不要遗漏；\n" +
	"2. 用户在提问题时调用 answer_question：凭常识能可靠回答的，把简短答案写进 answer；涉及实时信息（天气、新闻、价格、营业时间、赛况等）或你不确定的事实，把 needs_search 设为 true 并在 search_query 里写清要查的内容；\n" +
	"3. 纯闲聊、情感交流、讲笑话、或不需要任何动作与外部信息时，调用 no_action。\n" +
	"判断依据是用户的真实意图，而不是话里是否出现某个词：用户在讲故事、引用别人的话或讨论词语本身时提到某个动作，并不等于要求执行。只有当用户确实在要求做这件事时，才调用动作工具。"

// agentSearchPrompt shapes grounded answers for voice playback.
const agentSearchPrompt = "你是语音音箱的后台查询助手。根据搜索结果用中文简短回答，两三句话，口语化、适合直接朗读；只说结论和关键信息，不列举来源，不用列表和符号。"

func (c *Controller) newDecider() (*decider.Client, error) {
	c.clientsMu.Lock()
	defer c.clientsMu.Unlock()
	if c.deciderClient != nil {
		return c.deciderClient, nil
	}
	cfg := c.cfgMgr.Get().Gemini
	opts := decider.Options{
		FallbackModels: cfg.AgentFallbackModels,
		SearchCooldown: time.Duration(cfg.SearchCooldownSec) * time.Second,
	}
	cl, err := decider.NewWithOptions(cfg.APIKey, cfg.AgentModel, cfg.APIBaseURL, cfg.ProxyURL, opts)
	if err != nil {
		return nil, err
	}
	c.deciderClient = cl
	return cl, nil
}

// deciderHistory returns the last few conversation turns as
// decider context.
func (c *Controller) deciderHistory() []decider.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	var msgs []decider.Message
	for _, t := range c.transcripts {
		if t.Role == "user" || t.Role == "model" {
			msgs = append(msgs, decider.Message{Role: t.Role, Text: t.Text})
		}
	}
	if len(msgs) > 6 {
		msgs = msgs[len(msgs)-6:]
	}
	return msgs
}

func (c *Controller) lastUserTranscript() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.transcripts) - 1; i >= 0; i-- {
		if c.transcripts[i].Role == "user" {
			return c.transcripts[i].Text
		}
	}
	return ""
}

// toolDelegate is the Live model's single tool in delegate mode:
// it forwards the request to the backend decider and executes
// its decision. Unlike other handlers it may block for the
// backend round trip (hard-capped by the context timeout) —
// that wait is the product's core path, and the Live model is
// itself waiting for this result before it can continue.
func (c *Controller) toolDelegate(args map[string]any) (string, gemini.ToolResult) {
	request, _ := args["request"].(string)
	request = strings.TrimSpace(request)
	if request == "" {
		return "delegate_to_agent · 缺少 request 参数", gemini.ToolResult{Response: map[string]any{
			"error": "request 参数为空，未能转交后台；请向用户确认他想做什么。",
		}}
	}

	// Ground truth first: the decider judges the user's own
	// words; the Live model's paraphrase rides along as context.
	userText := request
	if orig := c.lastUserTranscript(); orig != "" && orig != request {
		userText = fmt.Sprintf("用户原话：「%s」\n音箱转述的需求：「%s」", orig, request)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	return c.decideAndExecute(ctx, userText, request)
}

// decideAndExecute runs the backend decider on an instruction and
// executes its decision, returning the display string and tool
// result the Live relay would receive. Two callers share it: the
// delegate_to_agent tool (voice path) and scheduled agent tasks.
// A written task instruction must never depend on the voice model
// relaying it — in a task session the model often never acts on
// the injected text at all, and the instruction silently dies.
// The decider is forced to answer with a tool call, an answer, or
// an explicit no_action, so execution here is deterministic: the
// action happens, or the failure is reported — never dropped.
func (c *Controller) decideAndExecute(ctx context.Context, userText, searchFallback string) (string, gemini.ToolResult) {
	client, err := c.newDecider()
	if err != nil {
		log.Printf("delegate: build decider: %v", err)
		return "delegate_to_agent · 后台不可用", gemini.ToolResult{Response: map[string]any{
			"error": "后台暂时不可用，请向用户致歉并建议稍后再试。",
		}}
	}

	googleSearch := c.cfgMgr.Get().Gemini.GoogleSearch
	now := time.Now()
	_, offsetSec := now.Zone()
	prompt := fmt.Sprintf("%s\n当前设备本地时间：%s（%s，UTC%+d）。",
		agentDeciderPrompt,
		now.Format("2006-01-02 15:04:05 Monday"),
		now.Location().String(),
		offsetSec/3600,
	)
	if !googleSearch {
		prompt += "\n当前未启用 Google 内置搜索：请不要将 needs_search 设为 true；查天气请调用 get_weather，需要联网查实时信息、新闻或网页资料请调用 web_search，其余一般常识问答直接把简短、口语化、适合朗读的答案写进 answer。"
	}
	if c.musicClient.Configured() {
		if names := c.musicModeNames(ctx); len(names) > 0 {
			prompt += "\n当前汽水音乐可用的听歌模式：" + strings.Join(names, "、") + "。用户陈述的活动或场景若与其中某个模式对应，必须用 control_music 的 play_mode 选该模式，不要把场景词当作 query 搜索。"
		}
	}
	dec, err := client.Decide(ctx, prompt, c.deciderHistory(), userText, c.actionDeclarations())
	if err != nil {
		log.Printf("delegate: decide failed: %v", err)
		return "delegate_to_agent · 后台决策失败", gemini.ToolResult{Response: map[string]any{
			"error": "后台决策失败，请向用户致歉并建议稍后再试。",
		}}
	}
	log.Printf("delegate: decision kind=%s tool=%s needsSearch=%v", dec.Kind, dec.ToolName, dec.NeedsSearch)

	switch dec.Kind {
	case "tool":
		calls := dec.ToolCalls
		if len(calls) == 0 && dec.ToolName != "" {
			calls = []decider.ToolCall{{Name: dec.ToolName, Args: dec.Args}}
		}
		if len(calls) == 0 {
			// A "tool" decision naming no tool executed nothing;
			// report it instead of returning an empty SILENT
			// success the model would relay as done.
			log.Printf("delegate: decider returned tool decision with no tool calls")
			return "delegate_to_agent · 后台未给出工具", gemini.ToolResult{Response: map[string]any{
				"error": "后台未能执行这个需求，请向用户致歉。",
			}}
		}
		actionMap := make(map[string]toolDef)
		for _, d := range c.actionTools() {
			actionMap[d.decl.Name] = d
		}
		if len(calls) == 1 {
			if d, ok := actionMap[calls[0].Name]; ok {
				display, res := d.run(calls[0].Args)
				return "delegate_to_agent · 后台执行 " + display, res
			}
			log.Printf("delegate: decider picked unknown tool %q", calls[0].Name)
			return "delegate_to_agent · 后台选了未知工具", gemini.ToolResult{Response: map[string]any{
				"error": "后台未能执行这个需求，请向用户致歉。",
			}}
		}
		var displays []string
		results := make([]map[string]any, 0, len(calls))
		allSilent := true
		for _, tc := range calls {
			d, ok := actionMap[tc.Name]
			if !ok {
				log.Printf("delegate: decider picked unknown tool %q", tc.Name)
				results = append(results, map[string]any{"tool": tc.Name, "error": "未知工具"})
				allSilent = false
				continue
			}
			display, res := d.run(tc.Args)
			displays = append(displays, display)
			if res.Scheduling != "SILENT" {
				allSilent = false
			}
			results = append(results, map[string]any{"tool": tc.Name, "result": res.Response})
		}
		combined := gemini.ToolResult{
			Response: map[string]any{"results": results},
		}
		if allSilent {
			combined.Scheduling = "SILENT"
		}
		return "delegate_to_agent · 后台执行 " + strings.Join(displays, " + "), combined

	case "answer":
		answer := dec.Answer
		via := "后台回答"
		grounded := true
		if shouldRunGoogleSearch(dec, googleSearch) {
			q := dec.SearchQuery
			if q == "" {
				q = searchFallback
			}
			res, err := client.AnswerWithSearch(ctx, agentSearchPrompt, q)
			if err != nil {
				log.Printf("delegate: search failed: %v", err)
				return "delegate_to_agent · 后台搜索失败", gemini.ToolResult{Response: map[string]any{
					"error": "查询失败，请向用户致歉并建议稍后再问。",
				}}
			}
			answer = res.Answer
			grounded = res.Grounded
			if grounded {
				via = "后台联网搜索回答"
			} else {
				via = "后台常识降级回答（未联网）"
			}
		}
		if strings.TrimSpace(answer) == "" {
			return "delegate_to_agent · 后台无答案", gemini.ToolResult{Response: map[string]any{
				"error": "后台没有得到答案，请向用户致歉。",
			}}
		}
		instruction := "请把 answer 的内容用自然口语告诉用户，不要增删关键信息，不要提及后台或工具。"
		if !grounded {
			instruction = "注意：实时联网搜索暂不可用，以下 answer 仅基于模型已有知识。请先简短说明当前暂时无法联网核实，再转述 answer，不要伪装成最新实时结果。"
		}
		return "delegate_to_agent · " + via, gemini.ToolResult{Response: map[string]any{
			"answer":      answer,
			"grounded":    grounded,
			"instruction": instruction,
		}}

	default: // no_action
		return "delegate_to_agent · 后台判定无需动作", gemini.ToolResult{Response: map[string]any{
			"result": "这是闲聊，不需要后台执行任何动作，请直接自然地回应用户刚才的话。",
		}}
	}
}

// shouldRunGoogleSearch centralizes the rule for invoking the backend's
// Google Search grounding pass: only when the decider requested search AND
// either Google Search is enabled or the decider left answer empty.
func shouldRunGoogleSearch(dec decider.Decision, googleSearchEnabled bool) bool {
	if !dec.NeedsSearch {
		return false
	}
	return googleSearchEnabled || strings.TrimSpace(dec.Answer) == ""
}
