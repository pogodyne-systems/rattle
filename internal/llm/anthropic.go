package llm

import (
	"context"
	"encoding/json"
)

type anthropic struct{ o Options }

type aBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

type aMsg struct {
	Role    string   `json:"role"`
	Content []aBlock `json:"content"`
}

type aTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type aReq struct {
	Model      string         `json:"model"`
	MaxTokens  int            `json:"max_tokens"`
	System     string         `json:"system,omitempty"`
	Messages   []aMsg         `json:"messages"`
	Tools      []aTool        `json:"tools,omitempty"`
	ToolChoice map[string]any `json:"tool_choice,omitempty"`
}

type aResp struct {
	Content    []aBlock `json:"content"`
	StopReason string   `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

func (c *anthropic) Chat(ctx context.Context, r Request) (*Response, error) {
	req := aReq{Model: c.o.Model, MaxTokens: r.MaxTokens, System: r.System}
	if req.MaxTokens == 0 {
		req.MaxTokens = 4096
	}
	for _, m := range r.Messages {
		switch m.Role {
		case User:
			req.Messages = append(req.Messages, aMsg{Role: "user", Content: []aBlock{{Type: "text", Text: m.Content}}})
		case Assistant:
			var blocks []aBlock
			if m.Content != "" {
				blocks = append(blocks, aBlock{Type: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				in := tc.Args
				if len(in) == 0 {
					in = json.RawMessage(`{}`)
				}
				blocks = append(blocks, aBlock{Type: "tool_use", ID: tc.ID, Name: tc.Name, Input: in})
			}
			req.Messages = append(req.Messages, aMsg{Role: "assistant", Content: blocks})
		case Tool:
			var blocks []aBlock
			for _, tr := range m.ToolResults {
				blocks = append(blocks, aBlock{Type: "tool_result", ToolUseID: tr.CallID, Content: tr.Content, IsError: tr.IsError})
			}
			req.Messages = append(req.Messages, aMsg{Role: "user", Content: blocks})
		}
	}
	for _, t := range r.Tools {
		req.Tools = append(req.Tools, aTool{Name: t.Name, Description: t.Description, InputSchema: t.Schema})
	}
	switch r.ToolChoice {
	case "":
	case "any":
		req.ToolChoice = map[string]any{"type": "any"}
	default:
		req.ToolChoice = map[string]any{"type": "tool", "name": r.ToolChoice}
	}
	var out aResp
	err := postJSON(ctx, c.o.HTTP, c.o.BaseURL+"/v1/messages", map[string]string{
		"x-api-key":         c.o.APIKey,
		"anthropic-version": "2023-06-01",
	}, req, &out)
	if err != nil {
		return nil, err
	}
	resp := &Response{StopReason: out.StopReason, Usage: Usage{out.Usage.InputTokens, out.Usage.OutputTokens}}
	resp.Message.Role = Assistant
	for _, b := range out.Content {
		switch b.Type {
		case "text":
			resp.Message.Content += b.Text
		case "tool_use":
			resp.Message.ToolCalls = append(resp.Message.ToolCalls, ToolCall{ID: b.ID, Name: b.Name, Args: b.Input})
		}
	}
	return resp, nil
}
