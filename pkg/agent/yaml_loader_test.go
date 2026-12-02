package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/millken/deepai/pkg/models"
)

func TestValidateSafeName(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{"valid", "security-reviewer", false},
		{"valid simple", "coder", false},
		{"path traversal", "../../etc/passwd", true},
		{"double dot", "some..name", true},
		{"slash", "foo/bar", true},
		{"backslash", "foo\\bar", true},
		{"empty", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSafeName(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateSafeName(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
		})
	}
}

func TestMergeConfig(t *testing.T) {
	base := AgentTypeConfig{
		Type:         AgentTypeCoder,
		Name:         "Coder",
		SystemPrompt: "You are a coder.",
		DefaultTools: []string{"bash", "read_file"},
		Temperature:  0.1,
		MaxToolCalls: 0,
	}

	t.Run("yaml overrides system prompt", func(t *testing.T) {
		override := &AgentTypeConfig{SystemPrompt: "Custom prompt."}
		result := mergeConfig(base, override, true)
		if result.SystemPrompt != "Custom prompt." {
			t.Errorf("SystemPrompt = %q, want custom prompt", result.SystemPrompt)
		}
	})

	t.Run("yaml nil returns base", func(t *testing.T) {
		result := mergeConfig(base, nil, true)
		if result.SystemPrompt != "You are a coder." {
			t.Errorf("SystemPrompt = %q, want base", result.SystemPrompt)
		}
	})

	t.Run("yaml overrides tools completely", func(t *testing.T) {
		override := &AgentTypeConfig{DefaultTools: []string{"read_file"}}
		result := mergeConfig(base, override, true)
		if len(result.DefaultTools) != 1 || result.DefaultTools[0] != "read_file" {
			t.Errorf("Tools = %v, want [read_file]", result.DefaultTools)
		}
	})

	t.Run("no tools + builtin base stays nil (unrestricted)", func(t *testing.T) {
		builtinLikeBase := AgentTypeConfig{Type: AgentTypeGeneral}
		result := mergeConfig(builtinLikeBase, &AgentTypeConfig{}, true)
		if result.DefaultTools != nil {
			t.Errorf("DefaultTools = %v, want nil (unrestricted)", result.DefaultTools)
		}
	})

	t.Run("no tools + non-builtin base falls back to read-only three", func(t *testing.T) {
		nonBuiltinBase := AgentTypeConfig{Type: AgentType("custom")}
		result := mergeConfig(nonBuiltinBase, &AgentTypeConfig{}, false)
		want := []string{"read_file", "glob", "grep"}
		if len(result.DefaultTools) != len(want) {
			t.Fatalf("DefaultTools = %v, want %v", result.DefaultTools, want)
		}
		for i, w := range want {
			if result.DefaultTools[i] != w {
				t.Errorf("DefaultTools[%d] = %q, want %q", i, result.DefaultTools[i], w)
			}
		}
	})

	t.Run("yaml overrides temperature", func(t *testing.T) {
		override := &AgentTypeConfig{Temperature: 0.5}
		result := mergeConfig(base, override, true)
		if result.Temperature != 0.5 {
			t.Errorf("Temperature = %v, want 0.5", result.Temperature)
		}
	})

	t.Run("yaml overrides max_turns", func(t *testing.T) {
		override := &AgentTypeConfig{MaxToolCalls: 10}
		result := mergeConfig(base, override, true)
		if result.MaxToolCalls != 10 {
			t.Errorf("MaxToolCalls = %d, want 10", result.MaxToolCalls)
		}
	})

	t.Run("yaml empty fields keep base", func(t *testing.T) {
		override := &AgentTypeConfig{Name: "New Name"}
		result := mergeConfig(base, override, true)
		if result.Name != "New Name" {
			t.Errorf("Name = %q, want New Name", result.Name)
		}
		if result.SystemPrompt != "You are a coder." {
			t.Errorf("SystemPrompt should keep base")
		}
		if result.Type != AgentTypeCoder {
			t.Errorf("Type should keep base")
		}
	})
}

func TestMergeConfig_ChainedMergePreservesExplicitZero(t *testing.T) {
	base := AgentTypeConfig{Type: AgentType("reviewer"), Temperature: 0.2, MaxToolCalls: 8}
	explicitZero := &AgentTypeConfig{temperatureSet: true, maxToolCallsSet: true}
	r1 := mergeConfig(base, explicitZero, true)
	if r1.Temperature != 0 || r1.MaxToolCalls != 0 {
		t.Fatalf("r1 = %+v, want Temperature=0 MaxToolCalls=0", r1)
	}

	base2 := AgentTypeConfig{Temperature: 0.9, MaxToolCalls: 20}
	r2 := mergeConfig(base2, &r1, true)
	if r2.Temperature != 0 {
		t.Errorf("r2.Temperature = %v, want 0", r2.Temperature)
	}
	if r2.MaxToolCalls != 0 {
		t.Errorf("r2.MaxToolCalls = %v, want 0", r2.MaxToolCalls)
	}
}

func TestLoadAgentYAML(t *testing.T) {
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, ".deepai", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("file not found returns nil", func(t *testing.T) {
		cfg, err := loadAgentYAML("nonexistent", dir)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if cfg != nil {
			t.Error("expected nil for nonexistent file")
		}
	})

	t.Run("empty workdir returns nil", func(t *testing.T) {
		cfg, err := loadAgentYAML("test", "")
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if cfg != nil {
			t.Error("expected nil for empty workdir")
		}
	})

	t.Run("valid yaml file", func(t *testing.T) {
		yamlContent := `type: custom-agent
name: Custom Agent
description: A custom agent for testing
system_prompt: "You are a custom agent."
tools:
  - read_file
  - grep
temperature: 0.3
max_turns: 5
`
		if err := os.WriteFile(filepath.Join(agentsDir, "custom-agent.yaml"), []byte(yamlContent), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg, err := loadAgentYAML("custom-agent", dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg == nil {
			t.Fatal("expected config, got nil")
		}
		if cfg.Name != "Custom Agent" {
			t.Errorf("Name = %q, want Custom Agent", cfg.Name)
		}
		if cfg.SystemPrompt != "You are a custom agent." {
			t.Errorf("SystemPrompt = %q, want Custom Agent", cfg.SystemPrompt)
		}
		if len(cfg.DefaultTools) != 2 {
			t.Errorf("Tools = %v, want 2 items", cfg.DefaultTools)
		}
		if cfg.Temperature != 0.3 {
			t.Errorf("Temperature = %v, want 0.3", cfg.Temperature)
		}
		if cfg.MaxToolCalls != 5 {
			t.Errorf("MaxToolCalls = %d, want 5", cfg.MaxToolCalls)
		}
	})

	t.Run("system_prompt_file", func(t *testing.T) {
		promptDir := filepath.Join(agentsDir, "prompts")
		if err := os.MkdirAll(promptDir, 0o755); err != nil {
			t.Fatal(err)
		}
		promptContent := "You are a prompt-file-based agent.\nWith multiple lines.\n"
		if err := os.WriteFile(filepath.Join(promptDir, "custom.md"), []byte(promptContent), 0o644); err != nil {
			t.Fatal(err)
		}

		yamlContent := `type: file-agent
system_prompt_file: prompts/custom.md
tools:
  - read_file
`
		if err := os.WriteFile(filepath.Join(agentsDir, "file-agent.yaml"), []byte(yamlContent), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg, err := loadAgentYAML("file-agent", dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg == nil {
			t.Fatal("expected config, got nil")
		}
		if cfg.SystemPrompt != "You are a prompt-file-based agent.\nWith multiple lines." {
			t.Errorf("SystemPrompt = %q, want content from file", cfg.SystemPrompt)
		}
	})

	t.Run("system_prompt_file path traversal rejected", func(t *testing.T) {
		yamlContent := `type: evil-agent
system_prompt_file: ../../etc/passwd
`
		if err := os.WriteFile(filepath.Join(agentsDir, "evil-agent.yaml"), []byte(yamlContent), 0o644); err != nil {
			t.Fatal(err)
		}

		_, err := loadAgentYAML("evil-agent", dir)
		if err == nil {
			t.Error("expected error for path traversal in system_prompt_file")
		}
	})
}

func TestLoadAgentYAML_Skills(t *testing.T) {
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, ".deepai", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	yamlContent := `type: role-architect
skills:
  - role-architect
`
	if err := os.WriteFile(filepath.Join(agentsDir, "role-architect.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadAgentYAML("role-architect", dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected config, got nil")
	}
	if len(cfg.Skills) != 1 || cfg.Skills[0] != "role-architect" {
		t.Errorf("Skills = %v, want [role-architect]", cfg.Skills)
	}
}

func TestLoadAgentYAML_OutputSchema(t *testing.T) {
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, ".deepai", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	yamlContent := "type: custom-reviewer\noutput_schema: review\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "custom-tester.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadAgentYAML("custom-tester", dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected config, got nil")
	}
	if cfg.OutputSchema == nil {
		t.Fatal("OutputSchema = nil, want the review schema")
	}
	if !cfg.OutputSchema.Strict {
		t.Error("OutputSchema.Strict = false, want true (review is Strict)")
	}
}

func TestLoadAgentYAML_OutputSchemaUnknownNameErrors(t *testing.T) {
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, ".deepai", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	yamlContent := "type: custom-tester\noutput_schema: not-a-real-schema\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "custom-tester.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := loadAgentYAML("custom-tester", dir)
	if err == nil {
		t.Fatal("expected error for unknown output_schema name, got nil")
	}
	if !strings.Contains(err.Error(), "not-a-real-schema") {
		t.Errorf("error = %v, want it to name the unknown schema %q", err, "not-a-real-schema")
	}
}

func TestMergeConfig_OutputSchema(t *testing.T) {
	reviewSchema := namedSchemas["review"]
	otherSchema := FromStruct[Issue]()
	base := AgentTypeConfig{Type: AgentTypeArchitect, OutputSchema: otherSchema}

	t.Run("non-nil override replaces base", func(t *testing.T) {
		override := &AgentTypeConfig{OutputSchema: reviewSchema}
		result := mergeConfig(base, override, true)
		if result.OutputSchema != reviewSchema {
			t.Errorf("OutputSchema = %p, want the review schema %p", result.OutputSchema, reviewSchema)
		}
	})

	t.Run("nil override keeps base", func(t *testing.T) {
		override := &AgentTypeConfig{}
		result := mergeConfig(base, override, true)
		if result.OutputSchema != otherSchema {
			t.Errorf("OutputSchema = %p, want base's own schema %p preserved", result.OutputSchema, otherSchema)
		}
	})
}

func TestMergeConfig_Skills(t *testing.T) {
	base := AgentTypeConfig{Type: AgentTypeArchitect, Skills: []string{"role-architect"}}

	t.Run("non-empty override replaces base", func(t *testing.T) {
		override := &AgentTypeConfig{Skills: []string{"golang"}}
		result := mergeConfig(base, override, true)
		if len(result.Skills) != 1 || result.Skills[0] != "golang" {
			t.Errorf("Skills = %v, want [golang]", result.Skills)
		}
	})

	t.Run("empty override keeps base", func(t *testing.T) {
		override := &AgentTypeConfig{}
		result := mergeConfig(base, override, true)
		if len(result.Skills) != 1 || result.Skills[0] != "role-architect" {
			t.Errorf("Skills = %v, want base's [role-architect] preserved", result.Skills)
		}
	})

	t.Run("result.Skills is an independent copy, not an alias of override.Skills", func(t *testing.T) {
		src := []string{"golang"}
		override := &AgentTypeConfig{Skills: src}
		result := mergeConfig(AgentTypeConfig{}, override, true)
		result.Skills[0] = "mutated"
		if src[0] != "golang" {
			t.Fatalf("mergeConfig aliased override.Skills's backing array; src = %v", src)
		}
	})
}

func TestLoadAgentYAML_ExplicitZeroOverrides(t *testing.T) {
	base := AgentTypeConfig{
		Type:         AgentType("reviewer"),
		Temperature:  0.2,
		MaxToolCalls: 8,
	}

	writeYAML := func(t *testing.T, dir, name, body string) {
		t.Helper()
		agentsDir := filepath.Join(dir, ".deepai", "agents")
		if err := os.MkdirAll(agentsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agentsDir, name+".yaml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("explicit temperature: 0 resolves to 0", func(t *testing.T) {
		dir := t.TempDir()
		writeYAML(t, dir, "reviewer", "type: reviewer\ntemperature: 0\n")
		cfg, err := loadAgentYAML("reviewer", dir)
		if err != nil {
			t.Fatalf("loadAgentYAML: %v", err)
		}
		result := mergeConfig(base, cfg, true)
		if result.Temperature != 0 {
			t.Errorf("Temperature = %v, want 0 (explicit override)", result.Temperature)
		}
	})

	t.Run("absent temperature keeps base", func(t *testing.T) {
		dir := t.TempDir()
		writeYAML(t, dir, "reviewer", "type: reviewer\nsystem_prompt: no temperature key here\n")
		cfg, err := loadAgentYAML("reviewer", dir)
		if err != nil {
			t.Fatalf("loadAgentYAML: %v", err)
		}
		result := mergeConfig(base, cfg, true)
		if result.Temperature != 0.2 {
			t.Errorf("Temperature = %v, want 0.2 (base, unset in yaml)", result.Temperature)
		}
	})

	t.Run("explicit max_turns: 0 resolves to 0", func(t *testing.T) {
		dir := t.TempDir()
		writeYAML(t, dir, "reviewer", "type: reviewer\nmax_turns: 0\n")
		cfg, err := loadAgentYAML("reviewer", dir)
		if err != nil {
			t.Fatalf("loadAgentYAML: %v", err)
		}
		result := mergeConfig(base, cfg, true)
		if result.MaxToolCalls != 0 {
			t.Errorf("MaxToolCalls = %v, want 0 (explicit override)", result.MaxToolCalls)
		}
	})

	t.Run("absent max_turns keeps base", func(t *testing.T) {
		dir := t.TempDir()
		writeYAML(t, dir, "reviewer", "type: reviewer\nsystem_prompt: no max_turns key here\n")
		cfg, err := loadAgentYAML("reviewer", dir)
		if err != nil {
			t.Fatalf("loadAgentYAML: %v", err)
		}
		result := mergeConfig(base, cfg, true)
		if result.MaxToolCalls != 8 {
			t.Errorf("MaxToolCalls = %v, want 8 (base, unset in yaml)", result.MaxToolCalls)
		}
	})
}

func TestResolveAgentTypeConfig_GeneralPurposeYAMLNoToolsInheritsBuiltinAllowlist(t *testing.T) {
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, ".deepai", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	yamlContent := "system_prompt: \"Custom general-purpose prompt.\"\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "general-purpose.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := resolveAgentTypeConfig(AgentTypeGeneral, dir)
	want := BuiltinAgentTypes[AgentTypeGeneral].DefaultTools
	if len(want) == 0 {
		t.Fatal("builtin general-purpose has no DefaultTools, which means \"unrestricted\"")
	}
	if strings.Join(cfg.DefaultTools, ",") != strings.Join(want, ",") {
		t.Errorf("DefaultTools = %v, want the builtin allowlist %v", cfg.DefaultTools, want)
	}
	if cfg.SystemPrompt != "Custom general-purpose prompt." {
		t.Errorf("SystemPrompt = %q, want the YAML override", cfg.SystemPrompt)
	}
}

func TestResolveAgentTypeConfig_CustomTypeYAMLNoToolsGetsReadOnlyFallback(t *testing.T) {
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, ".deepai", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	yamlContent := "type: my-reviewer\nsystem_prompt: \"Custom reviewer prompt.\"\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "my-reviewer.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := resolveAgentTypeConfig("my-reviewer", dir)
	want := []string{"read_file", "glob", "grep"}
	if len(cfg.DefaultTools) != len(want) {
		t.Fatalf("DefaultTools = %v, want %v", cfg.DefaultTools, want)
	}
	for i, w := range want {
		if cfg.DefaultTools[i] != w {
			t.Errorf("DefaultTools[%d] = %q, want %q", i, cfg.DefaultTools[i], w)
		}
	}
}

func TestResolveAgentTypeConfig_GeneralPurposeYAMLExplicitZeroTemperature(t *testing.T) {
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, ".deepai", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "general-purpose.yaml"), []byte("temperature: 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := resolveAgentTypeConfig(AgentTypeGeneral, dir)
	if cfg.Temperature != 0 {
		t.Errorf("Temperature = %v, want 0 (explicit override of builtin's 0.2)", cfg.Temperature)
	}
}

func TestResolveAgentTypeConfig(t *testing.T) {
	t.Run("builtin type", func(t *testing.T) {
		cfg := resolveAgentTypeConfig(AgentTypeCoder, "")
		if cfg.Type != AgentTypeCoder {
			t.Errorf("Type = %q, want coder", cfg.Type)
		}
		if cfg.SystemPrompt != coderSystemPrompt {
			t.Error("should use builtin system prompt")
		}
	})

	t.Run("unknown type falls back to general", func(t *testing.T) {
		cfg := resolveAgentTypeConfig("unknown-type", "")
		if cfg.Type != AgentTypeGeneral {
			t.Errorf("Type = %q, want general-purpose", cfg.Type)
		}
	})

	t.Run("yaml overrides builtin", func(t *testing.T) {
		dir := t.TempDir()
		agentsDir := filepath.Join(dir, ".deepai", "agents")
		if err := os.MkdirAll(agentsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		yamlContent := `type: coder
name: Custom Coder
system_prompt: "Custom coder prompt."
`
		if err := os.WriteFile(filepath.Join(agentsDir, "coder.yaml"), []byte(yamlContent), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg := resolveAgentTypeConfig(AgentTypeCoder, dir)
		if cfg.Name != "Custom Coder" {
			t.Errorf("Name = %q, want Custom Coder", cfg.Name)
		}
		if cfg.SystemPrompt != "Custom coder prompt." {
			t.Errorf("SystemPrompt = %q, want custom prompt", cfg.SystemPrompt)
		}
	})
}

func TestLoadAgentYAML_MaxToolCallsKeyPrecedence(t *testing.T) {
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, ".deepai", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(agentsDir, "both-keys.yaml"), []byte(
		"name: Both\nmax_turns: 7\nmax_tool_calls: 11\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadAgentYAML("both-keys", dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.MaxToolCalls != 11 {
		t.Errorf("MaxToolCalls = %d, want 11 (max_tool_calls wins over legacy max_turns)", cfg.MaxToolCalls)
	}
	if !cfg.maxToolCallsSet {
		t.Error("maxToolCallsSet = false, want true (explicit key)")
	}
}

func TestSelectSubagentTools_LegacyAliasesRespectRegisteredTools(t *testing.T) {
	baseTools := []models.Tool{
		{Name: "read_file"},
		{Name: "glob"},
		{Name: "grep"},
	}
	// Legacy list_dir / find fall back to glob when no literal tool exists.
	got, err := selectSubagentTools(baseTools, []string{"list_dir", "find"})
	if err != nil {
		t.Fatalf("selectSubagentTools legacy fallback: %v", err)
	}
	if len(got) != 1 || got[0].Name != "glob" {
		t.Fatalf("got = %+v, want [glob]", got)
	}

	// When an MCP/custom tool literally named list_dir is registered, allowlist
	// selects it directly without rewriting it to glob.
	withMCP := append([]models.Tool{{Name: "list_dir", Groups: []string{"mcp"}}}, baseTools...)
	got, err = selectSubagentTools(withMCP, []string{"list_dir"})
	if err != nil {
		t.Fatalf("selectSubagentTools registered list_dir: %v", err)
	}
	if len(got) != 1 || got[0].Name != "list_dir" {
		t.Fatalf("got = %+v, want literal [list_dir]", got)
	}
}
