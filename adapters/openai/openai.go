// Package openai is the model gateway adapter for any server that speaks the OpenAI chat-completions API with
// tool calling: NVIDIA's hosted models, vLLM, Ollama, OpenRouter and OpenAI itself (ADR-022, ADR-036). It
// implements agent/model.Model with the standard library only, so choosing a different provider is a change of
// base URL, model name and key, not of code.
//
// What it will not do: put a key, a request body or a reply body into an error or a log line; follow the model's
// reasoning text into an answer (a thinking model's reasoning_content is dropped); or make up a tool call.
package openai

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
	"strings"
	"sync"
	"time"

	"github.com/ayushks1ngh/npci/agent/model"
)

// Config selects the server and the model.
type Config struct {
	APIKey  string
	BaseURL string // for example https://integrate.api.nvidia.com/v1 (no trailing /chat/completions)
	Model   string
	// MaxTokens bounds one reply (default 2048). Temperature defaults to 0 so an evaluation is repeatable.
	MaxTokens   int
	Temperature *float64
	Timeout     time.Duration // per request (default 2 minutes)
	// Retries is how many times a 429 or a 5xx is tried again, with a pause (default 2).
	Retries int
	// MinInterval spaces requests at least this far apart (for a rate-limited key); zero means no pacing.
	MinInterval time.Duration
	// ExtraBody is merged into the request as is, for a provider's own switches (for example NVIDIA's
	// {"chat_template_kwargs":{"enable_thinking":false}}). It cannot replace model, messages or tools.
	ExtraBody map[string]any
	HTTP      *http.Client
}

// FromEnv reads LLM_API_KEY, LLM_BASE_URL, LLM_MODEL, LLM_MAX_TOKENS, LLM_TIMEOUT, LLM_RETRIES and LLM_EXTRA_BODY
// (a JSON object).
func FromEnv() (*Client, error) {
	cfg := Config{APIKey: os.Getenv("LLM_API_KEY"), BaseURL: os.Getenv("LLM_BASE_URL"), Model: os.Getenv("LLM_MODEL")}
	if v := os.Getenv("LLM_MAX_TOKENS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("LLM_MAX_TOKENS: %q is not a positive number", v)
		}
		cfg.MaxTokens = n
	}
	if v := os.Getenv("LLM_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("LLM_TIMEOUT: %q is not a duration", v)
		}
		cfg.Timeout = d
	}
	if v := os.Getenv("LLM_MIN_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return nil, fmt.Errorf("LLM_MIN_INTERVAL: %q is not a duration", v)
		}
		cfg.MinInterval = d
	}
	if v := os.Getenv("LLM_RETRIES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 6 {
			return nil, fmt.Errorf("LLM_RETRIES: %q is not a number from 0 to 6", v)
		}
		cfg.Retries = n
		if n == 0 {
			cfg.Retries = -1 // zero means "the default", so an explicit zero is spelled -1
		}
	}
	if v := os.Getenv("LLM_EXTRA_BODY"); v != "" {
		if err := json.Unmarshal([]byte(v), &cfg.ExtraBody); err != nil {
			return nil, errors.New("LLM_EXTRA_BODY: not a JSON object")
		}
	}
	return New(cfg)
}

// Client is a model.Model over the chat-completions API.
type Client struct {
	cfg  Config
	http *http.Client
	url  string

	paceMu sync.Mutex
	last   time.Time
}

// pace waits so that requests are at least MinInterval apart.
func (c *Client) pace(ctx context.Context) error {
	if c.cfg.MinInterval <= 0 {
		return nil
	}
	c.paceMu.Lock()
	wait := c.cfg.MinInterval - time.Since(c.last)
	if wait < 0 {
		wait = 0
	}
	c.last = time.Now().Add(wait)
	c.paceMu.Unlock()
	if wait == 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}

func New(cfg Config) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("openai: no API key")
	}
	if cfg.BaseURL == "" || cfg.Model == "" {
		return nil, errors.New("openai: a base URL and a model name are needed")
	}
	if !strings.HasPrefix(cfg.BaseURL, "https://") && !strings.HasPrefix(cfg.BaseURL, "http://localhost") && !strings.HasPrefix(cfg.BaseURL, "http://127.0.0.1") {
		return nil, errors.New("openai: the base URL must be https (http is allowed only for localhost): the key travels in every request")
	}
	if cfg.MaxTokens == 0 {
		cfg.MaxTokens = 2048
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 2 * time.Minute
	}
	if cfg.Retries == 0 {
		cfg.Retries = 2
	} else if cfg.Retries < 0 {
		cfg.Retries = 0
	}
	hc := cfg.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: cfg.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return &Client{cfg: cfg, http: hc, url: strings.TrimRight(cfg.BaseURL, "/") + "/chat/completions"}, nil
}

var _ model.Model = (*Client)(nil)

// ---- wire types

type wireMessage struct {
	Role       string         `json:"role"`
	Content    *string        `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type wireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

func str(s string) *string { return &s }

func toMessages(system string, ms []model.Message) []wireMessage {
	var out []wireMessage
	if system != "" {
		out = append(out, wireMessage{Role: "system", Content: str(system)})
	}
	for _, m := range ms {
		switch m.Role {
		case model.Assistant:
			wm := wireMessage{Role: "assistant"}
			var text []string
			for _, b := range m.Blocks {
				if b.Text != "" {
					text = append(text, b.Text)
				}
				if b.ToolUse != nil {
					tc := wireToolCall{ID: b.ToolUse.ID, Type: "function"}
					tc.Function.Name = b.ToolUse.Name
					tc.Function.Arguments = string(b.ToolUse.Args)
					if tc.Function.Arguments == "" {
						tc.Function.Arguments = "{}"
					}
					wm.ToolCalls = append(wm.ToolCalls, tc)
				}
			}
			if len(text) > 0 {
				wm.Content = str(strings.Join(text, "\n"))
			}
			out = append(out, wm)
		default: // user: text and/or the results of tool calls
			var text []string
			for _, b := range m.Blocks {
				if b.ToolResult != nil {
					c := b.ToolResult.Content
					if b.ToolResult.IsError {
						c = "ERROR: " + c
					}
					out = append(out, wireMessage{Role: "tool", ToolCallID: b.ToolResult.ID, Content: str(c)})
				} else if b.Text != "" {
					text = append(text, b.Text)
				}
			}
			if len(text) > 0 {
				out = append(out, wireMessage{Role: "user", Content: str(strings.Join(text, "\n"))})
			}
		}
	}
	return out
}

func toTools(specs []model.ToolSpec) []wireTool {
	out := make([]wireTool, 0, len(specs))
	for _, s := range specs {
		var t wireTool
		t.Type = "function"
		t.Function.Name, t.Function.Description = s.Name, s.Description
		t.Function.Parameters = s.Schema
		if len(t.Function.Parameters) == 0 {
			t.Function.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, t)
	}
	return out
}

// request builds the body: the provider's extras first, then ours, so an extra cannot replace the model, the
// messages or the tools.
func (c *Client) request(req model.Request) ([]byte, error) {
	body := map[string]any{}
	for k, v := range c.cfg.ExtraBody {
		body[k] = v
	}
	temp := 0.0
	if c.cfg.Temperature != nil {
		temp = *c.cfg.Temperature
	}
	body["model"] = c.cfg.Model
	body["messages"] = toMessages(req.System, req.Messages)
	body["max_tokens"] = c.cfg.MaxTokens
	body["temperature"] = temp
	body["stream"] = false
	if len(req.Tools) > 0 {
		body["tools"] = toTools(req.Tools)
		body["tool_choice"] = "auto"
	} else {
		delete(body, "tools")
		delete(body, "tool_choice")
	}
	return json.Marshal(body)
}

type wireReply struct {
	Choices []struct {
		Message struct {
			Content   *string        `json:"content"`
			ToolCalls []wireToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
	} `json:"usage"`
}

const maxReply = 4 << 20

// Generate asks the model for the next turn.
func (c *Client) Generate(ctx context.Context, req model.Request) (model.Reply, error) {
	body, err := c.request(req)
	if err != nil {
		return model.Reply{}, fmt.Errorf("openai: could not build the request")
	}
	var last error
	for attempt := 0; attempt <= c.cfg.Retries; attempt++ {
		if attempt > 0 {
			wait := time.Duration(attempt) * 3 * time.Second
			select {
			case <-ctx.Done():
				return model.Reply{}, ctx.Err()
			case <-time.After(wait):
			}
		}
		if err := c.pace(ctx); err != nil {
			return model.Reply{}, err
		}
		rep, retry, ra, err := c.once(ctx, body)
		if err == nil {
			return rep, nil
		}
		last = err
		if retry && ra > 0 && attempt < c.cfg.Retries {
			select { // what the provider asked for, on top of the usual pause
			case <-ctx.Done():
				return model.Reply{}, ctx.Err()
			case <-time.After(ra):
			}
		}
		if !retry {
			break
		}
	}
	return model.Reply{}, last
}

func (c *Client) once(ctx context.Context, body []byte) (rep model.Reply, retry bool, retryAfter time.Duration, err error) {
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return model.Reply{}, false, 0, errors.New("openai: bad base URL")
	}
	hr.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	hr.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(hr)
	if err != nil {
		if ctx.Err() != nil {
			return model.Reply{}, false, 0, ctx.Err()
		}
		// The transport error names the URL; say only that the request failed.
		return model.Reply{}, true, 0, errors.New("openai: the request failed (no answer from the server)")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		if n, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && n > 0 {
			retryAfter = time.Duration(min(n, 60)) * time.Second // what the provider asked for, never more than a minute
		}
		return model.Reply{}, true, retryAfter, errors.New("openai: the API answered 429 (rate limited)")
	case resp.StatusCode >= 500:
		return model.Reply{}, true, 0, fmt.Errorf("openai: the API answered %d", resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return model.Reply{}, false, 0, fmt.Errorf("openai: the API answered %d", resp.StatusCode)
	case len(raw) > maxReply:
		return model.Reply{}, false, 0, errors.New("openai: the reply was too large")
	}
	var wr wireReply
	if err := json.Unmarshal(raw, &wr); err != nil || len(wr.Choices) == 0 {
		return model.Reply{}, false, 0, errors.New("openai: the reply could not be read")
	}
	ch := wr.Choices[0]
	msg := model.Message{Role: model.Assistant}
	if ch.Message.Content != nil && strings.TrimSpace(*ch.Message.Content) != "" {
		msg.Blocks = append(msg.Blocks, model.Block{Text: *ch.Message.Content})
	}
	for _, tc := range ch.Message.ToolCalls {
		args := strings.TrimSpace(tc.Function.Arguments)
		if args == "" {
			args = "{}"
		}
		msg.Blocks = append(msg.Blocks, model.Block{ToolUse: &model.ToolUse{ID: tc.ID, Name: tc.Function.Name, Args: json.RawMessage(args)}})
	}
	rep = model.Reply{Message: msg, Usage: model.Usage{InputTokens: wr.Usage.Prompt, OutputTokens: wr.Usage.Completion}}
	switch {
	case len(ch.Message.ToolCalls) > 0:
		rep.Stop = model.StopToolUse
	case ch.FinishReason == "stop" || ch.FinishReason == "":
		rep.Stop = model.StopEnd
	case ch.FinishReason == "length":
		rep.Stop = model.StopMaxTokens
	case ch.FinishReason == "content_filter":
		rep.Stop = model.StopRefused
	default:
		return model.Reply{}, false, 0, fmt.Errorf("openai: unexpected finish reason %q", ch.FinishReason)
	}
	return rep, false, 0, nil
}
