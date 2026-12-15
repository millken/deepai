package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/millken/deepai/pkg/models"
)

// OutputSchema constrains agent output to a structured JSON format.
type OutputSchema struct {
	Schema     *jsonschema.Schema
	Resolved   *jsonschema.Resolved
	Prompt     string // JSON Schema as JSON string, injected into system prompt
	Strict     bool   // if true, parse failure triggers retry
	MaxRetries int    // max retries on parse failure (only when Strict)
}

// SchemaOption configures an OutputSchema.
type SchemaOption func(*OutputSchema)

// WithStrict enables retry on parse failure.
func WithStrict(strict bool) SchemaOption {
	return func(os *OutputSchema) { os.Strict = strict }
}

// WithMaxRetries sets the maximum number of retries on parse failure.
func WithMaxRetries(n int) SchemaOption {
	return func(os *OutputSchema) { os.MaxRetries = n }
}

// FromStruct infers a JSON Schema from a Go struct type T and constructs an OutputSchema.
func FromStruct[T any](opts ...SchemaOption) *OutputSchema {
	schema, err := jsonschema.For[T](nil)
	if err != nil {
		panic(fmt.Sprintf("OutputSchema.FromStruct: %v", err))
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		panic(fmt.Sprintf("OutputSchema.Resolve: %v", err))
	}
	promptBytes, _ := schema.MarshalJSON()
	os := &OutputSchema{
		Schema:   schema,
		Resolved: resolved,
		Prompt:   string(promptBytes),
	}
	for _, opt := range opts {
		opt(os)
	}
	return os
}

// SchemaFromJSON parses a JSON Schema document (requiring top-level
// type:"object") and constructs a validated OutputSchema.
func SchemaFromJSON(raw []byte, opts ...SchemaOption) (*OutputSchema, error) {
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, fmt.Errorf("parse JSON schema: %w", err)
	}
	if schema.Type != "object" {
		return nil, fmt.Errorf("output schema must have top-level type \"object\", got %q", schema.Type)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("resolve JSON schema: %w", err)
	}
	promptBytes, err := schema.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("marshal JSON schema: %w", err)
	}
	out := &OutputSchema{
		Schema:   &schema,
		Resolved: resolved,
		Prompt:   string(promptBytes),
	}
	for _, opt := range opts {
		opt(out)
	}
	return out, nil
}

// ParseOutput extracts a typed value from raw text using the OutputSchema.
// It finds the last JSON object in the text and validates it against the schema.
func ParseOutput[T any](schema *OutputSchema, text string) (*T, error) {
	jsonStr := ExtractJSON(text)
	if jsonStr == "" {
		return nil, fmt.Errorf("no JSON object found in output")
	}

	// Validate against schema if available.
	if schema.Resolved != nil {
		var raw any
		if err := json.Unmarshal([]byte(jsonStr), &raw); err != nil {
			return nil, fmt.Errorf("invalid JSON: %w", err)
		}
		if err := schema.Resolved.Validate(raw); err != nil {
			return nil, fmt.Errorf("schema validation failed: %w", err)
		}
	}

	var result T
	if err := json.Unmarshal([]byte(jsonStr), &result); err != nil {
		return nil, fmt.Errorf("JSON unmarshal to %T: %w", result, err)
	}
	return &result, nil
}

// ValidateOutput checks raw text output against schema without unmarshaling
// into a concrete Go type. It exists for call sites (e.g. SubagentExecutor.Execute)
// that hold an *OutputSchema but have no type parameter T to hand ParseOutput —
// the executor works generically across agent-type profiles, so it cannot be
// generic itself. Error wording mirrors ParseOutput so retry prompts built via
// appendParseError stay identical regardless of which entry point produced the
// error. Nil-safe: a nil schema, or a schema with no resolved validator (e.g.
// zero-value &OutputSchema{}), means "nothing to validate" and returns nil.
func ValidateOutput(schema *OutputSchema, text string) error {
	if schema == nil || schema.Resolved == nil {
		return nil
	}
	jsonStr := ExtractJSON(text)
	if jsonStr == "" {
		return fmt.Errorf("no JSON object found in output")
	}
	var raw any
	if err := json.Unmarshal([]byte(jsonStr), &raw); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	if err := schema.Resolved.Validate(raw); err != nil {
		return fmt.Errorf("schema validation failed: %w", err)
	}
	return nil
}

// ExtractJSON finds the last balanced JSON object in text.
// Returns the last match to handle cases where the model includes
// JSON examples in preamble text before the actual structured output.
func ExtractJSON(text string) string {
	lastEnd := -1
	lastStart := -1
	offset := 0
	for offset < len(text) {
		start := strings.IndexByte(text[offset:], '{')
		if start < 0 {
			break
		}
		start += offset
		depth := 0
		inStr := false
		escape := false
		end := -1
	loop:
		for i := start; i < len(text); i++ {
			ch := text[i]
			if escape {
				escape = false
				continue
			}
			if ch == '\\' && inStr {
				escape = true
				continue
			}
			if ch == '"' {
				inStr = !inStr
				continue
			}
			if inStr {
				continue
			}
			switch ch {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					end = i + 1
					break loop
				}
			}
		}
		if end < 0 {
			break
		}
		lastStart = start
		lastEnd = end
		offset = end
	}
	if lastStart >= 0 && lastEnd > lastStart {
		return text[lastStart:lastEnd]
	}
	return ""
}

// appendParseError adds a user message describing the parse failure for retry.
// Used by SubagentExecutor.Execute's Strict-schema retry loop (subagent.go)
// to seed the retry request with what went wrong.
func appendParseError(msgs []models.Message, output string, parseErr error) []models.Message {
	return append(msgs[:len(msgs):len(msgs)],
		models.Message{Role: models.RoleHuman,
			Metadata: map[string]string{metaAgentInjected: "true"},
			Content: fmt.Sprintf(
				"Your previous output could not be parsed as the required schema:\n\nError: %s\n\nOutput:\n%s\n\nPlease output valid JSON matching the schema.",
				parseErr, output,
			)},
	)
}

// ReviewResult is the structured output for reviewer agents.
type ReviewResult struct {
	Agent   string  `json:"agent"`
	Verdict string  `json:"verdict"`
	Summary string  `json:"summary"`
	Issues  []Issue `json:"issues"`
	// TestsRun / PreviouslyReported are reviewer-authored extras no prompt
	// requests, but the reviewer's own rules push it toward them (run the
	// targeted test early; report each previous issue's status). PR #5's
	// round-2 verdict carried both and Strict validation rejected the WHOLE
	// 96-second review for two unmodeled keys. `any` accepts whatever shape
	// the reviewer chose — tightening to a guessed shape is how the same
	// review gets lost twice. Pin real types only when a program consumes them.
	TestsRun           any `json:"tests_run,omitempty"`
	PreviouslyReported any `json:"previously_reported,omitempty"`
}

// Issue represents a single finding from a code review.
type Issue struct {
	Severity string `json:"severity"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Message  string `json:"message"`
	// Scenario is a reproducible failure scenario: specific input or state
	// → specific wrong output or behavior. The correctness reviewer is
	// required by its prompt to fill it (an issue without a scenario does
	// not count); other reviewers may leave it empty — omitempty keeps the
	// field out of Required for them (google/jsonschema-go infers Required
	// from the absence of omitempty/omitzero).
	Scenario   string `json:"scenario,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
}
