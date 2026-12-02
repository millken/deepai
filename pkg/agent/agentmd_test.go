package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeAgentMD(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestParseAgentMarkdown_Full(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviewer.md")
	writeAgentMD(t, path, `---
name: code-reviewer
description: Reviews code changes.
tools: Read, Grep, Bash
model: sonnet
---
You are a senior code reviewer.
Focus on quality and security.`)
	cfg, err := ParseAgentMarkdown(path)
	if err != nil {
		t.Fatalf("ParseAgentMarkdown: %v", err)
	}
	if cfg.Type != "code-reviewer" || cfg.Name != "code-reviewer" {
		t.Fatalf("name fields: %+v", cfg)
	}
	if cfg.Description != "Reviews code changes." {
		t.Fatalf("description: %q", cfg.Description)
	}
	if cfg.SystemPrompt != "You are a senior code reviewer.\nFocus on quality and security." {
		t.Fatalf("system prompt: %q", cfg.SystemPrompt)
	}
	// The model alias is honored, same as an agent YAML's `model:` key — the
	// subagent executor resolves AgentTypeConfig.Model against the model
	// registry (pkg/agent/subagent.go), so dropping it here would leave
	// MD-defined agents (all Claude-plugin agents included) unable to pin a
	// model while YAML-defined ones can.
	if cfg.Model != "sonnet" {
		t.Fatalf("model = %q, want sonnet", cfg.Model)
	}
	// Claude tool names mapped to deepai names.
	want := []string{"read_file", "grep", "bash"}
	if len(cfg.DefaultTools) != len(want) {
		t.Fatalf("tools: %v", cfg.DefaultTools)
	}
	for i, w := range want {
		if cfg.DefaultTools[i] != w {
			t.Fatalf("tool[%d] = %q, want %q (full: %v)", i, cfg.DefaultTools[i], w, cfg.DefaultTools)
		}
	}
}

func TestParseAgentMarkdown_NameFallback(t *testing.T) {
	// Missing name → filename stem is used as type/name (compat fallback).
	path := filepath.Join(t.TempDir(), "lint-runner.md")
	writeAgentMD(t, path, "---\ndescription: lint\n---\nlint things")
	cfg, err := ParseAgentMarkdown(path)
	if err != nil {
		t.Fatalf("ParseAgentMarkdown: %v", err)
	}
	if cfg.Type != "lint-runner" || cfg.Name != "lint-runner" {
		t.Fatalf("expected filename-stem fallback, got %+v", cfg)
	}
}

// TestParseAgentMarkdown_Skills is the RED test for M5-1 §2.4: an agent MD's
// `skills:` frontmatter key (a YAML list, aligned with Claude Code's own
// `skills:` key name — unlike `tools:`, which stays the space/comma-separated
// string style this file already uses) must load into
// AgentTypeConfig.Skills.
func TestParseAgentMarkdown_Skills(t *testing.T) {
	path := filepath.Join(t.TempDir(), "role-architect.md")
	writeAgentMD(t, path, `---
name: role-architect
description: Architect with a playbook.
skills:
  - role-architect
  - golang
---
You are an architect.`)
	cfg, err := ParseAgentMarkdown(path)
	if err != nil {
		t.Fatalf("ParseAgentMarkdown: %v", err)
	}
	want := []string{"role-architect", "golang"}
	if len(cfg.Skills) != len(want) {
		t.Fatalf("Skills = %v, want %v", cfg.Skills, want)
	}
	for i, w := range want {
		if cfg.Skills[i] != w {
			t.Fatalf("Skills[%d] = %q, want %q", i, cfg.Skills[i], w)
		}
	}
}

// TestParseAgentMarkdown_NoSkillsIsNil ensures the common case (no `skills:`
// key at all) leaves Skills nil rather than an empty-but-non-nil slice,
// matching mergeConfig's "only a non-empty override wins" contract.
func TestParseAgentMarkdown_NoSkillsIsNil(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plain.md")
	writeAgentMD(t, path, "---\nname: plain\n---\nBody.")
	cfg, err := ParseAgentMarkdown(path)
	if err != nil {
		t.Fatalf("ParseAgentMarkdown: %v", err)
	}
	if cfg.Skills != nil {
		t.Fatalf("Skills = %v, want nil", cfg.Skills)
	}
}

func TestMapClaudeTools_Passthrough(t *testing.T) {
	// Unknown names pass through unchanged (allows already-deepai names).
	got := mapClaudeTools("Read, bash, custom-tool")
	want := []string{"read_file", "bash", "custom-tool"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i, w := range want {
		if got[i] != w {
			t.Fatalf("got[%d]=%q want %q", i, got[i], w)
		}
	}
	if mapClaudeTools("") != nil {
		t.Fatalf("empty tools → nil")
	}
}

func TestEnumerateAgents_ProjectYAMLOverMDConsistentWithResolve(t *testing.T) {
	// A project type with BOTH foo.yaml and foo.md: advertising must show the
	// YAML description (what execution resolves to), not the .md's.
	workDir := t.TempDir()
	agentsDir := filepath.Join(workDir, ".deepai", "agents")
	writeAgentMD(t, filepath.Join(agentsDir, "foo.md"),
		"---\nname: foo\ndescription: FROM MD\n---\nmd prompt")
	if err := os.WriteFile(filepath.Join(agentsDir, "foo.yaml"),
		[]byte("type: foo\ndescription: FROM YAML\nsystem_prompt: yaml prompt\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	agents := EnumerateAgents(workDir, nil)
	var advertised string
	for _, a := range agents {
		if a.Type == "foo" {
			advertised = a.Description
		}
	}
	if advertised != "FROM YAML" {
		t.Fatalf("advertised description = %q, want FROM YAML (yaml wins over md)", advertised)
	}
	// And execution must agree — resolve("foo") uses the yaml.
	cfg := resolveAgentTypeConfigWithPlugins("foo", workDir, nil)
	if cfg.Description != "FROM YAML" {
		t.Fatalf("resolve description = %q, want FROM YAML", cfg.Description)
	}
	if advertised != cfg.Description {
		t.Fatalf("advertising (%q) != execution (%q)", advertised, cfg.Description)
	}
}

func TestEnumerateAgents_ProjectPluginBuiltin(t *testing.T) {
	workDir := t.TempDir()
	// Project agent "shared" + "proj-only".
	writeAgentMD(t, filepath.Join(workDir, ".deepai", "agents", "shared.md"),
		"---\nname: shared\ndescription: from project\n---\np")
	writeAgentMD(t, filepath.Join(workDir, ".deepai", "agents", "proj-only.md"),
		"---\nname: proj-only\ndescription: project only\n---\np")
	// Plugin agent "shared" (collides; project must win) + "plug-only".
	plugA := t.TempDir()
	writeAgentMD(t, filepath.Join(plugA, "shared.md"),
		"---\nname: shared\ndescription: from plugin A\n---\np")
	writeAgentMD(t, filepath.Join(plugA, "plug-only.md"),
		"---\nname: plug-only\ndescription: plugin only\n---\np")

	agents := EnumerateAgents(workDir, []string{plugA})
	byType := map[AgentType]string{}
	for _, a := range agents {
		byType[a.Type] = a.Description
	}
	if byType["shared"] != "from project" {
		t.Fatalf("project must win over plugin for shared; got %q", byType["shared"])
	}
	if byType["proj-only"] != "project only" {
		t.Fatalf("missing/wrong proj-only: %q", byType["proj-only"])
	}
	if byType["plug-only"] != "plugin only" {
		t.Fatalf("missing/wrong plug-only: %q", byType["plug-only"])
	}
	if _, ok := byType[AgentTypeGeneral]; !ok {
		t.Fatalf("builtin general-purpose must be advertised; have %v", byType)
	}
}

func TestEnumerateAgents_PluginOrderDeterminesWinner(t *testing.T) {
	// Two plugins both define "dup"; the FIRST in pluginAgentDirs wins (and the
	// same order is used by resolve, so advertising==execution).
	plugA := t.TempDir()
	plugB := t.TempDir()
	writeAgentMD(t, filepath.Join(plugA, "dup.md"), "---\nname: dup\ndescription: A\n---\np")
	writeAgentMD(t, filepath.Join(plugB, "dup.md"), "---\nname: dup\ndescription: B\n---\np")
	_ = plugB // keep
	agents := EnumerateAgents("", []string{plugA, plugB})
	for _, a := range agents {
		if a.Type == "dup" && a.Description != "A" {
			t.Fatalf("first plugin should win; got %q", a.Description)
		}
	}
}

func TestResolveAgentTypeConfigWithPlugins(t *testing.T) {
	workDir := t.TempDir()
	plug := t.TempDir()
	// Project defines "a"; plugin defines "b"; neither defines "general-purpose".
	writeAgentMD(t, filepath.Join(workDir, ".deepai", "agents", "a.md"),
		"---\nname: a\ndescription: proj a\n---\nproject prompt A")
	writeAgentMD(t, filepath.Join(plug, "b.md"),
		"---\nname: b\ndescription: plug b\n---\nplugin prompt B")

	// Plugin agent resolves to its own config (not general fallback).
	cfgB := resolveAgentTypeConfigWithPlugins("b", workDir, []string{plug})
	if cfgB.SystemPrompt != "plugin prompt B" {
		t.Fatalf("plugin agent b should resolve to plugin prompt; got %q", cfgB.SystemPrompt)
	}
	// Project agent resolves.
	cfgA := resolveAgentTypeConfigWithPlugins("a", workDir, []string{plug})
	if cfgA.SystemPrompt != "project prompt A" {
		t.Fatalf("project agent a should resolve; got %q", cfgA.SystemPrompt)
	}
	// Project beats plugin for a name only in plugin? Test project-over-plugin:
	// put "c" in both; project wins.
	writeAgentMD(t, filepath.Join(workDir, ".deepai", "agents", "c.md"),
		"---\nname: c\ndescription: proj\n---\nPROJECT C")
	writeAgentMD(t, filepath.Join(plug, "c.md"),
		"---\nname: c\ndescription: plug\n---\nPLUGIN C")
	cfgC := resolveAgentTypeConfigWithPlugins("c", workDir, []string{plug})
	if cfgC.SystemPrompt != "PROJECT C" {
		t.Fatalf("project must beat plugin; got %q", cfgC.SystemPrompt)
	}
	// Unknown type → general builtin fallback.
	cfgUnk := resolveAgentTypeConfigWithPlugins("nope-not-real", workDir, []string{plug})
	if cfgUnk.Type != AgentTypeGeneral {
		t.Fatalf("unknown should fall back to general; got %q", cfgUnk.Type)
	}
}

// TestEnumerateAgentsReported_ProjectYAMLParseError: a syntactically invalid
// project YAML must surface exactly one warning, and the type must still be
// listed (resolution falls back to builtin/general, execution is unchanged).
func TestEnumerateAgentsReported_ProjectYAMLParseError(t *testing.T) {
	workDir := t.TempDir()
	agentsDir := filepath.Join(workDir, ".deepai", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	badYAML := filepath.Join(agentsDir, "broken.yaml")
	if err := os.WriteFile(badYAML, []byte("type: [unterminated\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	agents, warnings := EnumerateAgentsReported(workDir, nil)
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly 1", warnings)
	}
	if !strings.Contains(warnings[0], "broken.yaml") {
		t.Errorf("warning = %q, want mention of broken.yaml", warnings[0])
	}
	// M1-final Minor #5: loadAgentYAML's error already embeds the path
	// ("parse agent yaml <path>: ..."); the Reported-path wrapper must not
	// prepend the SAME path a second time.
	if n := strings.Count(warnings[0], "broken.yaml"); n != 1 {
		t.Errorf("warning = %q, want broken.yaml mentioned exactly once, got %d times (path double-prefixed)", warnings[0], n)
	}
	var listed bool
	for _, a := range agents {
		if a.Type == "broken" {
			listed = true
		}
	}
	if !listed {
		t.Errorf("expected type %q still listed (fallback to builtin/general)", "broken")
	}
}

// TestEnumerateAgentsReported_SystemPromptFileEscapeNamesYAMLPath is the RED
// test for the coordinator review LOW-MEDIUM finding: loadAgentYAML's
// system_prompt_file error family ("prompt file escapes agents directory",
// "resolve prompt file path", "resolve agents dir", "read prompt file") does
// NOT embed the declaring agent yaml's own path — only the (relative or
// resolved prompt) path. Item 3a's fix (drop the Reported-path wrapper
// unconditionally, since loadAgentYAML/loadAgentMDFileReported errors
// "always" embed the path) was too broad: for this error family the
// warning silently stops naming the yaml file that declared the escaping
// system_prompt_file — a security-relevant regression, since an operator
// auditing a path-traversal warning needs to know WHICH file to fix.
func TestEnumerateAgentsReported_SystemPromptFileEscapeNamesYAMLPath(t *testing.T) {
	workDir := t.TempDir()
	agentsDir := filepath.Join(workDir, ".deepai", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	escYAML := filepath.Join(agentsDir, "esc.yaml")
	if err := os.WriteFile(escYAML, []byte("type: esc\nsystem_prompt_file: ../../x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, warnings := EnumerateAgentsReported(workDir, nil)
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly 1", warnings)
	}
	if n := strings.Count(warnings[0], escYAML); n != 1 {
		t.Errorf("warning = %q, want the declaring yaml path %q mentioned exactly once, got %d times", warnings[0], escYAML, n)
	}
	if !strings.Contains(warnings[0], "escapes agents directory") {
		t.Errorf("warning = %q, want mention of the escape reason", warnings[0])
	}
}

// TestEnumerateAgentsReported_ProjectMDParseError: a project .md with a
// malformed frontmatter block (missing closing delimiter) must surface
// exactly one warning.
func TestEnumerateAgentsReported_ProjectMDParseError(t *testing.T) {
	workDir := t.TempDir()
	writeAgentMD(t, filepath.Join(workDir, ".deepai", "agents", "brokenmd.md"),
		"---\nname: brokenmd\nno closing delimiter here")

	agents, warnings := EnumerateAgentsReported(workDir, nil)
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly 1", warnings)
	}
	if !strings.Contains(warnings[0], "brokenmd.md") {
		t.Errorf("warning = %q, want mention of brokenmd.md", warnings[0])
	}
	if n := strings.Count(warnings[0], "brokenmd.md"); n != 1 {
		t.Errorf("warning = %q, want brokenmd.md mentioned exactly once, got %d times (path double-prefixed)", warnings[0], n)
	}
	var listed bool
	for _, a := range agents {
		if a.Type == "brokenmd" {
			listed = true
		}
	}
	if !listed {
		t.Errorf("expected type %q still listed (fallback to builtin/general)", "brokenmd")
	}
}

// TestEnumerateAgentsReported_PluginMDParseError: a plugin-bundled .md with
// malformed frontmatter must surface exactly one warning.
func TestEnumerateAgentsReported_PluginMDParseError(t *testing.T) {
	plug := t.TempDir()
	writeAgentMD(t, filepath.Join(plug, "brokenplug.md"),
		"---\nname: brokenplug\nno closing delimiter here")

	agents, warnings := EnumerateAgentsReported("", []string{plug})
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly 1", warnings)
	}
	if !strings.Contains(warnings[0], "brokenplug.md") {
		t.Errorf("warning = %q, want mention of brokenplug.md", warnings[0])
	}
	if n := strings.Count(warnings[0], "brokenplug.md"); n != 1 {
		t.Errorf("warning = %q, want brokenplug.md mentioned exactly once, got %d times (path double-prefixed)", warnings[0], n)
	}
	var listed bool
	for _, a := range agents {
		if a.Type == "brokenplug" {
			listed = true
		}
	}
	if !listed {
		t.Errorf("expected type %q still listed (fallback to builtin/general)", "brokenplug")
	}
}

// TestEnumerateAgentsReported_UnsafeStemNameRejected: a stem collected from
// the agents directory that fails validateSafeName (contains "..") must
// surface as a warning, not be silently dropped. Before this fix,
// resolveAgentTypeConfigWithPluginsReported's `if err == nil` guard discarded
// the validateSafeName error entirely, so a hostile/malformed stem produced
// no problems entry and no startup warning at all — the type still fell back
// to builtin/general (safe), but the operator never learned why their file
// was ignored.
func TestEnumerateAgentsReported_UnsafeStemNameRejected(t *testing.T) {
	workDir := t.TempDir()
	agentsDir := filepath.Join(workDir, ".deepai", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// ".." is a legal filename substring (only the exact components "." and
	// ".." are special to the filesystem), so this file is real and gets
	// picked up by collectStems as the stem "..evil".
	unsafe := filepath.Join(agentsDir, "..evil.yaml")
	if err := os.WriteFile(unsafe, []byte("description: hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, warnings := EnumerateAgentsReported(workDir, nil)
	found := false
	for _, w := range warnings {
		if strings.Contains(w, "..evil") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("warnings = %v, want one naming the rejected stem %q", warnings, "..evil")
	}
}

// TestEnumerateAgentsReported_ShadowedBrokenMDWarns is the RED test for
// M1-final Minor #6: a valid foo.yaml resolves cleanly (yaml wins over md by
// priority), but a broken foo.md sitting right beside it is never even
// attempted by resolveAgentTypeConfigWithPluginsReported (it returns as soon
// as the yaml source succeeds) — so the broken file is silently ignored
// forever, with no warning anywhere. The Reported ENUMERATION path (this
// function) must additionally attempt-parse lower-priority shadowed sources
// for stems that already resolved, and surface a warning naming both the
// broken file and the source that shadows it. Execution-path resolution
// (resolveAgentTypeConfigWithPlugins) must stay first-win with no extra I/O —
// this test only exercises the enumeration path.
func TestEnumerateAgentsReported_ShadowedBrokenMDWarns(t *testing.T) {
	workDir := t.TempDir()
	agentsDir := filepath.Join(workDir, ".deepai", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "foo.yaml"), []byte("description: valid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeAgentMD(t, filepath.Join(agentsDir, "foo.md"), "---\nname: foo\nno closing delimiter here")

	// Resolution itself must still win from the valid yaml.
	cfg := resolveAgentTypeConfigWithPlugins("foo", workDir, nil)
	if cfg.Description != "valid" {
		t.Fatalf("resolution must still prefer the valid yaml; got %+v", cfg)
	}

	agents, warnings := EnumerateAgentsReported(workDir, nil)
	var listed bool
	for _, a := range agents {
		if a.Type == "foo" && a.Description == "valid" {
			listed = true
		}
	}
	if !listed {
		t.Fatalf("expected type %q listed with the yaml's description; agents=%+v", "foo", agents)
	}

	found := false
	for _, w := range warnings {
		if strings.Contains(w, "foo.md") && strings.Contains(w, "shadowed") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %v, want one about foo.md being shadowed and failing to parse", warnings)
	}
}

// TestEnumerateAgents_StillDiscardsWarnings: EnumerateAgents is a thin
// wrapper — it must still resolve and list types even when a warning would
// have been produced, just without surfacing it.
func TestEnumerateAgents_StillDiscardsWarnings(t *testing.T) {
	workDir := t.TempDir()
	agentsDir := filepath.Join(workDir, ".deepai", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "broken2.yaml"), []byte("type: [unterminated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	agents := EnumerateAgents(workDir, nil)
	var listed bool
	for _, a := range agents {
		if a.Type == "broken2" {
			listed = true
		}
	}
	if !listed {
		t.Errorf("expected type %q still listed", "broken2")
	}
}

func TestEnumerateAgents_OmitsInternalGateReviewers(t *testing.T) {
	agents := EnumerateAgents("", nil)
	byType := map[AgentType]bool{}
	for _, a := range agents {
		byType[a.Type] = true
	}
	for _, internal := range []AgentType{AgentTypeCorrectnessReviewer, AgentTypeDesignReviewer} {
		if byType[internal] {
			t.Errorf("EnumerateAgents advertised internal gate profile %q in public catalog", internal)
		}
	}
	// Internal gate profiles must still resolve when dispatched directly by
	// pkg/chat's review/design gates.
	for _, internal := range []AgentType{AgentTypeCorrectnessReviewer, AgentTypeDesignReviewer} {
		cfg, _, ok := resolveAgentTypeConfigResolved(internal, "", nil)
		if !ok || cfg.Type != internal {
			t.Errorf("resolveAgentTypeConfigResolved(%q) = (%q, ok=%v), want resolved gate profile", internal, cfg.Type, ok)
		}
	}
}
