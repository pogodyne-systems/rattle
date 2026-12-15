package llm

import (
	"context"
	"encoding/json"
	"fmt"
)

// openAI speaks the Chat Completions API (OpenAI and Ollama's /v1 endpoint).
type openAI struct{ o Options }

type oFunc struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Arguments   string          `json:"arguments,omitempty"`
}

type oToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function oFunc  `json:"function"`
}

type oMsg struct {
	Role       string      `json:"role"`
	Content    *string     `json:"content"`
	ToolCalls  []oToolCall `json:"tool_calls,omitempty"`
	ToolCallID string      `json:"tool_call_id,omitempty"`
}

type oTool struct {
	Type     string `json:"type"`
	Function oFunc  `json:"function"`
}

type oReq struct {
	Model      string  `json:"model"`
	Messages   []oMsg  `json:"messages"`
	Tools      []oTool `json:"tools,omitempty"`
	ToolChoice any     `json:"tool_choice,omitempty"`
	MaxTokens  int     `json:"max_completion_tokens,omitempty"`
}

type oResp struct {
	Choices []struct {
		Message      oMsg   `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

func strp(s string) *string { return &s }

func (c *openAI) Chat(ctx context.Context, r Request) (*Response, error) {
	req := oReq{Model: c.o.Model, MaxTokens: r.MaxTokens}
	if r.System != "" {
		req.Messages = append(req.Messages, oMsg{Role: "system", Content: strp(r.System)})
	}
	for _, m := range r.Messages {
		switch m.Role {
		case User:
			req.Messages = append(req.Messages, oMsg{Role: "user", Content: strp(m.Content)})
		case Assistant:
			om := oMsg{Role: "assistant"}
			if m.Content != "" {
				om.Content = strp(m.Content)
			}
			for _, tc := range m.ToolCalls {
				args := string(tc.Args)
				if args == "" {
					args = "{}"
				}
				om.ToolCalls = append(om.ToolCalls, oToolCall{ID: tc.ID, Type: "function", Function: oFunc{Name: tc.Name, Arguments: args}})
			}
			req.Messages = append(req.Messages, om)
		case Tool:
			for _, tr := range m.ToolResults {
				content := tr.Content
				if tr.IsError {
					content = "ERROR: " + content
				}
				req.Messages = append(req.Messages, oMsg{Role: "tool", ToolCallID: tr.CallID, Content: strp(content)})
			}
		}
	}
	for _, t := range r.Tools {
		req.Tools = append(req.Tools, oTool{Type: "function", Function: oFunc{Name: t.Name, Description: t.Description, Parameters: t.Schema}})
	}
	switch r.ToolChoice {
	case "":
	case "any":
		req.ToolChoice = "required"
	default:
		req.ToolChoice = map[string]any{"type": "function", "function": map[string]string{"name": r.ToolChoice}}
	}
	headers := map[string]string{}
	if c.o.APIKey != "" {
		headers["Authorization"] = "Bearer " + c.o.APIKey
	}
	var out oResp
	if err := postJSON(ctx, c.o.HTTP, c.o.BaseURL+"/chat/completions", headers, req, &out); err != nil {
		return nil, err
	}
	if len(out.Choices) == 0 {
		return nil, fmt.Errorf("llm: response has no choices")
	}
	ch := out.Choices[0]
	resp := &Response{StopReason: ch.FinishReason, Usage: Usage{out.Usage.PromptTokens, out.Usage.CompletionTokens}}
	resp.Message.Role = Assistant
	if ch.Message.Content != nil {
		resp.Message.Content = *ch.Message.Content
	}
	for _, tc := range ch.Message.ToolCalls {
		args := json.RawMessage(tc.Function.Arguments)
		if !json.Valid(args) {
			args = json.RawMessage(`{}`)
		}
		resp.Message.ToolCalls = append(resp.Message.ToolCalls, ToolCall{ID: tc.ID, Name: tc.Function.Name, Args: args})
	}
	return resp, nil
}
