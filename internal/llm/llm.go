// Package llm is a thin tool-calling client over net/http for Anthropic,
// OpenAI and Ollama (via its OpenAI-compatible endpoint).
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"time"
)

// Role of a message.
type Role string

const (
	User      Role = "user"
	Assistant Role = "assistant"
	Tool      Role = "tool" // carries ToolResults
)

// ToolCall is a model request to run a tool.
type ToolCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// ToolResult answers a ToolCall.
type ToolResult struct {
	CallID  string `json:"call_id"`
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitempty"`
}

// Message is one conversation turn.
type Message struct {
	Role        Role         `json:"role"`
	Content     string       `json:"content,omitempty"`
	ToolCalls   []ToolCall   `json:"tool_calls,omitempty"`
	ToolResults []ToolResult `json:"tool_results,omitempty"`
}

// ToolDef describes a callable tool; Schema is a JSON Schema object.
type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
}

// Request is a chat request.
type Request struct {
	System     string
	Messages   []Message
	Tools      []ToolDef
	ToolChoice string // "" auto, "any" must call a tool, or a tool name to force it
	MaxTokens  int
}

// Usage is token accounting for one call.
type Usage struct {
	InputTokens  int
	OutputTokens int
}

// Total tokens.
func (u Usage) Total() int { return u.InputTokens + u.OutputTokens }

// Response is the model's reply.
type Response struct {
	Message    Message
	Usage      Usage
	StopReason string
}

// Client is any tool-calling backend.
type Client interface {
	Chat(ctx context.Context, req Request) (*Response, error)
}

// Options configures a network client.
type Options struct {
	Provider string // anthropic | openai | ollama
	Model    string
	BaseURL  string
	APIKey   string
	HTTP     *http.Client
}

// New builds a client for the provider.
func New(o Options) (Client, error) {
	if o.Model == "" {
		return nil, errors.New("llm: model is required")
	}
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: 5 * time.Minute}
	}
	switch o.Provider {
	case "anthropic":
		if o.BaseURL == "" {
			o.BaseURL = "https://api.anthropic.com"
		}
		if o.APIKey == "" {
			return nil, errors.New("llm: anthropic API key is empty")
		}
		return &anthropic{o}, nil
	case "openai":
		if o.BaseURL == "" {
			o.BaseURL = "https://api.openai.com/v1"
		}
		if o.APIKey == "" {
			return nil, errors.New("llm: openai API key is empty")
		}
		return &openAI{o}, nil
	case "ollama":
		if o.BaseURL == "" {
			o.BaseURL = "http://localhost:11434/v1"
		}
		return &openAI{o}, nil
	}
	return nil, fmt.Errorf("llm: unknown provider %q", o.Provider)
}

// FromEnv reads the API key from the named environment variable.
func FromEnv(provider, model, baseURL, keyEnv string) (Client, error) {
	key := ""
	if keyEnv != "" {
		key = os.Getenv(keyEnv)
	}
	return New(Options{Provider: provider, Model: model, BaseURL: baseURL, APIKey: key})
}

// postJSON posts with retry on 429/5xx.
func postJSON(ctx context.Context, hc *http.Client, url string, headers map[string]string, body any, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			wait := time.Duration(1<<attempt) * time.Second
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := hc.Do(req)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(res.Body, 32<<20))
		res.Body.Close()
		if res.StatusCode == 429 || res.StatusCode >= 500 {
			lastErr = fmt.Errorf("llm: %s: %s", res.Status, truncate(b, 500))
			if ra, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && ra > 0 && ra < 60 {
				time.Sleep(time.Duration(ra) * time.Second)
			}
			continue
		}
		if res.StatusCode >= 300 {
			return fmt.Errorf("llm: %s: %s", res.Status, truncate(b, 1000))
		}
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("llm: decode response: %w", err)
		}
		return nil
	}
	return lastErr
}

func truncate(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n]) + "..."
	}
	return string(b)
}

// ---- fake ----

// Fake is a scripted client for tests. Script is called once per Chat.
type Fake struct {
	Script func(n int, req Request) (*Response, error)
	calls  atomic.Int64
}

// Chat implements Client.
func (f *Fake) Chat(_ context.Context, req Request) (*Response, error) {
	n := int(f.calls.Add(1)) - 1
	return f.Script(n, req)
}

// Calls is how many times Chat ran.
func (f *Fake) Calls() int { return int(f.calls.Load()) }

// Counting wraps a client and counts calls.
type Counting struct {
	Inner Client
	n     atomic.Int64
}

// Chat implements Client.
func (c *Counting) Chat(ctx context.Context, req Request) (*Response, error) {
	c.n.Add(1)
	return c.Inner.Chat(ctx, req)
}

// Calls is how many times Chat ran.
func (c *Counting) Calls() int { return int(c.n.Load()) }
