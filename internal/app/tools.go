package app

import (
	"log"
	"time"

	"xiaoya-ai/internal/gemini"
)

// Tool routing framework: the Gemini model controls the program by
// calling tools; this file is the registry and dispatcher.
//
// How it fits together:
//   - registeredTools() lists every tool as a gemini.FunctionDeclaration
//     (what the model sees in the session setup) plus a handler.
//   - connectSession passes the declarations into the session and
//     wires dispatchToolCall as the gemini client's OnToolCall.
//   - dispatchToolCall runs the handler, logs the call, records it
//     in the transcript (role "tool", shown in the admin UI), and
//     returns the response payload the client sends back to the
//     model. Unknown tools get an error payload so the model can
//     recover verbally instead of stalling.
//
// Handler contract:
//   - Handlers run on the gemini read loop: they must return
//     quickly. Long work (network calls, searches) starts a
//     goroutine and the response reports that it has begun.
//   - Side effects that must wait for the model to finish speaking
//     (like closing the session) follow the pending-flag pattern:
//     set state now, let onGeminiTurnComplete act on it, and arm a
//     failsafe timer in case the turn never completes.
//
// To add a tool: write a handler method and add one entry to
// registeredTools(). Music control, calendar/butler queries, Muse
// delegation and TV display all plug in here.

type toolHandler func(args map[string]any) (display string, result gemini.ToolResult)

type toolDef struct {
	decl gemini.FunctionDeclaration
	run  toolHandler
}

// registeredTools is the single source of truth for the tool set.
func (c *Controller) registeredTools() []toolDef {
	return []toolDef{
		{
			decl: gemini.FunctionDeclaration{
				Name:        "end_conversation",
				Description: "结束当前语音会话并回到待机状态。当用户明确表达结束对话的意图时调用，例如说「退下」「下去吧」「没事了」「你可以走了」「结束对话」。调用后你仍可以把本轮的告别说完，会话随后自动关闭。",
				Parameters: &gemini.Schema{
					Type: "OBJECT",
					Properties: map[string]*gemini.Schema{
						"farewell": {Type: "STRING", Description: "你打算说的告别语（可选，仅作记录）"},
					},
				},
			},
			run: c.toolEndConversation,
		},
	}
}

// toolDeclarations returns the declarations for the session setup,
// in registration order.
func (c *Controller) toolDeclarations() []gemini.FunctionDeclaration {
	defs := c.registeredTools()
	out := make([]gemini.FunctionDeclaration, 0, len(defs))
	for _, d := range defs {
		out = append(out, d.decl)
	}
	return out
}

// dispatchToolCall is the gemini client's OnToolCall callback.
func (c *Controller) dispatchToolCall(id, name string, args map[string]any) gemini.ToolResult {
	for _, d := range c.registeredTools() {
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
