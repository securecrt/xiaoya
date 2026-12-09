package app

import (
	"log"
	"time"

	"xiaoya-ai/internal/gemini"
)

// Tool routing framework, in the hybrid architecture:
//
//   - actionTools() is the registry of things the program can DO
//     (end the conversation, control music, query the calendar…).
//     Each entry is a gemini.FunctionDeclaration plus a handler.
//   - What the Live (voice) model sees depends on the agent mode
//     (liveTools()):
//     "delegate" — the Live model sees exactly one tool,
//     delegate_to_agent, and a backend model (internal/decider)
//     makes every tool decision over actionTools();
//     "direct" — the Live model sees actionTools() itself.
//   - connectSession passes liveTools()' declarations into the
//     session and wires dispatchToolCall as the gemini client's
//     OnToolCall. dispatchToolCall runs the handler, logs the
//     call, records it in the transcript (role "tool", shown in
//     the admin UI), and returns the result payload the client
//     sends back to the model. Unknown tools get an error payload
//     so the model can recover verbally instead of stalling.
//
// Handler contract:
//   - Handlers run on the gemini read loop. They should return
//     quickly; the one sanctioned exception is the delegate
//     handler, whose backend round trip is the product's core
//     path and is hard-capped by a context timeout.
//   - Side effects that must wait for the model to finish speaking
//     (like closing the session) follow the pending-flag pattern:
//     set state now, let onGeminiTurnComplete act on it, and arm a
//     failsafe timer in case the turn never completes.
//
// To add a tool: write a handler method and add one entry to
// actionTools(). Music control, calendar/butler queries, Muse
// delegation and TV display all plug in here — in delegate mode
// they become available to the backend decider automatically.

type toolHandler func(args map[string]any) (display string, result gemini.ToolResult)

type toolDef struct {
	decl gemini.FunctionDeclaration
	run  toolHandler
}

// actionTools is the single source of truth for the action-tool
// set — the tools the backend decider chooses from (and, in
// direct mode, the tools the Live model itself sees).
//
// Declaration-writing standard (every tool, no exceptions): the
// deciding model can only act on what the declaration says, so
// each declaration must state four things explicitly —
//  1. what the tool does and its observable effect;
//  2. WHEN to call it, with concrete example utterances;
//  3. when NOT to call it (mere mentions, quotes, negations);
//  4. how to call it (what else happens in the same turn).
//
// Vague descriptions are the root cause of missed and false tool
// calls; precision here is the framework's accuracy layer.
func (c *Controller) actionTools() []toolDef {
	return []toolDef{
		{
			decl: gemini.FunctionDeclaration{
				Name: "end_conversation",
				Description: "结束当前语音对话，让音箱回到待机状态（停止聆听、不再回复）。这是你执行「结束对话」的唯一手段：只口头答应而不调用本工具，对话不会结束。\n" +
					"【何时必须调用】当用户表达了结束本次对话的意图时必须调用，例如用户说：「退下」「退下去」「下去吧」「没事了」「你可以走了」「结束对话」「不聊了」「就这样吧」「先到这里」「再见」——只要结合上下文，用户是在向你告别或让你离开。\n" +
					"【何时不要调用】用户只是在谈话内容中提到这些词（讲故事、引用别人的话、讨论词语本身）、在向你提问、或明确表示不要结束（如「不要退下」）时，不要调用；用户只是停顿、思考或还没说完时，也不要调用。\n" +
					"【调用方式】调用本工具的同一回合内，先用一句话简短告别（例如「好的，再见」）。告别与调用必须同时发生，只说告别而不调用是错误的。调用后不要再提问，不要开启新话题。",
				Parameters: &gemini.Schema{
					Type: "OBJECT",
					Properties: map[string]*gemini.Schema{
						"farewell": {Type: "STRING", Description: "你本回合要说的告别语原文（例如「好的，再见」），仅作记录；会话在你说完这句告别后自动关闭"},
					},
				},
			},
			run: c.toolEndConversation,
		},
	}
}

// liveTools returns the tools declared to the Live voice model,
// per the configured agent mode.
func (c *Controller) liveTools() []toolDef {
	if c.cfgMgr.Get().Gemini.AgentMode == "direct" {
		return c.actionTools()
	}
	return []toolDef{{decl: delegateDeclaration, run: c.toolDelegate}}
}

// toolDeclarations returns the Live session's declarations, in
// registration order.
func (c *Controller) toolDeclarations() []gemini.FunctionDeclaration {
	defs := c.liveTools()
	out := make([]gemini.FunctionDeclaration, 0, len(defs))
	for _, d := range defs {
		out = append(out, d.decl)
	}
	return out
}

// actionDeclarations returns the action tools' declarations for
// the backend decider.
func (c *Controller) actionDeclarations() []gemini.FunctionDeclaration {
	defs := c.actionTools()
	out := make([]gemini.FunctionDeclaration, 0, len(defs))
	for _, d := range defs {
		out = append(out, d.decl)
	}
	return out
}

// dispatchToolCall is the gemini client's OnToolCall callback.
func (c *Controller) dispatchToolCall(id, name string, args map[string]any) gemini.ToolResult {
	for _, d := range c.liveTools() {
		if d.decl.Name == name {
			display, res := d.run(args)
			log.Printf("tool call: %s args=%v -> %s", name, args, display)
			c.appendToolTranscript(display)
			return res
		}
	}
	log.Printf("tool call: unknown tool %q args=%v", name, args)
	c.appendToolTranscript("未知工具：" + name)
	return gemini.ToolResult{Response: map[string]any{"error": "unknown tool: " + name}}
}

// toolEndConversation implements the "退下" tool: the user dismisses
// the assistant and the session ends itself instead of idling out
// after two minutes. The actual close waits for the model's current
// turn to complete so its farewell is fully spoken
// (onGeminiTurnComplete); a failsafe closes the session anyway if
// the turn never completes. The result is scheduled SILENT: the
// farewell precedes the call in the same turn, and the model must
// not generate a post-tool reply (on native-audio models that
// extra audio generation is also what trips the server's
// CONTENT_TYPE_AUDIO close-1007 quirk).
func (c *Controller) toolEndConversation(args map[string]any) (string, gemini.ToolResult) {
	c.requestSessionEnd()
	return "end_conversation · 结束会话", gemini.ToolResult{
		Response:   map[string]any{"result": "会话已结束。"},
		Scheduling: "SILENT",
	}
}

// requestSessionEnd arms the end-of-session close for the
// end_conversation tool: the session closes when the current
// turn completes, or after the failsafe delay. Returns true when
// this call newly armed the close (a session exists and no close
// was already pending).
func (c *Controller) requestSessionEnd() bool {
	c.mu.Lock()
	sess := c.session
	already := c.endSessionPending
	if sess != nil {
		c.endSessionPending = true
	}
	c.mu.Unlock()
	if sess == nil || already {
		return false
	}
	go c.endSessionFailsafe(sess)
	return true
}

// endSessionFailsafe closes the session if the farewell turn does
// not complete promptly. It only ever closes the exact session the
// tool was called in.
func (c *Controller) endSessionFailsafe(sess *gemini.Session) {
	time.Sleep(8 * time.Second)
	c.mu.Lock()
	cur := c.session
	pending := c.endSessionPending
	c.mu.Unlock()
	if pending && sess != nil && cur == sess {
		log.Printf("tool end_conversation: failsafe closing session")
		c.StopConversation()
	}
}
