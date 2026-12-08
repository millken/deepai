package models

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Role identifies the actor that produced a message in a session.
type Role string

const (
	RoleHuman  Role = "human"
	RoleAI     Role = "ai"
	RoleSystem Role = "system"
	RoleTool   Role = "tool"
)

// Validate reports whether the role is one of the supported message roles.
func (r Role) Validate() error {
	switch r {
	case RoleHuman, RoleAI, RoleSystem, RoleTool:
		return nil
	default:
		return fmt.Errorf("invalid role %q", r)
	}
}

// CallStatus tracks the lifecycle of a tool call or tool result.
type CallStatus string

const (
	CallStatusPending   CallStatus = "pending"
	CallStatusRunning   CallStatus = "running"
	CallStatusCompleted CallStatus = "completed"
	CallStatusFailed    CallStatus = "failed"
)

// Validate reports whether the call status is one of the supported values.
func (s CallStatus) Validate() error {
	switch s {
	case CallStatusPending, CallStatusRunning, CallStatusCompleted, CallStatusFailed:
		return nil
	default:
		return fmt.Errorf("invalid call status %q", s)
	}
}

// ToolCall represents a single invocation request for a tool.
type ToolCall struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
	Status    CallStatus     `json:"status"`
	// ThoughtSignature is an opaque per-call signature Gemini attaches to
	// function calls from thinking models. It must be echoed back verbatim on
	// the next request containing this call or the API rejects the turn with
	// 400 (FinishReasonMissingThoughtSignature). Other providers leave it
	// empty. Carried here — not in a provider-private struct — so it survives
	// mergeToolCalls, compaction and the SQLite session store round-trip.
	ThoughtSignature []byte    `json:"thought_signature,omitempty"`
	RequestedAt      time.Time `json:"requested_at,omitempty"`
	StartedAt        time.Time `json:"started_at,omitempty"`
	CompletedAt      time.Time `json:"completed_at,omitempty"`
}

// Validate checks whether the tool call contains the minimum valid data.
func (c ToolCall) Validate() error {
	if strings.TrimSpace(c.ID) == "" {
		return errors.New("tool call id is required")
	}
	if strings.TrimSpace(c.Name) == "" {
		return errors.New("tool call name is required")
	}
	if err := c.Status.Validate(); err != nil {
		return err
	}
	if !c.StartedAt.IsZero() && c.StartedAt.Before(c.RequestedAt) {
		return errors.New("tool call started_at cannot be before requested_at")
	}
	if !c.CompletedAt.IsZero() && c.CompletedAt.Before(c.StartedAt) {
		return errors.New("tool call completed_at cannot be before started_at")
	}
	return nil
}

// ToolDataNoOffload is the Data key a tool handler sets to exempt its result
// from the agent's large-result offload path: the offload would write the
// content to disk and leave a stub in context, which is exactly wrong for a
// tool whose contract is "bring this content INTO context" (code_map with
// include_content). Such handlers bound their own output size instead of
// relying on the offload threshold.
// TruncateBytes cuts s to at most n bytes without splitting a multi-byte
// rune, backing up to the preceding rune boundary when n lands inside one.
//
// Every size cap in this codebase is a BYTE budget (provider limits, storage
// caps, preview widths), but Go's string slicing is byte-indexed, so the
// obvious s[:n] cuts a 3-byte CJK rune into fragments. Those fragments are
// not valid UTF-8: they reach SQLite, the next provider request and the
// terminal as replacement characters or, for a strict consumer, an outright
// decode error. This project's own session database holds 15 such rows.
// Callers that append a marker after the cut should append it to this
// function's result.
func TruncateBytes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

const ToolDataNoOffload = "offload_exempt"

// ToolDataOffloaded marks a result whose oversized Content has already been
// written to the offload directory and replaced with a reference header.
// Set by the agent, not by tool handlers: it makes the offload idempotent
// across the dispatch path (which offloads as soon as a call returns, so the
// UI event carries the reference) and the later bookkeeping pass.
const ToolDataOffloaded = "offloaded"

// ToolResult stores the normalized outcome of a tool execution.
type ToolResult struct {
	CallID      string         `json:"call_id"`
	ToolName    string         `json:"tool_name"`
	Status      CallStatus     `json:"status"`
	Content     string         `json:"content,omitempty"`
	Data        map[string]any `json:"data,omitempty"`
	Error       string         `json:"error,omitempty"`
	CompletedAt time.Time      `json:"completed_at,omitempty"`
	Duration    time.Duration  `json:"duration,omitempty"`
}

// Validate checks whether the tool result is internally consistent.
func (r ToolResult) Validate() error {
	if strings.TrimSpace(r.CallID) == "" {
		return errors.New("tool result call_id is required")
	}
	if strings.TrimSpace(r.ToolName) == "" {
		return errors.New("tool result tool_name is required")
	}
	if err := r.Status.Validate(); err != nil {
		return err
	}
	if r.Status == CallStatusCompleted && strings.TrimSpace(r.Error) != "" {
		return errors.New("completed tool result cannot include an error")
	}
	if r.Status == CallStatusFailed && strings.TrimSpace(r.Error) == "" {
		return errors.New("failed tool result must include an error")
	}
	if r.Duration < 0 {
		return errors.New("tool result duration cannot be negative")
	}
	return nil
}

// Message is the canonical unit of conversation state within a session.
// MessageImage is an image attachment on a message (provider-agnostic).
// The Base64 data should already be optimized (see pkg/imageproc) to minimize
// token cost.
type MessageImage struct {
	MimeType string `json:"mime_type"` // "image/png", "image/jpeg", "image/webp", "image/gif"
	Base64   string `json:"base64"`    // base64-encoded image data
}

// ThinkingBlock preserves an extended-thinking or redacted-thinking content
// block across tool-use steps within the active user turn so reasoning models
// do not lose prior deductions after each tool call.
type ThinkingBlock struct {
	Thinking     string `json:"thinking,omitempty"`
	Signature    string `json:"signature,omitempty"`
	RedactedData string `json:"redacted_data,omitempty"`
}

type Message struct {
	ID             string            `json:"id"`
	SessionID      string            `json:"session_id"`
	Role           Role              `json:"role"`
	Content        string            `json:"content,omitempty"`
	ThinkingBlocks []ThinkingBlock   `json:"thinking_blocks,omitempty"`
	Images         []MessageImage    `json:"images,omitempty"`
	ToolCalls      []ToolCall        `json:"tool_calls,omitempty"`
	ToolResult     *ToolResult       `json:"tool_result,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	CreatedAt      time.Time         `json:"created_at,omitempty"`
}

// Validate checks whether the message is structurally valid.
func (m Message) Validate() error {
	if strings.TrimSpace(m.ID) == "" {
		return errors.New("message id is required")
	}
	if strings.TrimSpace(m.SessionID) == "" {
		return errors.New("message session_id is required")
	}
	if err := m.Role.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(m.Content) == "" && len(m.ToolCalls) == 0 && m.ToolResult == nil && len(m.Images) == 0 {
		return errors.New("message must include content, images, tool calls, or a tool result")
	}
	if m.Role == RoleTool && m.ToolResult == nil {
		return errors.New("tool messages must include a tool result")
	}
	if m.Role != RoleAI && len(m.ToolCalls) > 0 {
		return errors.New("only ai messages may include tool calls")
	}
	for i, call := range m.ToolCalls {
		if err := call.Validate(); err != nil {
			return fmt.Errorf("tool_calls[%d]: %w", i, err)
		}
	}
	if m.ToolResult != nil {
		if err := m.ToolResult.Validate(); err != nil {
			return fmt.Errorf("tool_result: %w", err)
		}
	}
	return nil
}

// Tool describes a callable tool that can be exposed to the agent runtime.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema,omitempty"`
	Groups      []string       `json:"groups,omitempty"`
	Handler     ToolHandler    `json:"-"`
	// ParallelSafe declares the tool can be executed concurrently with
	// other parallel-safe tools when the model emits multiple tool_calls in
	// a single turn. Read-only operations (file reads, search, fetch) set
	// this to true. Mutating tools (bash, edit_file, write_file) leave it
	// false so they execute sequentially and observe each other's effects.
	ParallelSafe bool `json:"-"`
}

// Validate checks whether the tool definition is ready for registration.
func (t Tool) Validate() error {
	if strings.TrimSpace(t.Name) == "" {
		return errors.New("tool name is required")
	}
	if t.Handler == nil {
		return errors.New("tool handler is required")
	}
	return nil
}

// ToolHandler executes a tool call and returns a normalized result payload.
type ToolHandler func(ctx context.Context, call ToolCall) (ToolResult, error)
