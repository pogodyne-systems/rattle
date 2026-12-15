package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAnthropicMapping(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "k" {
			t.Errorf("bad request %s %v", r.URL.Path, r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &got)
		io.WriteString(w, `{"content":[{"type":"text","text":"hi"},{"type":"tool_use","id":"t1","name":"done","input":{"summary":"x"}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`)
	}))
	defer srv.Close()
	c, _ := New(Options{Provider: "anthropic", Model: "m", BaseURL: srv.URL, APIKey: "k"})
	resp, err := c.Chat(context.Background(), Request{System: "s", ToolChoice: "plan",
		Messages: []Message{{Role: User, Content: "go"}, {Role: Assistant, ToolCalls: []ToolCall{{ID: "a", Name: "x", Args: json.RawMessage(`{}`)}}},
			{Role: Tool, ToolResults: []ToolResult{{CallID: "a", Content: "ok"}}}},
		Tools: []ToolDef{{Name: "done", Schema: json.RawMessage(`{"type":"object"}`)}}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "hi" || len(resp.Message.ToolCalls) != 1 || resp.Usage.Total() != 15 {
		t.Fatalf("resp = %+v", resp)
	}
	msgs := got["messages"].([]any)
	if len(msgs) != 3 || !strings.Contains(mustJSON(msgs[2]), "tool_result") {
		t.Fatalf("messages = %s", mustJSON(msgs))
	}
	if mustJSON(got["tool_choice"]) != `{"name":"plan","type":"tool"}` {
		t.Fatalf("tool_choice = %s", mustJSON(got["tool_choice"]))
	}
}

func TestOpenAIMapping(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &got)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"done","arguments":"{\"summary\":\"x\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4}}`)
	}))
	defer srv.Close()
	c, _ := New(Options{Provider: "ollama", Model: "m", BaseURL: srv.URL})
	resp, err := c.Chat(context.Background(), Request{System: "s", Messages: []Message{{Role: User, Content: "go"},
		{Role: Tool, ToolResults: []ToolResult{{CallID: "a", Content: "1"}, {CallID: "b", Content: "2"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.ToolCalls[0].Name != "done" || resp.Usage.Total() != 7 {
		t.Fatalf("resp = %+v", resp)
	}
	if n := len(got["messages"].([]any)); n != 4 { // system + user + 2 tool
		t.Fatalf("want 4 messages, got %d", n)
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
