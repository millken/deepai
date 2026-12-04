package skill

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestRegistry_LoadFromDir(t *testing.T) {
	dir := t.TempDir()

	createSkillDir(t, filepath.Join(dir, "code-review"), "code-review", "Code review skill")
	createSkillDir(t, filepath.Join(dir, "deploy"), "deploy", "Deploy skill")
	os.MkdirAll(filepath.Join(dir, "not-a-skill"), 0755)

	reg := NewRegistry()
	if err := reg.LoadFromDir(dir); err != nil {
		t.Fatal(err)
	}

	if reg.Count() != 2 {
		t.Errorf("Count = %d, want 2", reg.Count())
	}

	if s := reg.Get("code-review"); s == nil || s.Meta.Description != "Code review skill" {
		t.Error("code-review skill not found or wrong description")
	}

	if s := reg.Get("deploy"); s == nil || s.Meta.Description != "Deploy skill" {
		t.Error("deploy skill not found or wrong description")
	}
}

func TestRegistry_ResolveCommand(t *testing.T) {
	dir := t.TempDir()
	createSkillDir(t, filepath.Join(dir, "fix-issue"), "fix-issue", "Fix GitHub issue")
	hiddenDir := filepath.Join(dir, "bg-only")
	os.MkdirAll(hiddenDir, 0755)
	if err := os.WriteFile(filepath.Join(hiddenDir, "SKILL.md"), []byte("---\nname: bg-only\ndescription: Background\nuser-invocable: false\n---\n\nBody.\n"), 0644); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	reg.LoadFromDir(dir)

	tests := []struct {
		input    string
		wantName string
		wantArgs string
		wantOK   bool
	}{
		{"/fix-issue 123", "fix-issue", "123", true},
		{"/fix-issue", "fix-issue", "", true},
		{"/bg-only", "", "", false},
		{"/nonexistent", "", "", false},
		{"fix-issue 123", "", "", false},
		{"", "", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			name, args, ok := reg.ResolveCommand(tt.input)
			if ok != tt.wantOK {
				t.Errorf("ok = %v, want %v", ok, tt.wantOK)
			}
			if name != tt.wantName {
				t.Errorf("name = %q, want %q", name, tt.wantName)
			}
			if args != tt.wantArgs {
				t.Errorf("args = %q, want %q", args, tt.wantArgs)
			}
		})
	}
}

func TestRegistry_Descriptions(t *testing.T) {
	dir := t.TempDir()
	createSkillDir(t, filepath.Join(dir, "auto-skill"), "auto-skill", "Auto-invoked skill", false)
	createSkillDir(t, filepath.Join(dir, "manual-skill"), "manual-skill", "Manual only skill", true)

	reg := NewRegistry()
	reg.LoadFromDir(dir)

	desc := reg.Descriptions()

	if !strings.Contains(desc, "/auto-skill") {
		t.Error("auto-skill missing from descriptions")
	}
	if strings.Contains(desc, "/manual-skill") {
		t.Error("manual-skill should not appear in descriptions")
	}
	if !strings.Contains(desc, "("+filepath.Join(dir, "auto-skill")+")") {
		t.Error("catalog entry should carry the skill directory")
	}
}

// TestDescriptionsForAgent_EmptyAfterFilterReturnsEmptyString is the RED test
// for the post-review low-priority fix: describeSkills always writes the
// "Available skills:" header before checking whether any skill actually
// passed the include filter, so DescriptionsForAgent could return a
// header-only string with zero entries — which pkg/agent/subagent.go's `if
// desc != ""` check can never catch (a non-empty header always passes),
// injecting a useless "Available skills (use the matching skill when the
// user request fits):" block with nothing under it. Descriptions() and
// DescriptionsFiltered() keep their existing behavior (this fix is scoped to
// DescriptionsForAgent only, which is new in M5-1).
func TestDescriptionsForAgent_EmptyAfterFilterReturnsEmptyString(t *testing.T) {
	reg := NewRegistry()
	reg.skills = map[string]*Skill{
		"other-fork": {Meta: Frontmatter{
			Name:        "other-fork",
			Description: "bound to a different agent",
			Context:     "fork",
			Agent:       "other-role",
		}},
	}

	desc := reg.DescriptionsForAgent("custom-role")
	if desc != "" {
		t.Fatalf("DescriptionsForAgent() = %q, want \"\" (every skill was filtered out)", desc)
	}
}

// TestDescriptionsFiltered_SanitizesBlankLinesInDescription is the RED test
// for M4-3 review r2 F2-a: a SKILL.md YAML frontmatter description can be a
// block scalar containing a blank line (e.g. a wrapped paragraph). Rendered
// verbatim, that blank line becomes a literal "\n\n" inside the catalog
// entry — indistinguishable, to pkg/agent's react.go removeSkillDescriptions
// (which ends the catalog block at the FIRST "\n\n" after the marker, since
// that is where AppendSystemPrompt's own section separator normally lives),
// from the boundary between the catalog and whatever was appended after it.
// A multi-line description therefore truncates the strip early, leaking the
// rest of the catalog (and any content the model appended after it) into
// the system prompt indefinitely once a skill is loaded and carried
// (M4-3). Fix (this test targets it directly, at the source): sanitize each
// description the same way pkg/agent's renderDelegationPrompt already
// sanitizes agent descriptions — trim, then collapse newlines to spaces —
// so the rendered catalog can never contain an embedded blank line.
func TestDescriptionsFiltered_SanitizesBlankLinesInDescription(t *testing.T) {
	reg := NewRegistry()
	reg.skills = map[string]*Skill{
		"one": {Meta: Frontmatter{
			Name:        "one",
			Description: "does one thing.\n\ncontinued description line",
		}},
		"two": {Meta: Frontmatter{
			Name:        "two",
			Description: "does two things",
		}},
	}

	desc := reg.Descriptions()

	if strings.Contains(desc, "\n\n") {
		t.Fatalf("rendered catalog contains a blank line — react.go's removeSkillDescriptions would "+
			"mistake it for the catalog's end boundary and leak the rest of the catalog into the system "+
			"prompt (review r2 F2-a), got: %q", desc)
	}
	// ReplaceAll("\n", " ") (matching renderDelegationPrompt's exact
	// approach) turns the description's blank line ("\n\n") into two
	// spaces, not one — checking for the collapsed prefix/suffix (rather
	// than asserting exact single-space spacing) avoids over-specifying
	// that incidental detail.
	if !strings.Contains(desc, "- /one: does one thing.") || !strings.Contains(desc, "continued description line") {
		t.Fatalf("expected the multi-line description collapsed onto one line, got: %q", desc)
	}
	if !strings.Contains(desc, "- /two: does two things") {
		t.Fatalf("expected the single-line description unaffected, got: %q", desc)
	}
}

func TestRegistry_AvailableNames(t *testing.T) {
	dir := t.TempDir()
	createSkillDir(t, filepath.Join(dir, "aaa"), "aaa", "First")
	createSkillDir(t, filepath.Join(dir, "zzz"), "zzz", "Last")
	createSkillDir(t, filepath.Join(dir, "mmm"), "mmm", "Middle")

	reg := NewRegistry()
	reg.LoadFromDir(dir)

	names := reg.AvailableNames()
	if len(names) != 3 {
		t.Fatalf("len = %d, want 3", len(names))
	}
	if names[0] != "aaa" || names[1] != "mmm" || names[2] != "zzz" {
		t.Errorf("names = %v, want [aaa mmm zzz]", names)
	}
}

func TestRegistry_Reload(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "test-skill")
	createSkillDir(t, skillDir, "test-skill", "Original description")

	reg := NewRegistry()
	reg.LoadFromDir(dir)

	if s := reg.Get("test-skill"); s.Meta.Description != "Original description" {
		t.Fatal("initial load failed")
	}

	createSkillDir(t, skillDir, "test-skill", "Updated description")
	if err := os.Chtimes(filepath.Join(skillDir, "SKILL.md"), time.Now().Add(time.Second), time.Now().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}

	if err := reg.Reload("test-skill"); err != nil {
		t.Fatal(err)
	}

	if s := reg.Get("test-skill"); s.Meta.Description != "Updated description" {
		t.Errorf("after reload: Description = %q, want %q", s.Meta.Description, "Updated description")
	}
}

func TestRegistry_LoadBody(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "test-skill")
	createSkillDir(t, skillDir, "test-skill", "Test skill")

	reg := NewRegistry()
	reg.LoadFromDir(dir)

	skill := reg.Get("test-skill")
	if skill.Loaded || skill.Body != "" {
		t.Fatal("skill should not be loaded initially")
	}

	body, err := reg.LoadBody("test-skill")
	if err != nil {
		t.Fatal(err)
	}
	if body == "" || !strings.Contains(body, "Some body content") {
		t.Fatal("body should be loaded")
	}

	skill = reg.Get("test-skill")
	if !skill.Loaded || skill.Body != body {
		t.Error("body should be cached")
	}

	body2, _ := reg.LoadBody("test-skill")
	if body2 != body {
		t.Error("second LoadBody should return cached")
	}

	_, err = reg.LoadBody("nonexistent")
	if err == nil {
		t.Error("expected error for non-existent skill")
	}
}

func TestRegistry_Unload(t *testing.T) {
	dir := t.TempDir()
	createSkillDir(t, filepath.Join(dir, "temp"), "temp", "Temporary")

	reg := NewRegistry()
	reg.LoadFromDir(dir)
	reg.Unload("temp")

	if reg.Count() != 0 {
		t.Error("expected 0 skills after unload")
	}
}

func TestRegistry_List(t *testing.T) {
	dir := t.TempDir()
	createSkillDir(t, filepath.Join(dir, "b"), "b-skill", "B")
	createSkillDir(t, filepath.Join(dir, "a"), "a-skill", "A")

	reg := NewRegistry()
	reg.LoadFromDir(dir)

	skills := reg.List()
	if len(skills) != 2 || skills[0].Meta.Name != "a-skill" || skills[1].Meta.Name != "b-skill" {
		t.Error("skills not sorted by name")
	}
}

// ---------------------------------------------------------------------------
// Feature 1: Description Refresh
// ---------------------------------------------------------------------------

func TestDescriptions_AutoRefresh(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "refresh-test")
	createSkillDir(t, skillDir, "refresh-test", "Original")

	reg := NewRegistry().WithRefreshInterval(50 * time.Millisecond)
	reg.LoadFromDir(dir)

	desc1 := reg.Descriptions()
	if !strings.Contains(desc1, "Original") {
		t.Fatal("initial description should contain Original")
	}

	// Modify and wait for refresh
	createSkillDir(t, skillDir, "refresh-test", "Updated")
	if err := os.Chtimes(filepath.Join(skillDir, "SKILL.md"), time.Now().Add(time.Second), time.Now().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)

	desc2 := reg.Descriptions()
	if !strings.Contains(desc2, "Updated") {
		t.Error("description should auto-refresh after interval")
	}
}

func TestRefreshDescriptions_Explicit(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "explicit-test")
	createSkillDir(t, skillDir, "explicit-test", "Before")

	reg := NewRegistry()
	reg.LoadFromDir(dir)

	reg.RefreshDescriptions()
	createSkillDir(t, skillDir, "explicit-test", "After")
	if err := os.Chtimes(filepath.Join(skillDir, "SKILL.md"), time.Now().Add(time.Second), time.Now().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}

	desc := reg.Descriptions()
	if !strings.Contains(desc, "After") {
		t.Error("description should refresh after explicit RefreshDescriptions")
	}
}

// ---------------------------------------------------------------------------
// Feature 2: Multi-Storage Locations
// ---------------------------------------------------------------------------

func TestLoadAll_ProjectOverridesGlobal(t *testing.T) {
	globalDir := t.TempDir()
	projectDir := t.TempDir()
	createSkillDir(t, filepath.Join(globalDir, ".deepai", "skills", "my-skill"), "my-skill", "Global version")
	createSkillDir(t, filepath.Join(projectDir, ".deepai", "skills", "my-skill"), "my-skill", "Project version")

	// The global layer reads os.UserHomeDir() (i.e. $HOME on unix), so point
	// it at globalDir itself — otherwise "Global version" is never loaded
	// and the assertion below passes for the wrong reason (global simply
	// wasn't read), proving nothing about project-over-global priority.
	t.Setenv("HOME", globalDir)

	reg := NewRegistry()
	reg.LoadAll(projectDir, nil)

	s := reg.Get("my-skill")
	if s == nil {
		t.Fatal("skill not found")
	}
	if s.Meta.Description != "Project version" {
		t.Errorf("project should override global, got %q", s.Meta.Description)
	}
	if s.Source != "project" {
		t.Errorf("source = %q, want %q", s.Source, "project")
	}
}

func TestLoadAll_ProjectOverridesPluginAndPluginOverridesGlobal(t *testing.T) {
	globalDir := t.TempDir()
	projectDir := t.TempDir()
	pluginDir := t.TempDir()
	t.Setenv("HOME", globalDir)

	createSkillDir(t, filepath.Join(globalDir, ".deepai", "skills", "my-skill"), "my-skill", "Global version")
	createSkillDir(t, filepath.Join(pluginDir, "skills", "my-skill"), "my-skill", "Plugin version")
	createSkillDir(t, filepath.Join(projectDir, ".deepai", "skills", "my-skill"), "my-skill", "Project version")

	createSkillDir(t, filepath.Join(globalDir, ".deepai", "skills", "plugin-wins"), "plugin-wins", "Global fallback")
	createSkillDir(t, filepath.Join(pluginDir, "skills", "plugin-wins"), "plugin-wins", "Plugin override")
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), []byte(`{"name":"code-review"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	reg.LoadAll(projectDir, []string{pluginDir})

	s := reg.Get("my-skill")
	if s == nil {
		t.Fatal("my-skill not found")
	}
	if s.Meta.Description != "Project version" || s.Source != "project" || s.Plugin != "" {
		t.Errorf("project should override plugin and global, got desc=%q source=%q plugin=%q", s.Meta.Description, s.Source, s.Plugin)
	}
	if got := s.UsageLabel(); got != "my-skill" {
		t.Errorf("project override UsageLabel() = %q, want %q", got, "my-skill")
	}

	p := reg.Get("plugin-wins")
	if p == nil {
		t.Fatal("plugin-wins not found")
	}
	if p.Meta.Description != "Plugin override" || p.Source != "plugin" || p.Plugin != "code-review" {
		t.Errorf("plugin should override global, got desc=%q source=%q plugin=%q", p.Meta.Description, p.Source, p.Plugin)
	}
	if got := p.UsageLabel(); got != "plugin-wins (plugin: code-review)" {
		t.Errorf("plugin UsageLabel() = %q, want %q", got, "plugin-wins (plugin: code-review)")
	}
}

func TestLoadAll_NonexistentDirs(t *testing.T) {
	isolateGlobalSkills(t)
	reg := NewRegistry()
	// Should not error on non-existent dirs
	err := reg.LoadAll("/nonexistent/project", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reg.Count() != 0 {
		t.Error("no skills should be loaded")
	}
}

// ---------------------------------------------------------------------------
// Feature 3: Paths Auto-Activation
// ---------------------------------------------------------------------------

func TestMatchPaths(t *testing.T) {
	dir := t.TempDir()
	createSkillDirWithPaths(t, filepath.Join(dir, "go-skill"), "go-skill", "Go files skill", "*.go")
	createSkillDirWithPaths(t, filepath.Join(dir, "readme-skill"), "readme-skill", "Readme skill", "**/*.md")
	createSkillDir(t, filepath.Join(dir, "always-skill"), "always-skill", "Always active")

	reg := NewRegistry()
	reg.LoadFromDir(dir)

	matched := reg.MatchPaths("src/main.go")
	if len(matched) != 1 || matched[0].Meta.Name != "go-skill" {
		t.Errorf("expected go-skill, got %v", namesOf(matched))
	}

	matched = reg.MatchPaths("docs/readme.md")
	if len(matched) != 1 || matched[0].Meta.Name != "readme-skill" {
		t.Errorf("expected readme-skill, got %v", namesOf(matched))
	}

	// No paths skill excluded from MatchPaths
	matched = reg.MatchPaths("anything")
	if len(matched) != 0 {
		t.Errorf("skills with empty paths should not appear in MatchPaths, got %v", namesOf(matched))
	}
}

func TestDescriptionsFiltered(t *testing.T) {
	dir := t.TempDir()
	createSkillDirWithPaths(t, filepath.Join(dir, "go-skill"), "go-skill", "Go files", "*.go")
	createSkillDir(t, filepath.Join(dir, "any-skill"), "any-skill", "Any file")

	reg := NewRegistry()
	reg.LoadFromDir(dir)

	// Empty path = all skills
	desc := reg.DescriptionsFiltered("")
	if !strings.Contains(desc, "/go-skill") || !strings.Contains(desc, "/any-skill") {
		t.Error("empty filter should include all skills")
	}

	// Filtered by path — skills with empty Paths are always active
	desc = reg.DescriptionsFiltered("src/main.go")
	if !strings.Contains(desc, "/go-skill") {
		t.Error("go-skill should appear for .go files")
	}
	if !strings.Contains(desc, "/any-skill") {
		t.Error("any-skill has no paths constraint, should always appear")
	}
}

// ---------------------------------------------------------------------------
// Feature 4: Monorepo Nested Discovery
// ---------------------------------------------------------------------------

func TestDiscoverNested_FindsSkills(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "pkg", "auth")
	os.MkdirAll(subDir, 0755)
	createSkillDir(t, filepath.Join(subDir, ".deepai", "skills", "auth-convention"), "auth-convention", "Auth conventions")

	reg := NewRegistry()
	reg.LoadFromDir(dir)

	filePath := filepath.Join(subDir, "handler.go")
	err := reg.DiscoverNested(dir, filePath)
	if err != nil {
		t.Fatal(err)
	}

	nested := reg.MatchNested(filePath)
	if len(nested) != 1 {
		t.Fatalf("expected 1 nested skill, got %d", len(nested))
	}
	if nested[0].Meta.Name != "auth-convention" {
		t.Errorf("expected auth-convention, got %q", nested[0].Meta.Name)
	}
}

func TestDiscoverNested_CacheHit(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "pkg", "auth")
	os.MkdirAll(subDir, 0755)
	createSkillDir(t, filepath.Join(subDir, ".deepai", "skills", "cached"), "cached", "Cached skill")

	reg := NewRegistry()
	reg.LoadFromDir(dir)

	filePath := filepath.Join(subDir, "handler.go")
	reg.DiscoverNested(dir, filePath)
	first := reg.Count()

	// Modify the skill - should not be re-scanned (cache hit)
	createSkillDir(t, filepath.Join(subDir, ".deepai", "skills", "cached"), "cached", "Modified")
	second := reg.Count()
	if second != first {
		t.Errorf("cache hit: count should not change, got %d then %d", first, second)
	}
}

func TestDiscoverNested_NoSkillsDir(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "pkg", "no-skills")
	os.MkdirAll(subDir, 0755)

	reg := NewRegistry()
	reg.LoadFromDir(dir)

	err := reg.DiscoverNested(dir, filepath.Join(subDir, "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	if reg.Count() != 0 {
		t.Error("no skills should be loaded from dirs without .deepai/skills/")
	}
}

func TestClearNestedCache(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "pkg", "auth")
	os.MkdirAll(subDir, 0755)
	createSkillDir(t, filepath.Join(subDir, ".deepai", "skills", "clearable"), "clearable", "Clearable")

	reg := NewRegistry()
	reg.LoadFromDir(dir)
	reg.DiscoverNested(dir, filepath.Join(subDir, "main.go"))
	reg.ClearNestedCache()

	if len(reg.nestedCache) != 0 {
		t.Error("nested cache should be empty after ClearNestedCache")
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func createSkillDir(t *testing.T, dir, name, desc string, disableModel ...bool) {
	t.Helper()
	os.MkdirAll(dir, 0755)

	fm := "---\n"
	fm += "name: " + name + "\n"
	fm += "description: " + desc + "\n"
	if len(disableModel) > 0 && disableModel[0] {
		fm += "disable-model-invocation: true\n"
	}
	fm += "---\n\nSome body content.\n"

	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(fm), 0644); err != nil {
		t.Fatal(err)
	}
}

func createSkillDirWithPaths(t *testing.T, dir, name, desc string, paths ...string) {
	t.Helper()
	os.MkdirAll(dir, 0755)

	fm := "---\n"
	fm += "name: " + name + "\n"
	fm += "description: " + desc + "\n"
	if len(paths) > 0 {
		fm += "paths:\n"
		for _, p := range paths {
			fm += "  - \"" + p + "\"\n"
		}
	}
	fm += "---\n\nSome body content.\n"

	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(fm), 0644); err != nil {
		t.Fatal(err)
	}
}

// isolateGlobalSkills points the global skill layer (LoadAll/LoadAllReported
// read os.UserHomeDir(), i.e. $HOME on unix) at an empty, temporary HOME so
// tests can't pick up whatever skills happen to be installed on the dev
// machine under ~/.deepai/skills. It returns the temp dir in case a caller
// wants to assert against it. Not usable with t.Parallel (t.Setenv forbids
// it), but none of these tests are parallel.
func isolateGlobalSkills(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

func namesOf(skills []*Skill) []string {
	names := make([]string, len(skills))
	for i, s := range skills {
		names[i] = s.Meta.Name
	}
	return names
}

func TestLoadAllReported_ReadDirFailureWarns(t *testing.T) {
	isolateGlobalSkills(t)
	// <pluginRoot>/skills is a file (not a dir) → ReadDir fails → warning.
	pluginRoot := t.TempDir()
	skillsPath := filepath.Join(pluginRoot, "skills")
	if err := os.WriteFile(skillsPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	warnings := reg.LoadAllReported("", []string{pluginRoot})
	if len(warnings) != 1 {
		t.Fatalf("want 1 warning, got %+v", warnings)
	}
	w := warnings[0]
	if w.Source != "plugin" {
		t.Fatalf("source = %q, want plugin", w.Source)
	}
	if w.Dir != skillsPath {
		t.Fatalf("dir = %q, want %q", w.Dir, skillsPath)
	}
}

func TestLoadAllReported_MissingDirSilent(t *testing.T) {
	isolateGlobalSkills(t)
	reg := NewRegistry()
	warnings := reg.LoadAllReported("", []string{"/nonexistent/deepai-plugin"})
	if len(warnings) != 0 {
		t.Fatalf("missing dir should produce no warning, got %+v", warnings)
	}
}

// TestLoadAllReported_ForkWithoutAgentWarns is the RED test for M5-1 §2.1's
// load-time lint: `context: fork` with no `agent:` binding is a
// misconfiguration (the routing in tool.go has nowhere to send the subagent)
// and must surface as a SkillWarning, not be silently accepted.
func TestLoadAllReported_ForkWithoutAgentWarns(t *testing.T) {
	isolateGlobalSkills(t)
	projectDir := t.TempDir()
	skillDir := filepath.Join(projectDir, ".deepai", "skills", "orphan-fork")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(`---
name: orphan-fork
description: A fork skill with no agent binding.
context: fork
---

Body.
`), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	warnings := reg.LoadAllReported(projectDir, nil)
	found := false
	for _, w := range warnings {
		if strings.Contains(w.Msg, `fork skill "orphan-fork" has no agent: binding`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("want a warning about orphan-fork's missing agent binding, got %+v", warnings)
	}
}

// TestLoadAllReported_AgentWithoutForkWarns is the RED test for the mirror
// case: `agent:` set but `context` isn't "fork" — this was the docx-* skills'
// actual state before M5-1 (§2.8 fixes them), and must warn so it can't
// recur silently.
func TestLoadAllReported_AgentWithoutForkWarns(t *testing.T) {
	isolateGlobalSkills(t)
	projectDir := t.TempDir()
	skillDir := filepath.Join(projectDir, ".deepai", "skills", "stray-agent")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(`---
name: stray-agent
description: Has an agent binding but no fork context.
agent: document-editor
---

Body.
`), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	warnings := reg.LoadAllReported(projectDir, nil)
	found := false
	for _, w := range warnings {
		if strings.Contains(w.Msg, `stray-agent`) && strings.Contains(w.Msg, `document-editor`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("want a warning about stray-agent's agent binding without context: fork, got %+v", warnings)
	}
}

func TestDescriptions_PrioritizesProjectAndPluginOverGlobal(t *testing.T) {
	globalHome := isolateGlobalSkills(t)
	projectDir := t.TempDir()
	pluginRoot := t.TempDir()
	untaggedDir := t.TempDir()

	for i := range 40 {
		name := fmt.Sprintf("aaa-global-%03d", i)
		createSkillDir(t, filepath.Join(globalHome, ".deepai", "skills", name), name, strings.Repeat("globalfiller ", 14))
	}
	// Directory basename ("zig") intentionally differs from Meta.Name ("zig-017").
	createSkillDir(t, filepath.Join(projectDir, ".deepai", "skills", "zig"), "zig-017", "Project Zig skill")
	createSkillDir(t, filepath.Join(pluginRoot, "skills", "pr-review"), "pr-review", "Plugin PR review skill")
	createSkillDir(t, filepath.Join(untaggedDir, "000-untagged"), "000-untagged", strings.Repeat("untaggedfill ", 14))

	reg := NewRegistry()
	reg.LoadAll(projectDir, []string{pluginRoot})
	if err := reg.LoadFromDir(untaggedDir); err != nil {
		t.Fatal(err)
	}

	if got := reg.Get("zig-017"); got == nil || got.Source != "project" {
		t.Fatalf("zig-017 source = %v, want project", got)
	}
	desc := reg.Descriptions()
	prIdx := strings.Index(desc, "- /pr-review ")
	zigIdx := strings.Index(desc, "- /zig-017 ")
	globIdx := strings.Index(desc, "- /aaa-global-000 ")
	if prIdx < 0 || zigIdx < 0 || globIdx < 0 {
		t.Fatalf("plugin/project/first-global skills must fit in 8000-byte budget; pr=%d zig=%d glob=%d", prIdx, zigIdx, globIdx)
	}
	if !(zigIdx < prIdx && prIdx < globIdx) {
		t.Fatalf("want project < plugin < global order, got zig=%d pr=%d global=%d", zigIdx, prIdx, globIdx)
	}
	// Untagged skills rank behind global skills, so 40 global skills exceeding 8000B push equal-sized untagged out.
	if strings.Contains(desc, "- /000-untagged ") {
		t.Fatalf("untagged skill must rank behind global skills under budget pressure")
	}

	// Without budget overflow, untagged skills still appear after global skills.
	smallReg := NewRegistry()
	smallHome := isolateGlobalSkills(t)
	createSkillDir(t, filepath.Join(smallHome, ".deepai", "skills", "zzz-global"), "zzz-global", "Global skill")
	smallReg.LoadAll("", nil)
	if err := smallReg.LoadFromDir(untaggedDir); err != nil {
		t.Fatal(err)
	}
	smallDesc := smallReg.Descriptions()
	if strings.Index(smallDesc, "- /zzz-global ") >= strings.Index(smallDesc, "- /000-untagged ") {
		t.Fatalf("want global before untagged, got:\n%s", smallDesc)
	}
}

func TestDescriptions_ContinuesPastOversizedEntry(t *testing.T) {
	// Use Dir: "" entries so line lengths are deterministic across macOS/Linux CI
	// and never depend on t.TempDir() path length.
	reg := NewRegistry()
	reg.skills = make(map[string]*Skill)
	// 32 entries * (len("- /proj-00: ") + 230 + len("\n")) = 32 * 243 = 7776 bytes (224 bytes left).
	for i := range 32 {
		name := fmt.Sprintf("proj-%02d", i)
		reg.skills[name] = &Skill{
			Source: sourceProject,
			Meta:   Frontmatter{Name: name, Description: strings.Repeat("x", 230)},
		}
	}
	// Oversized entry: len("- /proj-99-long: ") + 220 + 1 = 238 bytes (> 224 remaining).
	reg.skills["proj-99-long"] = &Skill{
		Source: sourceProject,
		Meta:   Frontmatter{Name: "proj-99-long", Description: strings.Repeat("y", 220)},
	}
	// Short lower-priority entry: len("- /s: ok\n") = 9 bytes (<= 224 remaining).
	reg.skills["s"] = &Skill{
		Source: sourceGlobal,
		Meta:   Frontmatter{Name: "s", Description: "ok"},
	}

	desc := reg.Descriptions()
	if strings.Contains(desc, "- /proj-99-long:") {
		t.Fatalf("oversized entry must exceed remaining budget and be skipped (len=%d)", len(desc))
	}
	if !strings.Contains(desc, "- /s:") {
		t.Fatalf("short skill after an oversized entry should still fit in remaining budget (len=%d)", len(desc))
	}
	if !HasCatalogEntries(desc) {
		t.Fatal("HasCatalogEntries must return true for non-empty Descriptions()")
	}
	if HasCatalogEntries(NewRegistry().Descriptions()) {
		t.Fatal("HasCatalogEntries must return false for empty Descriptions()")
	}
	if HasCatalogEntries("Project endpoints:\n- /api/v1\n- /usr/local") {
		t.Fatal("HasCatalogEntries must ignore markdown lists without CatalogHeader")
	}
}

func TestParseSkill_TruncatesMultiByteUTF8Cleanly(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "zh-skill")
	// 83 ASCII bytes + 60 Chinese chars (180 bytes) = 263 bytes; byte 250 lands inside a 3-byte rune.
	createSkillDir(t, skillDir, "zh-skill", strings.Repeat("a", 83)+strings.Repeat("审", 60))
	sk, err := ParseSkill(skillDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(sk.Meta.Description) > maxDescription || !utf8.ValidString(sk.Meta.Description) {
		t.Fatalf("invalid or overlong UTF-8 description: len=%d valid=%v", len(sk.Meta.Description), utf8.ValidString(sk.Meta.Description))
	}
}
