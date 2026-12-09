package gemini

import (
	"encoding/json"
	"testing"
)

// Some models deliver function calls as parts inside the model
// turn instead of (or in addition to) the top-level toolCall
// message; the parser must surface them.
func TestFunctionCallPartParsing(t *testing.T) {
	raw := `{"serverContent":{"modelTurn":{"parts":[{"functionCall":{"id":"x1","name":"end_conversation","args":{"farewell":"回见"}}}]}}}`
	var msg ServerMessage
	if err := json.Unmarshal([]byte(raw), &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg.ServerContent == nil || msg.ServerContent.ModelTurn == nil {
		t.Fatal("serverContent/modelTurn not parsed")
	}
	parts := msg.ServerContent.ModelTurn.Parts
	if len(parts) != 1 || parts[0].FunctionCall == nil {
		t.Fatalf("functionCall part not parsed: %+v", parts)
	}
	fc := parts[0].FunctionCall
	if fc.ID != "x1" || fc.Name != "end_conversation" || fc.Args["farewell"] != "回见" {
		t.Fatalf("unexpected function call: %+v", fc)
	}
}

// The same call arriving on both delivery paths must execute once.
func TestAnswerFunctionCallsDedupes(t *testing.T) {
	var got []string
	s := &Session{
		answeredCalls: make(map[string]bool),
		cb: Callbacks{OnToolCall: func(id, name string, args map[string]any) ToolResult {
			got = append(got, id+":"+name)
			return ToolResult{Response: map[string]any{"result": "ok"}}
		}},
	}
	s.answerFunctionCalls([]FunctionCall{{ID: "a", Name: "end_conversation"}})
	s.answerFunctionCalls([]FunctionCall{{ID: "a", Name: "end_conversation"}})
	s.answerFunctionCalls([]FunctionCall{{ID: "b", Name: "end_conversation"}})
	if len(got) != 2 || got[0] != "a:end_conversation" || got[1] != "b:end_conversation" {
		t.Fatalf("expected calls a and b exactly once each, got %v", got)
	}
}

// A call with no registered callback still gets an error response
// payload path (no panic, no stall) — covered implicitly above by
// the nil-response rule; here the callback itself is absent.
func TestAnswerFunctionCallsWithoutCallback(t *testing.T) {
	s := &Session{answeredCalls: make(map[string]bool)}
	s.answerFunctionCalls([]FunctionCall{{ID: "a", Name: "whatever"}})
	if !s.answeredCalls["a"] {
		t.Fatal("call should be marked answered even without a callback")
	}
}
