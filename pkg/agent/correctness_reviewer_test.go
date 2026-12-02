package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

// The scenario field must stay OUT of the schema's required set: custom YAML
// reviewers mounting output_schema: review may omit it, and their output is
// validated under WithStrict(true). omitempty keeps a field out of Required
// under google/jsonschema-go inference.
func TestReviewSchemaScenarioOptionalForLegacyReviewers(t *testing.T) {
	cfg := GetAgentTypeConfig(AgentTypeCorrectnessReviewer)
	if cfg.OutputSchema == nil {
		t.Fatal("correctness-reviewer lost its OutputSchema binding")
	}
	legacy := `{"agent":"custom-reviewer","verdict":"issues_found","summary":"s",
		"issues":[{"severity":"high","file":"a.go","line":1,"message":"m","suggestion":"s"}]}`
	if err := ValidateOutput(cfg.OutputSchema, legacy); err != nil {
		t.Fatalf("reviewer output without scenario failed strict validation: %v", err)
	}
}

func TestReviewSchemaScenarioNotRequired(t *testing.T) {
	schema := FromStruct[ReviewResult]()
	var s struct {
		Properties struct {
			Issues struct {
				Items struct {
					Properties map[string]json.RawMessage `json:"properties"`
					Required   []string                   `json:"required"`
				} `json:"items"`
			} `json:"issues"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(schema.Prompt), &s); err != nil {
		t.Fatalf("unmarshal schema prompt: %v", err)
	}
	items := s.Properties.Issues.Items
	if _, ok := items.Properties["scenario"]; !ok {
		t.Fatal("scenario missing from Issue schema properties")
	}
	for _, r := range items.Required {
		if r == "scenario" || r == "suggestion" {
			t.Fatalf("%q must not be required (legacy reviewers omit it); required = %v", r, items.Required)
		}
	}
	// message must still be required — omitempty was added selectively.
	found := false
	for _, r := range items.Required {
		if r == "message" {
			found = true
		}
	}
	if !found {
		t.Fatalf("message should remain required; required = %v", items.Required)
	}
}

func TestParseOutputScenarioRoundTrip(t *testing.T) {
	schema := FromStruct[ReviewResult]()
	input := `{"agent":"correctness-reviewer","verdict":"fail","summary":"broken",
		"issues":[{"severity":"high","file":"a.go","line":10,"message":"nil deref",
		"scenario":"call F(nil) -> panic at a.go:10","suggestion":"guard nil"}]}`
	result, err := ParseOutput[ReviewResult](schema, input)
	if err != nil {
		t.Fatalf("ParseOutput error: %v", err)
	}
	if got := result.Issues[0].Scenario; got != "call F(nil) -> panic at a.go:10" {
		t.Errorf("Scenario = %q, want the round-tripped value", got)
	}
}

func TestCorrectnessReviewerProfile(t *testing.T) {
	cfg := GetAgentTypeConfig(AgentTypeCorrectnessReviewer)
	// GetAgentTypeConfig falls back to general-purpose for unknown types, so
	// the Type assertion proves registration.
	if cfg.Type != AgentTypeCorrectnessReviewer {
		t.Fatalf("Type = %q — correctness-reviewer is not registered", cfg.Type)
	}
	if cfg.OutputSchema == nil {
		t.Fatal("correctness-reviewer must be bound to the ReviewResult schema")
	}
	if !cfg.OutputSchema.Strict || cfg.OutputSchema.MaxRetries != 1 {
		t.Fatalf("schema binding = strict:%v retries:%d, want strict:true retries:1",
			cfg.OutputSchema.Strict, cfg.OutputSchema.MaxRetries)
	}
	hasBash := false
	for _, tool := range cfg.DefaultTools {
		if tool == "task" {
			t.Fatal("reviewer must never get the task tool")
		}
		if tool == "bash" {
			hasBash = true
		}
	}
	if !hasBash {
		t.Fatal("correctness-reviewer needs bash to substantiate charges by running tests")
	}
	// MaxToolCalls is defaultReviewerMaxToolCalls, not 0: see
	// TestReviewerProfiles_CarryAToolCallCap for why the profile stopped being
	// uncapped.
	if cfg.SystemPrompt == "" || cfg.MaxToolCalls != defaultReviewerMaxToolCalls {
		t.Fatalf("unexpected profile: prompt empty=%v maxToolCalls=%d", cfg.SystemPrompt == "", cfg.MaxToolCalls)
	}
}

// TestReviewerProfiles_CarryAToolCallCap: a reviewer the MODEL dispatches used
// to run uncapped, on the grounds that only the review gate races a wall
// clock. The interactive pool is unbounded again unless subagent_timeout is
// positive, but the gate's review_timeout (and any positive subagent_timeout)
// still is a clock, and an uncapped reviewer meets it with nothing to show.
//
// The cap is the recoverable bound, exactly as it is for the gate: exhausting
// it forces a tool-less wrap-up that must still satisfy the Strict schema, so
// a reviewer that ran out of room still returns a verdict for what it did
// examine. An explicit max_tool_calls from the caller still wins
// (resolveMaxToolCalls), which is how the gate keeps setting its own.
func TestReviewerProfiles_CarryAToolCallCap(t *testing.T) {
	for _, at := range []AgentType{
		AgentTypeCorrectnessReviewer,
	} {
		cfg := GetAgentTypeConfig(at)
		if cfg.MaxToolCalls != defaultReviewerMaxToolCalls {
			t.Errorf("%s MaxToolCalls = %d, want %d — an uncapped reviewer under a wall clock delivers nothing when the clock wins",
				at, cfg.MaxToolCalls, defaultReviewerMaxToolCalls)
		}
		if cfg.OutputSchema == nil || !cfg.OutputSchema.Strict {
			t.Errorf("%s has no Strict OutputSchema; the cap only degrades into a verdict because one forces the wrap-up to emit JSON", at)
		}
		if !cfg.Internal {
			t.Errorf("%s Internal = false, want true (gate-bound Strict reviewer should not be advertised in public catalog)", at)
		}
	}
}

func TestCorrectnessReviewerPrompt_SeverityScaleAndFocus(t *testing.T) {
	p := correctnessReviewerSystemPrompt
	for _, want := range []string{
		"Severity scale: critical",
		"at most 3 low issues",
		"A pre-existing problem in code the diff does not touch is out of scope no matter how real it is — do not report it.",
		"cheapest decisive signal",
		"never issues — report only observably wrong behavior",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("correctness-reviewer prompt missing %q:\n%s", want, p)
		}
	}
	for _, dead := range []string{
		"locked charter",
		"fault_layer",
		"PR claim",
		"Comments already on this PR",
	} {
		if strings.Contains(p, dead) {
			t.Errorf("correctness-reviewer prompt still carries dead clause %q:\n%s", dead, p)
		}
	}
}

// The caller's explicit budget still outranks the profile's, so the gate's own
// reviewMaxToolCalls keeps deciding on the gate's path.
func TestReviewerProfileCap_YieldsToAnExplicitCallerBudget(t *testing.T) {
	if got := resolveMaxToolCalls(7, defaultReviewerMaxToolCalls); got != 7 {
		t.Fatalf("resolveMaxToolCalls(7, profile) = %d, want the caller's 7", got)
	}
	if got := resolveMaxToolCalls(0, defaultReviewerMaxToolCalls); got != defaultReviewerMaxToolCalls {
		t.Fatalf("resolveMaxToolCalls(0, profile) = %d, want the profile's %d", got, defaultReviewerMaxToolCalls)
	}
}
