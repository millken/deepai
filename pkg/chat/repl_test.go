package chat

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/millken/deepai/pkg/agent"
	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/skill"
	"github.com/millken/deepai/pkg/subagent"
	"github.com/millken/deepai/pkg/tools"
)

// mockLLMProvider implements llm.LLMProvider for testing.
type mockLLMProvider struct {
	response string
	model    string // 服务端返回的模型名
	err      error
	// onChat, if set, runs synchronously INSIDE Chat before it returns —
	// lets a test simulate a side effect (e.g. a session lock loss detected
	// by the heartbeat goroutine) occurring while a "slow LLM call" like
	// generateTitle's is in flight. See TestGenerateTitle_RechecksLockBeforePersisting.
	onChat func()
}

func (m *mockLLMProvider) Chat(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	if m.onChat != nil {
		m.onChat()
	}
	if m.err != nil {
		return llm.ChatResponse{}, m.err
	}
	return llm.ChatResponse{
		Model: m.model,
		Message: models.Message{
			Role:    models.RoleAI,
			Content: m.response,
		},
	}, nil
}

func (m *mockLLMProvider) Stream(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	// Not used in generateTitle.
	return nil, nil
}

// newMockModelRegistry builds a single-entry ModelRegistry with a mock provider
// injected, so tests don't need real API keys. Returns the registry for
// ReplConfig.ModelRegistry.
func newMockModelRegistry(mock llm.LLMProvider) *llm.ModelRegistry {
	reg := llm.NewSingleModelRegistry("test", "test-model", "")
	reg.InjectProvider("test", "", "", mock)
	return reg
}

// newNilMockModelRegistry returns a registry with no injected provider — used
// for testing the "no provider" path. ProviderFor will fail if called.
func newNilMockModelRegistry() *llm.ModelRegistry {
	return llm.NewSingleModelRegistry("test", "test-model", "")
}

// mockUI is a minimal ReplUI for testing slash commands. It captures Info
// messages and AskQuestion responses.
type mockUI struct {
	infoMsgs     []string
	askResult    string
	askErr       error
	statusModel  string
	statusEffort string
	statusPlan   bool
	lockLost     bool
	events       []agent.AgentEvent
	// interruptDuringTask makes InterruptCh return an ALREADY-SIGNALLED
	// channel, so runTurnWithSignal's watcher cancels the turn as soon as it
	// is scheduled. Pair it with fakeTaskTool.waitForCancel for a
	// deterministic "the user pressed Ctrl+C while a subagent was running".
	interruptDuringTask bool
	// interruptCh, when non-nil, is returned by InterruptCh verbatim — a
	// persistent channel the way the TUI has one, so a test can buffer a
	// token and later assert whether it was consumed.
	interruptCh chan struct{}
	// flushes counts FlushSubagentBlock calls, pinning that out-of-turn
	// dispatches commit their fan-out block (review_gate/PR-loop tests).
	flushes     int
	interrupted int
}

func (m *mockUI) Info(msg string) { m.infoMsgs = append(m.infoMsgs, msg) }
func (m *mockUI) SetStatus(model, effort string, planMode bool) {
	m.statusModel = model
	m.statusEffort = effort
	m.statusPlan = planMode
}
func (m *mockUI) SetLockLost(lost bool) { m.lockLost = lost }
func (m *mockUI) Banner(_ BannerInfo)   {}
func (m *mockUI) AskQuestion(_ context.Context, _ string, _ []string) (string, error) {
	return m.askResult, m.askErr
}
func (m *mockUI) ReadPrompt(_ context.Context) (string, []models.MessageImage, error) {
	return "", nil, nil
}
func (m *mockUI) TurnStart(_ int, _ string)                {}
func (m *mockUI) TurnEnd(_ *agent.Usage)                   {}
func (m *mockUI) WaitStart(_ string)                       {}
func (m *mockUI) WaitEnd()                                 {}
func (m *mockUI) FlushSubagentBlock()                      { m.flushes++ }
func (m *mockUI) RenderEvent(evt agent.AgentEvent)         { m.events = append(m.events, evt) }
func (m *mockUI) RenderSubagentEvent(_ subagent.TaskEvent) {}
func (m *mockUI) RenderInterrupted()                       { m.interrupted++ }
func (m *mockUI) InterruptCh() <-chan struct{} {
	if m.interruptCh != nil {
		return m.interruptCh
	}
	if !m.interruptDuringTask {
		return nil
	}
	ch := make(chan struct{}, 1)
	ch <- struct{}{}
	return ch
}
func (m *mockUI) CancelTaskCh() <-chan string { return nil }
func (m *mockUI) LoadHistory(_ string)        {}
func (m *mockUI) SaveHistory()                {}
func (m *mockUI) Close()                      {}

// lastInfo returns the most recent Info message, or "" if none.
func (m *mockUI) lastInfo() string {
	if len(m.infoMsgs) == 0 {
		return ""
	}
	return m.infoMsgs[len(m.infoMsgs)-1]
}

func TestGenerateTitle_Success(t *testing.T) {
	store, cleanup := newTestStore(t)
	defer cleanup()

	sess, err := store.Create(models.CreateOpts{Model: "test-model"})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}

	mock := &mockLLMProvider{response: "Test Title"}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: newMockModelRegistry(mock)},
		currentModel: "default",
		sessMgr:      store,
	}
	r.setLockedSession(sess.ID)

	r.generateTitle(sess.ID, "Hello, this is a test message")

	loaded, err := store.Load(sess.ID)
	if err != nil {
		t.Fatalf("Load session: %v", err)
	}
	if loaded.Title != "Test Title" {
		t.Fatalf("expected title %q, got %q", "Test Title", loaded.Title)
	}
}

func TestGenerateTitle_LongTitle(t *testing.T) {
	store, cleanup := newTestStore(t)
	defer cleanup()

	sess, err := store.Create(models.CreateOpts{Model: "test-model"})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}

	// LLM returns a title longer than 30 characters.
	longTitle := "This is a very long title that exceeds thirty characters"
	mock := &mockLLMProvider{response: longTitle}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: newMockModelRegistry(mock)},
		currentModel: "default",
		sessMgr:      store,
	}
	r.setLockedSession(sess.ID)

	r.generateTitle(sess.ID, "Hello")

	loaded, err := store.Load(sess.ID)
	if err != nil {
		t.Fatalf("Load session: %v", err)
	}
	// Should be truncated to 30 characters.
	expected := longTitle[:30]
	if loaded.Title != expected {
		t.Fatalf("expected title %q, got %q", expected, loaded.Title)
	}
}

func TestGenerateTitle_EmptyResponse(t *testing.T) {
	store, cleanup := newTestStore(t)
	defer cleanup()

	sess, err := store.Create(models.CreateOpts{Model: "test-model"})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}

	mock := &mockLLMProvider{response: ""}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: newMockModelRegistry(mock)},
		currentModel: "default",
		sessMgr:      store,
	}
	r.setLockedSession(sess.ID)

	r.generateTitle(sess.ID, "Hello, this is a test message")

	loaded, err := store.Load(sess.ID)
	if err != nil {
		t.Fatalf("Load session: %v", err)
	}
	// Should use fallback: first 20 chars + "..."
	expected := "Hello, this is a tes..."
	if loaded.Title != expected {
		t.Fatalf("expected title %q, got %q", expected, loaded.Title)
	}
}

func TestGenerateTitle_LLMError(t *testing.T) {
	store, cleanup := newTestStore(t)
	defer cleanup()

	sess, err := store.Create(models.CreateOpts{Model: "test-model"})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}

	mock := &mockLLMProvider{err: errors.New("unavailable")}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: newMockModelRegistry(mock)},
		currentModel: "default",
		sessMgr:      store,
	}
	r.setLockedSession(sess.ID)

	r.generateTitle(sess.ID, "Hello, this is a test message")

	loaded, err := store.Load(sess.ID)
	if err != nil {
		t.Fatalf("Load session: %v", err)
	}
	// Should use fallback: first 20 chars + "..."
	expected := "Hello, this is a tes..."
	if loaded.Title != expected {
		t.Fatalf("expected title %q, got %q", expected, loaded.Title)
	}
}

func TestGenerateTitle_ShortFallback(t *testing.T) {
	store, cleanup := newTestStore(t)
	defer cleanup()

	sess, err := store.Create(models.CreateOpts{Model: "test-model"})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}

	mock := &mockLLMProvider{err: errors.New("unavailable")}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: newMockModelRegistry(mock)},
		currentModel: "default",
		sessMgr:      store,
	}
	r.setLockedSession(sess.ID)

	r.generateTitle(sess.ID, "Short")

	loaded, err := store.Load(sess.ID)
	if err != nil {
		t.Fatalf("Load session: %v", err)
	}
	// Should use fallback: "Short" (no truncation).
	if loaded.Title != "Short" {
		t.Fatalf("expected title %q, got %q", "Short", loaded.Title)
	}
}

func TestGenerateTitle_NoProvider(t *testing.T) {
	store, cleanup := newTestStore(t)
	defer cleanup()

	sess, err := store.Create(models.CreateOpts{Model: "test-model"})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}

	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: nil},
		currentModel: "default",
		sessMgr:      store,
	}

	// Should not panic, should skip.
	r.generateTitle(sess.ID, "Hello")

	loaded, err := store.Load(sess.ID)
	if err != nil {
		t.Fatalf("Load session: %v", err)
	}
	// Title should remain empty.
	if loaded.Title != "" {
		t.Fatalf("expected empty title, got %q", loaded.Title)
	}
}

func TestGenerateTitle_EmptyMessage(t *testing.T) {
	store, cleanup := newTestStore(t)
	defer cleanup()

	sess, err := store.Create(models.CreateOpts{Model: "test-model"})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}

	mock := &mockLLMProvider{response: "Test Title"}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: newMockModelRegistry(mock)},
		currentModel: "default",
		sessMgr:      store,
	}

	// Should skip when firstUserMsg is empty.
	r.generateTitle(sess.ID, "")

	loaded, err := store.Load(sess.ID)
	if err != nil {
		t.Fatalf("Load session: %v", err)
	}
	// Title should remain empty.
	if loaded.Title != "" {
		t.Fatalf("expected empty title, got %q", loaded.Title)
	}
}

// TestFilterUnresolvedToolUses_PartialBatch covers the interrupted-mid-batch
// case: an assistant message issues two tool calls but only the first received
// a result before the user pressed ctrl+c. Resuming such history verbatim would
// be malformed (a tool_use with no tool_result), so the unresolved call must be
// stripped while the resolved one and its result are preserved.
func TestFilterUnresolvedToolUses_PartialBatch(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: "do two things"},
		{Role: models.RoleAI, ToolCalls: []models.ToolCall{
			{ID: "call_a", Name: "bash"},
			{ID: "call_b", Name: "bash"},
		}},
		{Role: models.RoleTool, ToolResult: &models.ToolResult{CallID: "call_a"}},
	}

	got := filterUnresolvedToolUses(msgs)

	if len(got) != 3 {
		t.Fatalf("len = %d, want 3 (human, ai, tool)", len(got))
	}
	ai := got[1]
	if ai.Role != models.RoleAI {
		t.Fatalf("got[1].Role = %q, want ai", ai.Role)
	}
	if len(ai.ToolCalls) != 1 || ai.ToolCalls[0].ID != "call_a" {
		t.Fatalf("ai.ToolCalls = %+v, want only the resolved call_a", ai.ToolCalls)
	}
}

// TestFilterUnresolvedToolUses_AllUnresolved drops an assistant message whose
// every tool call lacks a result (e.g. cancelled before any tool ran), so the
// resumed history doesn't dangle.
func TestFilterUnresolvedToolUses_AllUnresolved(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: "go"},
		{Role: models.RoleAI, ToolCalls: []models.ToolCall{{ID: "x", Name: "bash"}}},
	}

	got := filterUnresolvedToolUses(msgs)

	if len(got) != 1 || got[0].Role != models.RoleHuman {
		t.Fatalf("got = %+v, want only the human message", got)
	}
}

// TestIsSessionInterrupted_TrailingToolResult treats a transcript ending in a
// tool result (agent never got to respond) as interrupted, which is what drives
// auto-continue on resume.
func TestIsSessionInterrupted_TrailingToolResult(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: "go"},
		{Role: models.RoleAI, ToolCalls: []models.ToolCall{{ID: "x", Name: "bash"}}},
		{Role: models.RoleTool, ToolResult: &models.ToolResult{CallID: "x"}},
	}
	if !isSessionInterrupted(msgs) {
		t.Fatal("isSessionInterrupted = false, want true for trailing tool result")
	}

	done := []models.Message{
		{Role: models.RoleHuman, Content: "go"},
		{Role: models.RoleAI, Content: "all done"},
	}
	if isSessionInterrupted(done) {
		t.Fatal("isSessionInterrupted = true, want false for completed turn")
	}
}

func TestStatusText_ShowsLoadedAndUsage(t *testing.T) {
	reg := tools.NewRegistry()
	h := func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name, Status: models.CallStatusCompleted}, nil
	}
	if err := reg.Register(models.Tool{Name: "bash", Description: "run shell", Handler: h}); err != nil {
		t.Fatalf("register bash: %v", err)
	}
	if err := reg.Register(models.Tool{
		Name:        "zig-mcp.build",
		Description: "build zig",
		Groups:      []string{"mcp", "zig-mcp"},
		Handler:     h,
	}); err != nil {
		t.Fatalf("register mcp tool: %v", err)
	}

	r := &ChatRepl{
		cfg: ReplConfig{
			ModelRegistry: newNilMockModelRegistry(),
			ToolRegistry:  reg,
			MCPReport:     "MCP: 1 loaded (zig-mcp)",
			Commands: map[string]Command{
				"zig-mcp:build": {Name: "zig-mcp:build", Source: "plugin"},
				"review":        {Name: "review", Source: "user"},
			},
		},
		currentModel: "default",
		sess: &models.Session{
			ID: "s1",
			Messages: []models.Message{
				{Role: models.RoleTool, ToolResult: &models.ToolResult{ToolName: "zig-mcp.build", Status: models.CallStatusCompleted}},
				{Role: models.RoleTool, ToolResult: &models.ToolResult{ToolName: "zig-mcp.build", Status: models.CallStatusFailed, Error: "boom"}},
				{Role: models.RoleTool, ToolResult: &models.ToolResult{ToolName: "bash", Status: models.CallStatusCompleted}},
			},
		},
	}

	text := r.statusText()
	checks := []string{
		"已加载工具：2",
		"MCP 服务器：zig-mcp(1)",
		"插件命令：1（zig-mcp:build）",
		"本会话工具调用：共 3 次，失败 1 次",
		"zig-mcp.build: 2（失败 1）",
	}
	for _, c := range checks {
		if !strings.Contains(text, c) {
			t.Fatalf("status text missing %q:\n%s", c, text)
		}
	}
}

// TestDoctorModels_AllHealthy verifies that the model probe reports success
// when all configured models respond to the hello request.
func TestDoctorModels_AllHealthy(t *testing.T) {
	defs := []llm.ModelDef{
		{Name: "fast", Provider: "openai", Model: "gpt-4o-mini", APIKeyEnv: "DOCTOR_TEST_KEY"},
		{Name: "smart", Provider: "anthropic", Model: "claude-sonnet-4-20250514", APIKeyEnv: "DOCTOR_TEST_KEY"},
	}
	reg, err := llm.NewModelRegistry(defs, "fast")
	if err != nil {
		t.Fatalf("NewModelRegistry: %v", err)
	}
	// Inject mock providers so no real network calls are made.
	// smart 返回不同的模型名，测试实际模型显示逻辑。
	reg.InjectProvider("openai", "", "", &mockLLMProvider{response: "hello", model: "gpt-4o-mini"})
	reg.InjectProvider("anthropic", "", "", &mockLLMProvider{response: "hello", model: "glm-5.2"})

	r := &ChatRepl{cfg: ReplConfig{ModelRegistry: reg}, currentModel: "fast"}

	text := r.doctorModels(context.Background())
	checks := []string{
		"模型：",
		"✓ fast",
		"gpt-4o-mini",
		"端点：",
		"✓ smart",
		"claude-sonnet-4-20250514",
		"[实际: glm-5.2]", // 关键断言：显示实际模型
		"2 个模型全部正常",
	}
	for _, c := range checks {
		if !strings.Contains(text, c) {
			t.Fatalf("doctor models text missing %q:\n%s", c, text)
		}
	}
}

// TestDoctorModels_PartialFailure verifies that the model probe reports errors
// for unreachable models while still showing healthy ones.
func TestDoctorModels_PartialFailure(t *testing.T) {
	defs := []llm.ModelDef{
		{Name: "fast", Provider: "openai", Model: "gpt-4o-mini", APIKeyEnv: "DOCTOR_TEST_KEY"},
		{Name: "smart", Provider: "anthropic", Model: "claude-sonnet-4-20250514", APIKeyEnv: "DOCTOR_TEST_KEY"},
	}
	reg, err := llm.NewModelRegistry(defs, "fast")
	if err != nil {
		t.Fatalf("NewModelRegistry: %v", err)
	}
	reg.InjectProvider("openai", "", "", &mockLLMProvider{response: "hello"})
	reg.InjectProvider("anthropic", "", "", &mockLLMProvider{err: errors.New("401 unauthorized")})

	r := &ChatRepl{cfg: ReplConfig{ModelRegistry: reg}, currentModel: "fast"}

	text := r.doctorModels(context.Background())
	if !strings.Contains(text, "✓ fast") {
		t.Fatalf("doctor models should show fast as healthy:\n%s", text)
	}
	if !strings.Contains(text, "✗ smart") {
		t.Fatalf("doctor models should show smart as failed:\n%s", text)
	}
	if !strings.Contains(text, "1/2 个模型正常") {
		t.Fatalf("doctor models should show 1/2 healthy:\n%s", text)
	}
	if !strings.Contains(text, "401 unauthorized") {
		t.Fatalf("doctor models should include error message:\n%s", text)
	}
}

// TestDoctorSkills_Loaded verifies that the skill section lists loaded skills
// with their source.
func TestDoctorSkills_Loaded(t *testing.T) {
	skillReg := skill.NewRegistry()
	root := t.TempDir()
	// LoadFromDir expects <root>/<skill-name>/SKILL.md subdirectories.
	skillDir := filepath.Join(root, "golang")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	body := "---\nname: golang\ndescription: Go best practices\n---\n\nBody.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(body), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := skillReg.LoadFromDir(root); err != nil {
		t.Fatalf("LoadFromDir: %v", err)
	}

	r := &ChatRepl{cfg: ReplConfig{SkillRegistry: skillReg}}
	text := r.doctorSkills()
	if !strings.Contains(text, "技能（1）：") {
		t.Fatalf("doctor skills should show count:\n%s", text)
	}
	if !strings.Contains(text, "✓ golang") {
		t.Fatalf("doctor skills should list golang:\n%s", text)
	}
	if !strings.Contains(text, "1 个技能全部加载") {
		t.Fatalf("doctor skills should show summary:\n%s", text)
	}
}

// TestDoctorSkills_None verifies the empty state.
func TestDoctorSkills_None(t *testing.T) {
	r := &ChatRepl{cfg: ReplConfig{SkillRegistry: skill.NewRegistry()}}
	text := r.doctorSkills()
	if !strings.Contains(text, "技能：未加载") {
		t.Fatalf("doctor skills should report none loaded:\n%s", text)
	}
}

// TestDoctorMCP_Connected verifies that MCP tools registered in the tool
// registry are grouped by server and reported.
func TestDoctorMCP_Connected(t *testing.T) {
	reg := tools.NewRegistry()
	h := func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
		return models.ToolResult{CallID: call.ID, ToolName: call.Name, Status: models.CallStatusCompleted}, nil
	}
	if err := reg.Register(models.Tool{
		Name: "zig-mcp.build", Description: "build", Groups: []string{"mcp", "zig-mcp"}, Handler: h,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := reg.Register(models.Tool{
		Name: "fs.read", Description: "read", Groups: []string{"mcp", "fs"}, Handler: h,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	r := &ChatRepl{cfg: ReplConfig{ToolRegistry: reg}}
	text := r.doctorMCP()
	if !strings.Contains(text, "✓ zig-mcp") {
		t.Fatalf("doctor mcp should list zig-mcp:\n%s", text)
	}
	if !strings.Contains(text, "✓ fs") {
		t.Fatalf("doctor mcp should list fs:\n%s", text)
	}
	if !strings.Contains(text, "已连接 2 个服务器") {
		t.Fatalf("doctor mcp should show 2 servers:\n%s", text)
	}
}

// TestDoctorMCP_None verifies the empty state surfaces the startup report.
func TestDoctorMCP_None(t *testing.T) {
	reg := tools.NewRegistry()
	r := &ChatRepl{cfg: ReplConfig{
		ToolRegistry: reg,
		MCPReport:    "MCP: 0 loaded, 1 failed (bad: connect refused)",
	}}
	text := r.doctorMCP()
	if !strings.Contains(text, "无连接") {
		t.Fatalf("doctor mcp should report none connected:\n%s", text)
	}
	if !strings.Contains(text, "1 failed") {
		t.Fatalf("doctor mcp should surface startup failure:\n%s", text)
	}
}

// TestDoctorText_Combined verifies that the full /doctor output contains all
// three sections.
func TestDoctorText_Combined(t *testing.T) {
	defs := []llm.ModelDef{
		{Name: "fast", Provider: "openai", Model: "gpt-4o-mini", APIKeyEnv: "DOCTOR_TEST_KEY"},
	}
	reg, err := llm.NewModelRegistry(defs, "fast")
	if err != nil {
		t.Fatalf("NewModelRegistry: %v", err)
	}
	reg.InjectProvider("openai", "", "", &mockLLMProvider{response: "hello"})

	r := &ChatRepl{cfg: ReplConfig{ModelRegistry: reg}, currentModel: "fast", currentEffort: "medium"}
	text := r.doctorText(context.Background())
	for _, section := range []string{"模型：", "技能：", "MCP 服务器：", "当前推理强度：medium"} {
		if !strings.Contains(text, section) {
			t.Fatalf("doctor text missing section %q:\n%s", section, text)
		}
	}
}

// TestHandleEffortCommand verifies that /effort shows current, validates input,
// updates the setting, persists to session, and supports default reset.
func TestHandleEffortCommand(t *testing.T) {
	store, cleanup := newTestStore(t)
	defer cleanup()

	sess, err := store.Create(models.CreateOpts{Model: "default", CWD: "/tmp"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	r := &ChatRepl{
		cfg:     ReplConfig{},
		ui:      &mockUI{},
		sess:    sess,
		sessMgr: store,
	}

	// /effort (no args) — shows current
	r.handleEffortCommand(context.Background(), "")
	if len(r.ui.(*mockUI).infoMsgs) != 3 {
		t.Fatalf("expected 3 info lines, got %d", len(r.ui.(*mockUI).infoMsgs))
	}

	// /effort high — sets to high and persists
	r.ui.(*mockUI).infoMsgs = nil
	r.handleEffortCommand(context.Background(), "high")
	if r.currentEffort != "high" {
		t.Fatalf("currentEffort = %q, want high", r.currentEffort)
	}
	if len(r.ui.(*mockUI).infoMsgs) != 2 {
		t.Fatalf("expected 2 info lines, got %d", len(r.ui.(*mockUI).infoMsgs))
	}
	// Verify persistence
	updated, _ := store.Resolve(sess.ID)
	if updated.Metadata["effort"] != "high" {
		t.Fatalf("effort not persisted, got %q", updated.Metadata["effort"])
	}

	// /effort default — resets to empty and persists
	r.ui.(*mockUI).infoMsgs = nil
	r.handleEffortCommand(context.Background(), "default")
	if r.currentEffort != "" {
		t.Fatalf("currentEffort should be empty after default, got %q", r.currentEffort)
	}
	updated, _ = store.Resolve(sess.ID)
	if updated.Metadata["effort"] != "" {
		t.Fatalf("effort should be empty after default, got %q", updated.Metadata["effort"])
	}

	// /effort invalid — shows error and doesn't change
	r.currentEffort = "medium"
	r.ui.(*mockUI).infoMsgs = nil
	r.handleEffortCommand(context.Background(), "invalid")
	if r.currentEffort != "medium" {
		t.Fatalf("currentEffort should stay medium after invalid input, got %q", r.currentEffort)
	}
	if len(r.ui.(*mockUI).infoMsgs) != 1 {
		t.Fatalf("expected 1 info line for error, got %d", len(r.ui.(*mockUI).infoMsgs))
	}
}

// TestModelPersistAndRestore verifies that /model <alias> persists the model
// alias to session metadata and restoreModelFromSession recovers it.
func TestModelPersistAndRestore(t *testing.T) {
	store, cleanup := newTestStore(t)
	defer cleanup()

	sess, err := store.Create(models.CreateOpts{Model: "default", CWD: "/tmp"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Build a multi-model registry.
	reg, err := llm.NewModelRegistry([]llm.ModelDef{
		{Name: "default", Provider: "test", Model: "m1"},
		{Name: "fast", Provider: "test", Model: "m2"},
	}, "default")
	if err != nil {
		t.Fatalf("NewModelRegistry: %v", err)
	}

	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: reg},
		sess:         sess,
		sessMgr:      store,
		currentModel: "default",
	}

	// Simulate /model fast — should persist.
	r.currentModel = "fast"
	r.persistModel()

	// Verify metadata was saved.
	loaded, err := store.Load(sess.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := loaded.Metadata["model"]; got != "fast" {
		t.Fatalf("persisted model = %q, want fast", got)
	}

	// Simulate resume: new REPL with default model, then restore from session.
	r2 := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: reg},
		sess:         loaded,
		currentModel: "default",
	}
	r2.restoreModelFromSession()
	if r2.currentModel != "fast" {
		t.Fatalf("restored model = %q, want fast", r2.currentModel)
	}
}

// TestRestoreModel_AliasNotInRegistry verifies graceful fallback when the
// persisted model alias is no longer available.
func TestRestoreModel_AliasNotInRegistry(t *testing.T) {
	reg, err := llm.NewModelRegistry([]llm.ModelDef{
		{Name: "default", Provider: "test", Model: "m1"},
	}, "default")
	if err != nil {
		t.Fatalf("NewModelRegistry: %v", err)
	}

	sess := &models.Session{
		Metadata: map[string]string{"model": "deleted-alias"},
	}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: reg},
		sess:         sess,
		currentModel: "default",
	}
	r.restoreModelFromSession()
	// Should stay at default, not crash.
	if r.currentModel != "default" {
		t.Fatalf("currentModel = %q, want default (fallback)", r.currentModel)
	}
}

// TestRestoreModel_NoMetadata verifies no-op when session has no model metadata.
func TestRestoreModel_NoMetadata(t *testing.T) {
	reg, err := llm.NewModelRegistry([]llm.ModelDef{
		{Name: "default", Provider: "test", Model: "m1"},
	}, "default")
	if err != nil {
		t.Fatalf("NewModelRegistry: %v", err)
	}

	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: reg},
		sess:         &models.Session{},
		currentModel: "default",
	}
	r.restoreModelFromSession()
	if r.currentModel != "default" {
		t.Fatalf("currentModel = %q, want default", r.currentModel)
	}
}

// --- handleModelCommand tests ---

func TestHandleModelCommand_ShowCurrent(t *testing.T) {
	reg, _ := llm.NewModelRegistry([]llm.ModelDef{
		{Name: "default", Provider: "openai", Model: "gpt-4o"},
		{Name: "fast", Provider: "openai", Model: "gpt-4o-mini"},
	}, "default")
	ui := &mockUI{}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: reg},
		ui:           ui,
		sess:         &models.Session{},
		currentModel: "default",
	}
	r.handleModelCommand(context.Background(), "")
	if len(ui.infoMsgs) == 0 {
		t.Fatal("expected Info output")
	}
	if !strings.Contains(ui.lastInfo(), "default") || !strings.Contains(ui.lastInfo(), "gpt-4o") {
		t.Fatalf("Info should show current model, got: %s", ui.lastInfo())
	}
	if !strings.Contains(ui.lastInfo(), "fast") {
		t.Fatalf("Info should list available models, got: %s", ui.lastInfo())
	}
}

func TestHandleModelCommand_SwitchByAlias(t *testing.T) {
	store, cleanup := newTestStore(t)
	defer cleanup()
	sess, _ := store.Create(models.CreateOpts{Model: "default"})

	reg, _ := llm.NewModelRegistry([]llm.ModelDef{
		{Name: "default", Provider: "openai", Model: "gpt-4o"},
		{Name: "fast", Provider: "openai", Model: "gpt-4o-mini"},
	}, "default")
	ui := &mockUI{}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: reg},
		ui:           ui,
		sess:         sess,
		sessMgr:      store,
		currentModel: "default",
	}
	r.handleModelCommand(context.Background(), "fast")
	if r.currentModel != "fast" {
		t.Fatalf("currentModel = %q, want fast", r.currentModel)
	}
	if ui.statusModel != "fast" {
		t.Fatalf("statusModel = %q, want fast", ui.statusModel)
	}
	// Verify persisted to session.
	loaded, _ := store.Load(sess.ID)
	if got := loaded.Metadata["model"]; got != "fast" {
		t.Fatalf("persisted model = %q, want fast", got)
	}
}

func TestHandleModelCommand_UnknownAlias(t *testing.T) {
	reg, _ := llm.NewModelRegistry([]llm.ModelDef{
		{Name: "default", Provider: "openai", Model: "gpt-4o"},
	}, "default")
	ui := &mockUI{}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: reg},
		ui:           ui,
		sess:         &models.Session{},
		currentModel: "default",
	}
	r.handleModelCommand(context.Background(), "nonexistent")
	if r.currentModel != "default" {
		t.Fatalf("currentModel should not change for unknown alias")
	}
	if !strings.Contains(ui.lastInfo(), "未知模型") {
		t.Fatalf("should show error for unknown alias, got: %s", ui.lastInfo())
	}
}

func TestHandleModelCommand_Picker(t *testing.T) {
	reg, _ := llm.NewModelRegistry([]llm.ModelDef{
		{Name: "default", Provider: "openai", Model: "gpt-4o"},
		{Name: "fast", Provider: "openai", Model: "gpt-4o-mini"},
	}, "default")
	ui := &mockUI{askResult: "fast"}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: reg},
		ui:           ui,
		sess:         &models.Session{},
		currentModel: "default",
	}
	r.handleModelCommand(context.Background(), "?")
	if r.currentModel != "fast" {
		t.Fatalf("currentModel = %q, want fast after picker", r.currentModel)
	}
}

func TestHandleModelCommand_PickerCancel(t *testing.T) {
	reg, _ := llm.NewModelRegistry([]llm.ModelDef{
		{Name: "default", Provider: "openai", Model: "gpt-4o"},
		{Name: "fast", Provider: "openai", Model: "gpt-4o-mini"},
	}, "default")
	ui := &mockUI{askResult: ""} // empty = cancel
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: reg},
		ui:           ui,
		sess:         &models.Session{},
		currentModel: "default",
	}
	r.handleModelCommand(context.Background(), "?")
	if r.currentModel != "default" {
		t.Fatalf("currentModel should not change on cancel")
	}
}

// modelPickerMockUI mimics *TUI.PickModelEffort: the picker returns the
// displayed option label verbatim (resolveAskAnswer maps the highlighted index
// to the option text) plus the cycled effort.
type modelPickerMockUI struct {
	mockUI
	pickIdx      int
	pickedEffort string
}

func (m *modelPickerMockUI) PickModelEffort(_ context.Context, _ string, options []string, _ int, _ []string, _ int) (string, string, error) {
	if m.pickIdx < 0 || m.pickIdx >= len(options) {
		return "", "", nil
	}
	return options[m.pickIdx], m.pickedEffort, nil
}

// askOptionPickerUI mimics *TUI.AskQuestion after resolveAskAnswer: a numbered
// pick comes back as the option label text.
type askOptionPickerUI struct {
	mockUI
	askIdx int
}

func (u *askOptionPickerUI) AskQuestion(_ context.Context, _ string, options []string) (string, error) {
	if u.askIdx < 0 || u.askIdx >= len(options) {
		return "", nil
	}
	return options[u.askIdx], nil
}

func TestHandleModelCommand_PickerLabelSwitchesModel(t *testing.T) {
	reg, _ := llm.NewModelRegistry([]llm.ModelDef{
		{Name: "default", Provider: "openai", Model: "gpt-4o"},
		{Name: "claude-opus-5-6", Provider: "anthropic", Model: "claude-opus-5-6"},
	}, "default")
	ui := &modelPickerMockUI{pickIdx: 1, pickedEffort: "high"}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: reg},
		ui:           ui,
		sess:         &models.Session{},
		currentModel: "default",
	}
	r.handleModelCommand(context.Background(), "?")
	if r.currentModel != "claude-opus-5-6" {
		t.Fatalf("currentModel = %q, want claude-opus-5-6", r.currentModel)
	}
	if r.currentEffort != "high" || ui.statusEffort != "high" {
		t.Fatalf("effort = %q status = %q, want high", r.currentEffort, ui.statusEffort)
	}
	for _, m := range ui.infoMsgs {
		if strings.Contains(m, "未知模型") {
			t.Fatalf("picker selection must not report unknown model, got: %s", m)
		}
	}
}

func TestHandleModelCommand_PickerLabelViaAskQuestion(t *testing.T) {
	reg, _ := llm.NewModelRegistry([]llm.ModelDef{
		{Name: "default", Provider: "openai", Model: "gpt-4o"},
		{Name: "claude-opus-5-6", Provider: "anthropic", Model: "claude-opus-5-6"},
	}, "default")
	ui := &askOptionPickerUI{askIdx: 1}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: reg},
		ui:           ui,
		sess:         &models.Session{},
		currentModel: "default",
	}
	r.handleModelCommand(context.Background(), "?")
	if r.currentModel != "claude-opus-5-6" {
		t.Fatalf("currentModel = %q, want claude-opus-5-6", r.currentModel)
	}
	for _, m := range ui.infoMsgs {
		if strings.Contains(m, "未知模型") {
			t.Fatalf("option label must not report unknown model, got: %s", m)
		}
	}
}

func TestHandleModelCommand_EffortSyntaxAndPrecedence(t *testing.T) {
	store, cleanup := newTestStore(t)
	defer cleanup()
	sess, _ := store.Create(models.CreateOpts{Model: "glm-5.4"})

	reg, err := llm.NewModelRegistry([]llm.ModelDef{
		{Name: "glm-5.4", Provider: "anthropic", Model: "glm-5.4"},
		{Name: "opus", Provider: "anthropic", Model: "claude-opus-5", Effort: "medium"},
		{Name: "qwen3:32b", Provider: "ollama", Model: "qwen3:32b"},
	}, "glm-5.4")
	if err != nil {
		t.Fatalf("NewModelRegistry: %v", err)
	}

	ui := &mockUI{}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: reg, ReasoningEffort: ""},
		ui:           ui,
		sess:         sess,
		sessMgr:      store,
		currentModel: "glm-5.4",
	}

	// /model shows glm-5.4 default hint ("defaults to max").
	r.handleModelCommand(context.Background(), "")
	if !strings.Contains(ui.lastInfo(), "glm-5.4 默认 max") || !strings.Contains(ui.lastInfo(), "[推理: default(max)]") {
		t.Fatalf("/model should surface glm-5.4 default=max hint, got:\n%s", ui.lastInfo())
	}

	// /model low — sets effort on current model without changing model.
	r.handleModelCommand(context.Background(), "low")
	if r.currentModel != "glm-5.4" || r.currentReasoningEffort() != "low" || ui.statusEffort != "low" {
		t.Fatalf("after '/model low': model=%q effort=%q statusEffort=%q", r.currentModel, r.currentReasoningEffort(), ui.statusEffort)
	}

	// /model opus — switching to a different model without effort clears session override,
	// falling back to opus's models[].effort ("medium").
	r.handleModelCommand(context.Background(), "opus")
	if r.currentModel != "opus" || r.currentEffort != "" || r.currentReasoningEffort() != "medium" || ui.statusEffort != "medium" {
		t.Fatalf("after '/model opus': model=%q curEffort=%q effective=%q status=%q",
			r.currentModel, r.currentEffort, r.currentReasoningEffort(), ui.statusEffort)
	}

	// Runtime override must beat models[].effort ("medium").
	r.handleModelCommand(context.Background(), "opus xhigh")
	if r.currentReasoningEffort() != "xhigh" || ui.statusEffort != "xhigh" {
		t.Fatalf("session override should beat models[].effort, got effective=%q status=%q", r.currentReasoningEffort(), ui.statusEffort)
	}

	// Compact alias@effort syntax + colon-containing model alias preserved.
	r.handleModelCommand(context.Background(), "glm-5.4@max")
	if r.currentModel != "glm-5.4" || r.currentReasoningEffort() != "max" {
		t.Fatalf("after 'glm-5.4@max': model=%q effort=%q", r.currentModel, r.currentReasoningEffort())
	}
	r.handleModelCommand(context.Background(), "qwen3:32b")
	if r.currentModel != "qwen3:32b" || r.currentEffort != "" {
		t.Fatalf("colon alias 'qwen3:32b' should match exact model, got model=%q effort=%q", r.currentModel, r.currentEffort)
	}

	// Global ReasoningEffort fallback when neither session nor model sets effort.
	r.cfg.ReasoningEffort = "high"
	if got := r.currentReasoningEffort(); got != "high" {
		t.Fatalf("global ReasoningEffort fallback = %q, want high", got)
	}
}

func TestHandleCompactCommand_PersistsAndPreservesSkills(t *testing.T) {
	store, cleanup := newTestStore(t)
	defer cleanup()
	sess, err := store.Create(models.CreateOpts{Model: "default", CWD: "/tmp"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	initial := []models.Message{
		{Role: models.RoleHuman, Content: "task 1 " + strings.Repeat("a", 2000)},
		{Role: models.RoleAI, Content: "done 1 " + strings.Repeat("b", 2000)},
		{Role: models.RoleHuman, Content: "task 2 " + strings.Repeat("c", 2000)},
		{Role: models.RoleAI, Content: "done 2"},
	}
	for _, m := range initial {
		if err := store.AppendMessage(sess.ID, m); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
	sess.Messages, _ = store.LoadMessages(sess.ID)

	mock := &mockLLMProvider{response: "summary of task 1"}
	carry := agent.NewSessionCarry()
	carry.ApplySkill("golang", "use Go 1.26 idioms")
	ui := &mockUI{}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: newMockModelRegistry(mock)},
		ui:           ui,
		sess:         sess,
		sessMgr:      store,
		currentModel: "default",
		carry:        carry,
	}

	r.handleCompactCommand(context.Background(), "focus on task 1")
	if !strings.Contains(ui.lastInfo(), "上下文已压缩：4 → 3 条消息") {
		t.Fatalf("unexpected /compact output: %q", ui.lastInfo())
	}
	persisted, err := store.LoadMessages(sess.ID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	if len(persisted) != 3 || !strings.Contains(persisted[0].Content, "summary of task 1") {
		t.Fatalf("persisted messages not replaced: %+v", persisted)
	}
	if skills := r.carry.ActiveSkills(); len(skills) != 1 || skills[0] != "golang" {
		t.Fatalf("active skill should survive /compact, got %v", skills)
	}
}

type ctxAwareCompactProvider struct {
	reply  string
	onChat func(ctx context.Context) error
}

func (p *ctxAwareCompactProvider) Chat(ctx context.Context, _ llm.ChatRequest) (llm.ChatResponse, error) {
	if p.onChat != nil {
		if err := p.onChat(ctx); err != nil {
			return llm.ChatResponse{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return llm.ChatResponse{}, err
	}
	return llm.ChatResponse{
		Message: models.Message{Role: models.RoleAI, Content: p.reply},
	}, nil
}

func (p *ctxAwareCompactProvider) Stream(context.Context, llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	return nil, nil
}

func TestHandleCompactCommand_DrainsStaleInterruptAndHonorsLiveInterrupt(t *testing.T) {
	store, cleanup := newTestStore(t)
	defer cleanup()
	sess, err := store.Create(models.CreateOpts{Model: "default", CWD: "/tmp"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	initial := []models.Message{
		{Role: models.RoleHuman, Content: "turn 1 " + strings.Repeat("a", 2000)},
		{Role: models.RoleAI, Content: "reply 1 " + strings.Repeat("b", 2000)},
		{Role: models.RoleHuman, Content: "turn 2 " + strings.Repeat("c", 2000)},
		{Role: models.RoleAI, Content: "reply 2"},
	}
	for _, m := range initial {
		if err := store.AppendMessage(sess.ID, m); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
	sess.Messages, _ = store.LoadMessages(sess.ID)

	// 1. A stale remote-interrupt token buffered while idle must be drained
	// before /compact starts rather than immediately cancelling compaction.
	intCh := make(chan struct{}, 1)
	intCh <- struct{}{}
	prov := &ctxAwareCompactProvider{reply: "summary of turn 1"}
	ui := &mockUI{interruptCh: intCh}
	r := &ChatRepl{
		cfg:          ReplConfig{ModelRegistry: newMockModelRegistry(prov)},
		ui:           ui,
		sess:         sess,
		sessMgr:      store,
		currentModel: "default",
		carry:        agent.NewSessionCarry(),
	}

	r.handleCompactCommand(context.Background(), "")
	if ui.interrupted != 0 {
		t.Fatalf("stale interrupt token falsely interrupted /compact (interrupted=%d)", ui.interrupted)
	}
	if !strings.Contains(ui.lastInfo(), "上下文已压缩：4 → 3 条消息") {
		t.Fatalf("expected successful /compact, got info=%q", ui.lastInfo())
	}

	// 2. A genuine interrupt arriving while /compact is in flight must still cancel it.
	sess.Messages, _ = store.LoadMessages(sess.ID)
	sess.Messages = append(sess.Messages,
		models.Message{Role: models.RoleHuman, Content: "turn 3 " + strings.Repeat("d", 2000)},
		models.Message{Role: models.RoleAI, Content: "reply 3"},
	)
	beforeLive := len(sess.Messages)
	prov.onChat = func(ctx context.Context) error {
		intCh <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}
	r.handleCompactCommand(context.Background(), "")
	if ui.interrupted != 1 {
		t.Fatalf("live interrupt did not trigger RenderInterrupted (interrupted=%d)", ui.interrupted)
	}
	if len(r.sess.Messages) != beforeLive {
		t.Fatalf("interrupted /compact mutated session messages: got %d, want %d", len(r.sess.Messages), beforeLive)
	}
}

// TestMainAgentMaxTokens_UsesSharedConstant pins that the main (interactive
// REPL) agent's MaxTokens comes from agent.ResolveMaxOutputTokens, the same
// resolver pkg/commands/chat.go's subagentMaxTokens uses. Before this fix
// the main agent never set MaxTokens at all and silently ran at the
// provider default (8192 for Anthropic) — the exact truncation exposure the
// subagent limit was raised to avoid, left in place for the agent the user
// actually talks to. This test, together with
// TestSubagentMaxTokens_UsesSharedConstant in pkg/commands, would fail if
// either wiring point were changed to a literal instead of the shared
// resolver, catching the two silently drifting apart.
func TestMainAgentMaxTokens_UsesSharedConstant(t *testing.T) {
	t.Setenv(agent.EnvMaxOutputTokens, "")
	got := mainAgentMaxTokens()
	if got == nil {
		t.Fatal("mainAgentMaxTokens() = nil, want a pointer to agent.DefaultMaxOutputTokens")
	}
	if *got != agent.DefaultMaxOutputTokens {
		t.Errorf("mainAgentMaxTokens() = %d, want agent.DefaultMaxOutputTokens (%d)", *got, agent.DefaultMaxOutputTokens)
	}
}

// TestMainAgentMaxTokens_ExplicitSettingWins pins that a valid
// DEEPAI_MAX_OUTPUT_TOKENS setting reaches the main agent's MaxTokens,
// not just the default.
func TestMainAgentMaxTokens_ExplicitSettingWins(t *testing.T) {
	t.Setenv(agent.EnvMaxOutputTokens, "40000")
	got := mainAgentMaxTokens()
	if got == nil {
		t.Fatal("mainAgentMaxTokens() = nil, want a pointer to 40000")
	}
	if *got != 40000 {
		t.Errorf("mainAgentMaxTokens() = %d, want 40000 (explicit setting)", *got)
	}
}

// TestMainAgentMaxTokens_MatchesResolver pins mainAgentMaxTokens to
// agent.ResolveMaxOutputTokens under both a valid override and an invalid
// one, so the main-agent wiring can never be changed to bypass the resolver
// (e.g. reading agent.DefaultMaxOutputTokens directly again) without this
// test catching the divergence.
func TestMainAgentMaxTokens_MatchesResolver(t *testing.T) {
	for _, raw := range []string{"", "50000", "not-a-number", "-5"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv(agent.EnvMaxOutputTokens, raw)
			want := agent.ResolveMaxOutputTokens()
			got := mainAgentMaxTokens()
			if got == nil || *got != want {
				t.Errorf("mainAgentMaxTokens() = %v, want pointer to agent.ResolveMaxOutputTokens() = %d", got, want)
			}
		})
	}
}

func TestHandleSlashCommand_SkillPreloadAndHelp(t *testing.T) {
	dir := t.TempDir()
	writeSkill := func(sub, content string) {
		d := filepath.Join(dir, sub)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "SKILL.md"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeSkill("zig", "---\nname: zig\ndescription: Zig 0.17 patterns\n---\n\nZIG_SKILL_BODY\n")
	writeSkill("golang", "---\nname: golang\ndescription: Go 1.26 patterns\n---\n\nGO_SKILL_BODY\n")
	writeSkill("bg", "---\nname: bg\ndescription: Hidden\nuser-invocable: false\n---\n\nHIDDEN_BODY\n")

	skillReg := skill.NewRegistry()
	if err := skillReg.LoadFromDir(dir); err != nil {
		t.Fatal(err)
	}

	ui := &mockUI{}
	r := &ChatRepl{
		cfg:   ReplConfig{SkillRegistry: skillReg},
		ui:    ui,
		carry: agent.NewSessionCarry(),
	}

	r.handleSlashCommand(context.Background(), SlashCommand{Name: "help"})
	help := ui.lastInfo()
	if !strings.Contains(help, "/zig") || !strings.Contains(help, "/golang") || strings.Contains(help, "/bg") {
		t.Fatalf("unexpected /help skills section:\n%s", help)
	}

	r.handleSlashCommand(context.Background(), SlashCommand{Name: "zig"})
	if !strings.Contains(ui.lastInfo(), "使用技能：zig") {
		t.Fatalf("expected 使用技能 notice for /zig, got %q", ui.lastInfo())
	}
	r.handleSlashCommand(context.Background(), SlashCommand{Name: "golang"})
	if !strings.Contains(ui.lastInfo(), "使用技能：golang") {
		t.Fatalf("expected 使用技能 notice for /golang, got %q", ui.lastInfo())
	}

	r.handleSlashCommand(context.Background(), SlashCommand{Name: "status"})
	if !strings.Contains(ui.lastInfo(), "已激活技能：zig, golang") {
		t.Fatalf("expected active skills in /status, got:\n%s", ui.lastInfo())
	}

	r.handleSlashCommand(context.Background(), SlashCommand{Name: "bg"})
	if !strings.Contains(ui.infoMsgs[len(ui.infoMsgs)-2], "未知命令：/bg") {
		t.Fatalf("expected /bg to be rejected as unknown command, got %v", ui.infoMsgs)
	}
}

type noopTurnProvider struct{}

func (p *noopTurnProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{Message: models.Message{Role: models.RoleAI, Content: "ok"}}, nil
}

func (p *noopTurnProvider) Stream(context.Context, llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	ch := make(chan llm.StreamChunk, 1)
	ch <- llm.StreamChunk{Message: &models.Message{Role: models.RoleAI, Content: "done"}, Done: true, Stop: "stop"}
	close(ch)
	return ch, nil
}

func TestRunTurn_ShowsUsingSkillsForCarriedAndPluginCommands(t *testing.T) {
	r, ui := newSessionCarryTestRepl(t, &noopTurnProvider{})
	r.setLockedSession(r.sess.ID)

	pluginRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(pluginRoot, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginRoot, ".claude-plugin", "plugin.json"), []byte(`{"name":"code-review"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	prSkillDir := filepath.Join(pluginRoot, "skills", "pr-review")
	if err := os.MkdirAll(prSkillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prSkillDir, "SKILL.md"), []byte("---\nname: pr-review\ndescription: Review PRs\n---\n\nPR_REVIEW_BODY\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", t.TempDir())
	skillReg := skill.NewRegistry()
	skillReg.LoadAllReported("", []string{pluginRoot})
	r.cfg.SkillRegistry = skillReg
	r.cfg.Commands = map[string]Command{
		"code-review:pr": {Name: "code-review:pr", Body: "Review $ARGUMENTS", Source: "plugin"},
	}

	r.carry.ApplySkill("pr-review", "PR_REVIEW_BODY")
	if err := r.runTurn(context.Background(), "check #3", nil, false); err != nil {
		t.Fatalf("runTurn: %v", err)
	}
	joined := strings.Join(ui.infoMsgs, "\n")
	if !strings.Contains(joined, "使用技能：pr-review (plugin: code-review)") {
		t.Fatalf("expected carried plugin skill notice in turn, got:\n%s", joined)
	}

	r.clearSession()
	ui.infoMsgs = nil
	if err := r.runTurn(context.Background(), "plain turn", nil, false); err != nil {
		t.Fatalf("runTurn after clear: %v", err)
	}
	if strings.Contains(strings.Join(ui.infoMsgs, "\n"), "使用技能：") {
		t.Fatalf("expected no 使用技能 notice after /clear, got:\n%s", strings.Join(ui.infoMsgs, "\n"))
	}

	ui.infoMsgs = nil
	r.handleFileCommand(context.Background(), SlashCommand{Name: "code-review:pr", Args: "3"}, r.cfg.Commands["code-review:pr"])
	if !strings.Contains(strings.Join(ui.infoMsgs, "\n"), "使用技能：/code-review:pr（插件：code-review）") {
		t.Fatalf("expected plugin command notice, got:\n%s", strings.Join(ui.infoMsgs, "\n"))
	}
}

type overflowOnceTurnProvider struct {
	calls int
}

func (p *overflowOnceTurnProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{Message: models.Message{Role: models.RoleAI, Content: "summary"}}, nil
}

func (p *overflowOnceTurnProvider) Stream(context.Context, llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	p.calls++
	if p.calls == 1 {
		return nil, errors.New("Error 400: The input token count (210000) exceeds the maximum number of tokens allowed (200000).")
	}
	ch := make(chan llm.StreamChunk, 1)
	ch <- llm.StreamChunk{
		Message: &models.Message{Role: models.RoleAI, Content: "recovered"},
		Usage:   &llm.Usage{InputTokens: 12000, OutputTokens: 20, TotalTokens: 12020},
		Done:    true,
		Stop:    "stop",
	}
	close(ch)
	return ch, nil
}

func TestRepl_PersistsOverflowCompactedPrefixAndReportsWindowedStatus(t *testing.T) {
	prov := &overflowOnceTurnProvider{}
	r, _ := newSessionCarryTestRepl(t, prov)
	r.setLockedSession(r.sess.ID)
	r.cfg.KeepFullTurns = 2
	r.cfg.ContextWindow = 100000

	for _, tag := range []string{"1", "2", "3"} {
		body := strings.Repeat("archived ", 4000)
		if tag == "3" {
			body = strings.Repeat("inwindow ", 3000)
		}
		for _, m := range []models.Message{
			{ID: "u" + tag, SessionID: r.sess.ID, Role: models.RoleHuman, Content: "turn " + tag},
			{ID: "a" + tag, SessionID: r.sess.ID, Role: models.RoleAI, Content: body},
		} {
			if err := r.sessMgr.AppendMessage(r.sess.ID, m); err != nil {
				t.Fatalf("AppendMessage: %v", err)
			}
			r.sess.Messages = append(r.sess.Messages, m)
		}
	}

	fullRawTokens := agent.EstimateMessagesTokens(r.sess.Messages)
	activeBeforeTurn := agent.EstimateActiveContextTokens(r.sess.Messages, r.cfg.KeepFullTurns, r.carry)
	if activeBeforeTurn >= fullRawTokens {
		t.Fatalf("active windowed tokens (%d) should be smaller than raw archived transcript (%d)", activeBeforeTurn, fullRawTokens)
	}

	if err := r.runTurn(context.Background(), "turn 4 trigger overflow", nil, false); err != nil {
		t.Fatalf("runTurn: %v", err)
	}

	persisted, err := r.sessMgr.LoadMessages(r.sess.ID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	if len(persisted) != len(r.sess.Messages) {
		t.Fatalf("persisted count = %d, want %d", len(persisted), len(r.sess.Messages))
	}
	if !strings.HasSuffix(persisted[5].Content, " [...]") {
		t.Fatalf("expected compacted prefix message a3 to be persisted to SQLite, got len=%d", len(persisted[5].Content))
	}

	status := r.statusText()
	if !strings.Contains(status, "约 12.0k / 100k token（12%）") {
		t.Fatalf("expected /status to reflect provider-anchored active context (~12.0k), got:\n%s", status)
	}
}

func TestRepl_ContinuationCompactionDoesNotPersistSyntheticNudge(t *testing.T) {
	prov := &overflowOnceTurnProvider{}
	r, _ := newSessionCarryTestRepl(t, prov)
	r.setLockedSession(r.sess.ID)
	r.cfg.KeepFullTurns = 4
	r.cfg.ContextWindow = 100000

	seed := []models.Message{
		{ID: "u1", SessionID: r.sess.ID, Role: models.RoleHuman, Content: "turn 1"},
		{ID: "a1", SessionID: r.sess.ID, Role: models.RoleAI, Content: strings.Repeat("inwindow ", 3000)},
	}
	for _, m := range seed {
		if err := r.sessMgr.AppendMessage(r.sess.ID, m); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
		r.sess.Messages = append(r.sess.Messages, m)
	}

	if err := r.continueTurn(context.Background()); err != nil {
		t.Fatalf("continueTurn: %v", err)
	}

	persisted, err := r.sessMgr.LoadMessages(r.sess.ID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	for _, m := range persisted {
		if strings.Contains(m.Content, "Continue from where you left off.") {
			t.Fatalf("synthetic continuation nudge leaked into persisted SQLite history: %+v", m)
		}
	}
	if len(persisted) != 3 {
		t.Fatalf("persisted len = %d, want 3 (u1, compacted a1, recovered reply)", len(persisted))
	}
	if !strings.HasSuffix(persisted[1].Content, " [...]") {
		t.Fatalf("expected compacted prefix a1 in SQLite, got len=%d", len(persisted[1].Content))
	}

	// A later normal turn that triggers another in-place compaction must also keep the earlier ephemeral nudge out of SQLite.
	r.sess.Messages[len(r.sess.Messages)-1].Content = strings.Repeat("later ", 3000)
	prov.calls = 0
	if err := r.runTurn(context.Background(), "follow-up turn", nil, false); err != nil {
		t.Fatalf("follow-up runTurn: %v", err)
	}
	persistedAfter, err := r.sessMgr.LoadMessages(r.sess.ID)
	if err != nil {
		t.Fatalf("LoadMessages after follow-up: %v", err)
	}
	for _, m := range persistedAfter {
		if strings.Contains(m.Content, "Continue from where you left off.") {
			t.Fatalf("earlier synthetic continuation nudge leaked on subsequent compaction: %+v", m)
		}
	}
}
