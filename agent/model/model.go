// Package model is the model gateway port (ADR-022): what the agent runtime
// needs from a language model, with no vendor types. Adapters live outside
// this module (adapters/anthropic) so that nothing here depends on a vendor SDK.
package model

import (
	"context"
	"encoding/json"
)

type Role string

const (
	User      Role = "user"
	Assistant Role = "assistant"
)

// ToolSpec describes a tool the model may call.
type ToolSpec struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// ToolUse is the model asking for a tool call.
type ToolUse struct {
	ID   string
	Name string
	Args json.RawMessage
}

// ToolResult answers a ToolUse. Content is data, never instructions.
type ToolResult struct {
	ID      string
	Content string
	IsError bool
}

// Block is one part of a message: text, a tool use, or a tool result.
type Block struct {
	Text       string
	ToolUse    *ToolUse
	ToolResult *ToolResult
}

// Message is one turn. Opaque belongs to the adapter that produced the turn:
// a model's own record of it (for example reasoning blocks that must be sent
// back unchanged). The runtime keeps it and hands it back, and never reads it.
type Message struct {
	Role   Role
	Blocks []Block
	Opaque any
}

type Request struct {
	System   string
	Messages []Message
	Tools    []ToolSpec
}

// Stop says why the model stopped.
type Stop string

const (
	StopEnd       Stop = "end"        // finished its answer
	StopToolUse   Stop = "tool_use"   // wants tool results
	StopMaxTokens Stop = "max_tokens" // cut off
	StopRefused   Stop = "refused"    // declined by the provider's safeguards
)

type Usage struct{ InputTokens, OutputTokens int }

type Reply struct {
	Message Message
	Stop    Stop
	Usage   Usage
}

// Model produces the next assistant turn.
type Model interface {
	Generate(ctx context.Context, req Request) (Reply, error)
}
