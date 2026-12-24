// Package anthropic is the model gateway adapter for the Claude API (ADR-022).
// It implements agent/model.Model and is the only code that knows the vendor SDK.
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/ayushks1ngh/npci/agent/model"
)

// Config selects the model. Thinking is left at the model's default (adaptive,
// and on for the Claude 5 family); Effort is the depth control.
type Config struct {
	APIKey    string
	BaseURL   string // empty for the Claude API; set for tests
	Model     string
	Effort    string // low, medium, high, xhigh, max; empty leaves the model's default
	MaxTokens int64
	Timeout   time.Duration
}

const (
	DefaultModel  = "claude-opus-5-5"
	DefaultEffort = "medium"
)

// FromEnv reads ANTHROPIC_API_KEY, ANTHROPIC_MODEL, ANTHROPIC_EFFORT,
// ANTHROPIC_MAX_TOKENS and ANTHROPIC_BASE_URL.
func FromEnv() (*Client, error) {
	cfg := Config{APIKey: os.Getenv("ANTHROPIC_API_KEY"), BaseURL: os.Getenv("ANTHROPIC_BASE_URL"),
		Model: os.Getenv("ANTHROPIC_MODEL"), Effort: os.Getenv("ANTHROPIC_EFFORT")}
	if v := os.Getenv("ANTHROPIC_MAX_TOKENS"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("ANTHROPIC_MAX_TOKENS: %q is not a positive number", v)
		}
		cfg.MaxTokens = n
	}
	return New(cfg)
}

// Client is a model.Model backed by the Claude Messages API.
type Client struct {
	c   sdk.Client
	cfg Config
}

func New(cfg Config) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("anthropic: no API key")
	}
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}
	if cfg.Effort == "" {
		cfg.Effort = DefaultEffort
	}
	switch cfg.Effort {
	case "low", "medium", "high", "xhigh", "max":
	default:
		return nil, fmt.Errorf("anthropic: effort %q is not one of low, medium, high, xhigh, max", cfg.Effort)
	}
	if cfg.MaxTokens == 0 {
		cfg.MaxTokens = 4096
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 2 * time.Minute
	}
	opts := []option.RequestOption{option.WithAPIKey(cfg.APIKey), option.WithHTTPClient(&http.Client{Timeout: cfg.Timeout})}
	if cfg.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	}
	return &Client{c: sdk.NewClient(opts...), cfg: cfg}, nil
}

var _ model.Model = (*Client)(nil)

func (c *Client) Generate(ctx context.Context, req model.Request) (model.Reply, error) {
	tools, err := toTools(req.Tools)
	if err != nil {
		return model.Reply{}, err
	}
	params := sdk.MessageNewParams{
		Model:        sdk.Model(c.cfg.Model),
		MaxTokens:    c.cfg.MaxTokens,
		Messages:     toMessages(req.Messages),
		Tools:        tools,
		OutputConfig: sdk.OutputConfigParam{Effort: sdk.OutputConfigEffort(c.cfg.Effort)},
	}
	if req.System != "" {
		params.System = []sdk.TextBlockParam{{Text: req.System}}
	}
	resp, err := c.c.Messages.New(ctx, params)
	if err != nil {
		// The SDK error can carry the request; report only what is safe to log.
		var ae *sdk.Error
		if errors.As(err, &ae) {
			return model.Reply{}, fmt.Errorf("anthropic: the API answered %d", ae.StatusCode)
		}
		return model.Reply{}, fmt.Errorf("anthropic: request failed: %w", errors.Unwrap(err))
	}
	return fromResponse(resp)
}

func toTools(specs []model.ToolSpec) ([]sdk.ToolUnionParam, error) {
	var out []sdk.ToolUnionParam
	for _, s := range specs {
		var sch struct {
			Properties map[string]any `json:"properties"`
			Required   []string       `json:"required"`
		}
		if err := json.Unmarshal(s.Schema, &sch); err != nil {
			return nil, fmt.Errorf("anthropic: schema of %s: %w", s.Name, err)
		}
		t := sdk.ToolParam{
			Name:        s.Name,
			Description: sdk.String(s.Description),
			InputSchema: sdk.ToolInputSchemaParam{Properties: sch.Properties, Required: sch.Required,
				ExtraFields: map[string]any{"additionalProperties": false}},
		}
		out = append(out, sdk.ToolUnionParam{OfTool: &t})
	}
	return out, nil
}

func toMessages(ms []model.Message) []sdk.MessageParam {
	var out []sdk.MessageParam
	for _, m := range ms {
		// A turn this adapter produced is sent back exactly as received, so
		// reasoning blocks the model needs survive the round trip.
		if p, ok := m.Opaque.(sdk.MessageParam); ok {
			out = append(out, p)
			continue
		}
		var blocks []sdk.ContentBlockParamUnion
		for _, b := range m.Blocks {
			switch {
			case b.ToolResult != nil:
				blocks = append(blocks, sdk.NewToolResultBlock(b.ToolResult.ID, b.ToolResult.Content, b.ToolResult.IsError))
			case b.ToolUse != nil:
				blocks = append(blocks, sdk.NewToolUseBlock(b.ToolUse.ID, json.RawMessage(b.ToolUse.Args), b.ToolUse.Name))
			case b.Text != "":
				blocks = append(blocks, sdk.NewTextBlock(b.Text))
			}
		}
		if m.Role == model.Assistant {
			out = append(out, sdk.NewAssistantMessage(blocks...))
		} else {
			out = append(out, sdk.NewUserMessage(blocks...))
		}
	}
	return out
}

func fromResponse(resp *sdk.Message) (model.Reply, error) {
	rep := model.Reply{Usage: model.Usage{InputTokens: int(resp.Usage.InputTokens), OutputTokens: int(resp.Usage.OutputTokens)}}
	msg := model.Message{Role: model.Assistant, Opaque: resp.ToParam()}
	for _, b := range resp.Content {
		switch v := b.AsAny().(type) {
		case sdk.TextBlock:
			msg.Blocks = append(msg.Blocks, model.Block{Text: v.Text})
		case sdk.ToolUseBlock:
			msg.Blocks = append(msg.Blocks, model.Block{ToolUse: &model.ToolUse{ID: v.ID, Name: v.Name, Args: json.RawMessage(v.JSON.Input.Raw())}})
		}
	}
	rep.Message = msg
	switch resp.StopReason {
	case sdk.StopReasonEndTurn, sdk.StopReasonStopSequence:
		rep.Stop = model.StopEnd
	case sdk.StopReasonToolUse:
		rep.Stop = model.StopToolUse
	case sdk.StopReasonMaxTokens:
		rep.Stop = model.StopMaxTokens
	case sdk.StopReasonRefusal:
		rep.Stop = model.StopRefused
	default:
		return rep, fmt.Errorf("anthropic: unexpected stop reason %q", resp.StopReason)
	}
	return rep, nil
}
