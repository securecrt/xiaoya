package decider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"xiaoya-ai/internal/gemini"
)

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c, err := New("TESTKEY", "gemini-flash-latest", srv.URL, "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func respondJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

func TestDecideToolCall(t *testing.T) {
	var gotReq map[string]any
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/v1beta/models/gemini-flash-latest:generateContent") {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		respondJSON(w, `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"end_conversation","args":{"farewell":"回见"}}}]},"finishReason":"STOP"}]}`)
	})
	d, err := c.Decide(context.Background(), "sys",
		[]Message{{Role: "user", Text: "讲个笑话"}, {Role: "model", Text: "哈哈"}},
		"退下",
		[]gemini.FunctionDeclaration{{Name: "end_conversation", Description: "结束会话"}},
	)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if d.Kind != "tool" || d.ToolName != "end_conversation" || d.Args["farewell"] != "回见" {
		t.Fatalf("unexpected decision: %+v", d)
	}
	// The request must force a structured decision (mode ANY).
	cfg := gotReq["toolConfig"].(map[string]any)["functionCallingConfig"].(map[string]any)
	if cfg["mode"] != "ANY" {
		t.Fatalf("expected toolConfig mode ANY, got %v", cfg["mode"])
	}
	names := cfg["allowedFunctionNames"].([]any)
	if len(names) != 3 { // end_conversation + answer_question + no_action
		t.Fatalf("expected 3 allowed functions, got %v", names)
	}
}

func TestDecideAnswerAndNoAction(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"answer_question","args":{"needs_search":true,"search_query":"福尔松 明天天气"}}}]}}]}`)
	})
	d, err := c.Decide(context.Background(), "", nil, "明天天气怎么样", nil)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if d.Kind != "answer" || !d.NeedsSearch || d.SearchQuery != "福尔松 明天天气" {
		t.Fatalf("unexpected decision: %+v", d)
	}

	c2 := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"no_action","args":{}}}]}}]}`)
	})
	d2, err := c2.Decide(context.Background(), "", nil, "我今天好开心", nil)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if d2.Kind != "no_action" {
		t.Fatalf("unexpected decision: %+v", d2)
	}
}

func TestAnswerWithSearch(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		tools := req["tools"].([]any)
		if _, ok := tools[0].(map[string]any)["googleSearch"]; !ok {
			t.Errorf("search tool missing: %v", tools)
		}
		respondJSON(w, `{"candidates":[{"content":{"parts":[{"text":"明天晴天，最高 58 华氏度。"}]}}]}`)
	})
	res, err := c.AnswerWithSearch(context.Background(), "sys", "福尔松明天天气")
	if err != nil {
		t.Fatalf("AnswerWithSearch: %v", err)
	}
	if res.Answer != "明天晴天，最高 58 华氏度。" || !res.Grounded {
		t.Fatalf("unexpected answer: %+v", res)
	}
}

func TestAnswerWithSearchDegradesExplicitlyOnCircuitOpen(t *testing.T) {
	calls := 0
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if _, hasTools := req["tools"]; hasTools {
			w.WriteHeader(http.StatusTooManyRequests)
			respondJSON(w, `{"error":{"message":"quota exceeded","status":"RESOURCE_EXHAUSTED"}}`)
			return
		}
		respondJSON(w, `{"candidates":[{"content":{"parts":[{"text":"一般常识回答"}]}}]}`)
	})
	res, err := c.AnswerWithSearch(context.Background(), "sys", "今天新闻")
	if err != nil {
		t.Fatalf("AnswerWithSearch: %v", err)
	}
	if res.Grounded || res.Answer != "一般常识回答" {
		t.Fatalf("expected ungrounded fallback, got %+v", res)
	}
	// Second call while circuit is open must skip the failing grounded attempt.
	callsBefore := calls
	res2, err := c.AnswerWithSearch(context.Background(), "sys", "今天新闻2")
	if err != nil {
		t.Fatalf("AnswerWithSearch 2: %v", err)
	}
	if res2.Grounded || calls != callsBefore+1 {
		t.Fatalf("expected circuit breaker to skip grounded attempt: res=%+v callsDelta=%d", res2, calls-callsBefore)
	}
}

func TestDecideHTTPError(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		respondJSON(w, `{"error":{"message":"model not found","status":"INVALID_ARGUMENT"}}`)
	})
	if _, err := c.Decide(context.Background(), "", nil, "退下", nil); err == nil || !strings.Contains(err.Error(), "model not found") {
		t.Fatalf("expected model error, got %v", err)
	}
}

func TestDecideParallelToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[` +
			`{"functionCall":{"name":"control_music","args":{"action":"play","query":"轻音乐"}}},` +
			`{"functionCall":{"name":"manage_task","args":{"action":"create","action_type":"stop_music","delay_seconds":300}}}` +
			`]}}]}`))
	}))
	defer srv.Close()

	c, err := New("k", "m", srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	dec, err := c.Decide(context.Background(), "sys", nil, "放一首轻音乐，5分钟后关掉", []gemini.FunctionDeclaration{
		{Name: "control_music"},
		{Name: "manage_task"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if dec.Kind != "tool" || len(dec.ToolCalls) != 2 {
		t.Fatalf("expected 2 parallel tool calls, got %+v", dec)
	}
	if dec.ToolCalls[0].Name != "control_music" || dec.ToolCalls[1].Name != "manage_task" {
		t.Fatalf("unexpected tool order: %+v", dec.ToolCalls)
	}
}
