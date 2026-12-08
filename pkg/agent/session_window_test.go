package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
	"github.com/millken/deepai/pkg/tools/builtin"
)

func TestResolveKeepFullTurns(t *testing.T) {
	if got := ResolveKeepFullTurns(0); got != DefaultKeepFullTurns {
		t.Fatalf("absent config = %d, want default %d", got, DefaultKeepFullTurns)
	}
	if got := ResolveKeepFullTurns(-1); got != 0 {
		t.Fatalf("negative config = %d, want window disabled", got)
	}
	if got := ResolveKeepFullTurns(4); got != 4 {
		t.Fatalf("explicit config = %d, want 4", got)
	}
}

func TestSplitKept_DropsWholeTurns(t *testing.T) {
	var msgs []models.Message
	msgs = append(msgs, models.Message{
		Role:     models.RoleHuman,
		Content:  "injected",
		Metadata: map[string]string{metaAgentInjected: "true"},
	})
	for i := 1; i <= 4; i++ {
		msgs = append(msgs,
			models.Message{Role: models.RoleHuman, Content: fmt.Sprintf("u%d", i)},
			models.Message{Role: models.RoleAI, Content: fmt.Sprintf("a%d", i)},
		)
	}
	boundary, kept := splitKept(msgs, 2)
	if boundary != 2 {
		t.Fatalf("boundary = %d, want 2", boundary)
	}
	if kept[0].Content != "u3" {
		t.Fatalf("kept starts at %q, want u3", kept[0].Content)
	}
	blob := joinContents(kept)
	if strings.Contains(blob, "u1") || strings.Contains(blob, "u2") || strings.Contains(blob, "injected") {
		t.Fatalf("dropped turns leaked into the window: %s", blob)
	}
	if _, all := splitKept(msgs, 0); len(all) != len(msgs) {
		t.Fatal("keep <= 0 must return the transcript unchanged")
	}
	if b, _ := splitKept(msgs, 10); b != 0 {
		t.Fatalf("short transcript boundary = %d, want 0", b)
	}
}

func TestSessionSummary_StaleJobDoesNotClobber(t *testing.T) {
	s := &sessionSummary{}
	id1, _, ok := s.begin(3)
	if !ok {
		t.Fatal("begin")
	}
	if _, _, ok := s.begin(4); ok {
		t.Fatal("a second job started while one was in flight")
	}
	if !s.complete(id1, "A", 3) {
		t.Fatal("complete")
	}
	if s.complete(id1, "B", 3) {
		t.Fatal("completing the same id twice published again")
	}

	id2, prev, ok := s.begin(5)
	if !ok || prev != "A" {
		t.Fatalf("second begin ok=%v prev=%q", ok, prev)
	}
	if s.complete(id1, "STALE", 5) {
		t.Fatal("stale id published over the in-flight job")
	}
	if s.complete(id2, "BACK", 2) {
		t.Fatal("complete moved covered backwards")
	}
	text, covered, busy := s.snapshot()
	if text != "A" || covered != 3 || !busy {
		t.Fatalf("after rejected complete: text=%q covered=%d busy=%v", text, covered, busy)
	}
	if !s.complete(id2, "C", 5) {
		t.Fatal("in-flight complete")
	}
	text, covered, busy = s.snapshot()
	if text != "C" || covered != 5 || busy {
		t.Fatalf("after fresh complete: text=%q covered=%d busy=%v", text, covered, busy)
	}

	id3, _, ok := s.begin(6)
	if !ok {
		t.Fatal("begin after success")
	}
	s.abort(id3)
	if _, _, ok := s.begin(6); !ok {
		t.Fatal("begin after abort")
	}
}

func TestPromptAssembly_SummaryThenRecentTurns(t *testing.T) {
	p := &promptCaptureProvider{}
	reg := tools.NewRegistry()
	if err := reg.Register(models.Tool{
		Name:        "probe_tool_schema",
		Description: "probe",
		InputSchema: map[string]any{"type": "object"},
		Handler: func(context.Context, models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	carry := NewSessionCarry()
	a := New(AgentConfig{
		LLMProvider:   p,
		Tools:         reg,
		KeepFullTurns: 2,
		Session:       carry,
		SystemPrompt:  "BASE_SYSTEM",
	})
	a.summary.text = "OLD_SUMMARY"
	a.summary.covered = 3

	var msgs []models.Message
	for i := 1; i <= 5; i++ {
		msgs = append(msgs, models.Message{Role: models.RoleHuman, Content: fmt.Sprintf("turn-%d", i)})
		if i < 5 {
			msgs = append(msgs, models.Message{Role: models.RoleAI, Content: fmt.Sprintf("ack-%d", i)})
		}
	}
	result, err := a.Run(context.Background(), "s1", msgs)
	if err != nil {
		t.Fatal(err)
	}
	got := p.snapshot()
	if len(got) != 1 {
		t.Fatalf("requests = %d, want 1", len(got))
	}
	req := got[0]
	if strings.Contains(req.system, "OLD_SUMMARY") || strings.Contains(req.system, "turn-1") {
		t.Fatalf("session summary leaked into the system prompt: %q", req.system)
	}
	if !strings.Contains(req.system, "BASE_SYSTEM") {
		t.Fatalf("system prompt = %q", req.system)
	}
	if len(req.messages) < 3 {
		t.Fatalf("messages = %#v", req.messages)
	}
	head := req.messages[0]
	if head.Metadata[metaSessionSummary] != "true" {
		t.Fatal("first message is not the session summary")
	}
	if !strings.Contains(head.Content, "OLD_SUMMARY") || !strings.Contains(head.Content, "Session summary") {
		t.Fatalf("summary message = %q", head.Content)
	}
	if strings.Contains(head.Content, "turn-1") || strings.Contains(head.Content, "probe_tool_schema") {
		t.Fatalf("summary inlined a dropped turn or a tool schema: %q", head.Content)
	}
	body := joinContents(req.messages[1:])
	if strings.Contains(body, "turn-1") || strings.Contains(body, "turn-3") {
		t.Fatalf("verbatim window contains a dropped turn: %s", body)
	}
	i4 := strings.Index(body, "turn-4")
	i5 := strings.Index(body, "turn-5")
	if i4 < 0 || i5 < 0 || i4 > i5 {
		t.Fatalf("recent turns out of order: %s", body)
	}
	last := req.messages[len(req.messages)-1].Content
	if !strings.Contains(last, time.Now().Format("2006-01-02")) {
		t.Fatalf("last message is not the current-turn note: %q", last)
	}
	foundTool := false
	for _, name := range req.tools {
		if name == "probe_tool_schema" {
			foundTool = true
		}
	}
	if !foundTool {
		t.Fatalf("tool schemas missing from the request: %v", req.tools)
	}
	for _, m := range result.Messages {
		if strings.Contains(m.Content, "Session summary of user turns") {
			t.Fatal("session summary was written into canonical history")
		}
	}
	if !strings.Contains(joinContents(result.Messages), "turn-1") {
		t.Fatal("canonical history lost the dropped turn")
	}
}

func TestSessionSummary_DoesNotBlockTheTurn(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	sum := &gateSummarizer{started: started, release: release, text: "SUM"}
	p := &promptCaptureProvider{}
	a := New(AgentConfig{
		LLMProvider:   p,
		Tools:         tools.NewRegistry(),
		KeepFullTurns: 1,
		Summarizer:    sum,
		Session:       NewSessionCarry(),
	})
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: "turn-1"},
		{Role: models.RoleAI, Content: "ack-1"},
		{Role: models.RoleHuman, Content: "turn-2"},
		{Role: models.RoleAI, Content: "ack-2"},
		{Role: models.RoleHuman, Content: "turn-3"},
	}
	done := make(chan error, 1)
	go func() {
		_, err := a.Run(context.Background(), "s1", msgs)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("summary job did not start")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run blocked on the summary model")
	}
	first := p.snapshot()[0]
	blob := joinContents(first.messages)
	if strings.Contains(blob, "turn-1") || strings.Contains(blob, "SUM") {
		t.Fatalf("first request saw dropped turns or a summary that had not finished: %s", blob)
	}
	if !strings.Contains(blob, "turn-3") || !strings.Contains(blob, "still being consolidated") {
		t.Fatalf("first request = %s", blob)
	}

	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for {
		text, covered, busy := a.summary.snapshot()
		if text == "SUM" && covered == 2 && !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("summary did not land: text=%q covered=%d busy=%v", text, covered, busy)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A later turn is a new Agent. The summary lives on the shared carry.
	a2 := New(AgentConfig{
		LLMProvider:   p,
		Tools:         tools.NewRegistry(),
		KeepFullTurns: 1,
		Session:       a.session,
	})
	if _, err := a2.Run(context.Background(), "s1", msgs); err != nil {
		t.Fatal(err)
	}
	second := p.snapshot()[1]
	if !strings.Contains(second.messages[0].Content, "SUM") {
		t.Fatalf("later request missed the summary: %q", second.messages[0].Content)
	}
	if strings.Contains(joinContents(second.messages[1:]), "turn-1") {
		t.Fatal("later request inlined a summarized turn")
	}
}

func TestLLMSessionSummarizer_UsesSeparateChat(t *testing.T) {
	p := &chatOnlyProvider{reply: " merged "}
	s := NewLLMSessionSummarizer(p, "cheap-model")
	got, err := s.Summarize(context.Background(), "previous text", "human: turn-1")
	if err != nil {
		t.Fatal(err)
	}
	if got != "merged" {
		t.Fatalf("summary = %q", got)
	}
	if p.req.Model != "cheap-model" {
		t.Fatalf("model = %q", p.req.Model)
	}
	if !strings.Contains(p.req.SystemPrompt, "consolidat") {
		t.Fatalf("system prompt = %q", p.req.SystemPrompt)
	}
	body := p.req.Messages[0].Content
	if !strings.Contains(body, "previous text") || !strings.Contains(body, "human: turn-1") {
		t.Fatalf("summarizer input = %q", body)
	}
}

func TestRecallOutput_StaysInPromptAfterOffload(t *testing.T) {
	dir := t.TempDir()
	body := strings.Repeat("RECALLED_BODY_", (maxToolContentBytes/len("RECALLED_BODY_"))+8)
	if len(body) <= maxToolContentBytes || len(body) <= offloadThresholdBytes {
		t.Fatalf("fixture is %d bytes, want above both caps", len(body))
	}
	if err := os.WriteFile(filepath.Join(dir, "call-recall.txt"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	if err := reg.Register(builtin.RecallOutputTool(dir)); err != nil {
		t.Fatal(err)
	}
	p := &recallThenStopProvider{}
	a := New(AgentConfig{
		LLMProvider:  p,
		Tools:        reg,
		OffloadDir:   dir,
		OffloadBytes: 64,
	})
	result, err := a.Run(context.Background(), "s1", []models.Message{
		{Role: models.RoleHuman, Content: "need the full output"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	for _, m := range result.Messages {
		if m.Role == models.RoleTool {
			stored = m.Content
			break
		}
	}
	if len(stored) >= len(body) || len(stored) > 64*1024+400 {
		t.Fatalf("stored tool content = %d bytes, body = %d; recall must return a capped page", len(stored), len(body))
	}
	if !strings.HasPrefix(stored, "RECALLED_BODY_") {
		t.Fatalf("page does not start at the beginning of the file: %.80q", stored)
	}
	if !strings.Contains(stored, "Next chunk starts at offset") {
		t.Fatalf("capped page missing the next-offset notice: %.200q", stored)
	}
	if strings.Contains(stored, "[offloaded:") || strings.Contains(stored, "[truncated:") {
		t.Fatal("recalled page was stubbed or clipped again by the store cap")
	}
	follow := joinContents(p.followUp())
	if !strings.Contains(follow, "RECALLED_BODY_") || !strings.Contains(follow, "Next chunk starts at offset") {
		t.Fatal("the next provider request did not contain the recalled page")
	}
	if strings.Contains(follow, "[offloaded:") || strings.Contains(follow, body) {
		t.Fatal("the next provider request inlined the whole file or an offload stub")
	}
}

func TestWindow_PressureTrimsBeforeFirstRequest(t *testing.T) {
	old := strings.Repeat("Q", 12000) + "ERR_TAIL"
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: "turn-1"},
		{Role: models.RoleTool, Content: old, ToolResult: &models.ToolResult{CallID: "c1", ToolName: "bash", Content: old}},
		{Role: models.RoleHuman, Content: "turn-2"},
		{Role: models.RoleTool, Content: old, ToolResult: &models.ToolResult{CallID: "c2", ToolName: "bash", Content: old}},
		{Role: models.RoleHuman, Content: "CURRENT_TURN_OK"},
		{Role: models.RoleTool, Content: "CURRENT_TOOL_FULL", ToolResult: &models.ToolResult{CallID: "c3", ToolName: "bash", Content: "CURRENT_TOOL_FULL"}},
	}
	p := &promptCaptureProvider{}
	a := New(AgentConfig{
		LLMProvider:    p,
		Tools:          tools.NewRegistry(),
		KeepFullTurns:  3,
		ContextWindow:  2500,
		SystemPrompt:   "sys",
		NonInteractive: true,
	})
	result, err := a.Run(context.Background(), "s1", msgs)
	if err != nil {
		t.Fatal(err)
	}
	got := p.snapshot()
	if len(got) != 1 {
		t.Fatalf("provider calls = %d, want the first request to fit without an overflow retry", len(got))
	}
	est := estimateTokens(got[0].messages, got[0].system, 0) + a.toolSchemaTokens()
	if est >= a.windowBudget() {
		t.Fatalf("first request is %d tokens, budget %d", est, a.windowBudget())
	}
	blob := joinContents(got[0].messages)
	if strings.Count(blob, "Q") >= 12000 {
		t.Fatal("an older tool body was sent in full")
	}
	if !strings.Contains(blob, "ERR_TAIL") || !strings.Contains(blob, "CURRENT_TURN_OK") || !strings.Contains(blob, "CURRENT_TOOL_FULL") {
		t.Fatalf("trim dropped the error tail or the current turn: %s", blob)
	}
	if strings.Count(joinContents(result.Messages), "Q") < 24000 {
		t.Fatal("canonical history was rewritten while trimming the view")
	}
}

func TestWindow_CurrentTurnPressureTrimsBeforeFirstRequest(t *testing.T) {
	toolBody := func(tag string) string {
		return strings.Repeat(tag, 12*1024) + "ERR_" + tag
	}
	var msgs []models.Message
	msgs = append(msgs, models.Message{Role: models.RoleHuman, Content: "CURRENT_TURN_OK"})
	for i, tag := range []string{"A", "B", "C", "D"} {
		body := toolBody(tag)
		msgs = append(msgs, models.Message{
			Role:       models.RoleTool,
			Content:    body,
			ToolResult: &models.ToolResult{CallID: fmt.Sprintf("c%d", i), ToolName: "bash", Content: body},
		})
	}
	p := &promptCaptureProvider{}
	a := New(AgentConfig{
		LLMProvider:    p,
		Tools:          tools.NewRegistry(),
		KeepFullTurns:  10,
		ContextWindow:  6000,
		SystemPrompt:   "sys",
		NonInteractive: true,
	})
	result, err := a.Run(context.Background(), "s1", msgs)
	if err != nil {
		t.Fatal(err)
	}
	got := p.snapshot()
	if len(got) != 1 {
		t.Fatalf("provider calls = %d, want the first request to fit without an overflow retry", len(got))
	}
	est := estimateTokens(got[0].messages, got[0].system, 0) + a.toolSchemaTokens()
	if est >= a.windowBudget() {
		t.Fatalf("first request is %d tokens, budget %d", est, a.windowBudget())
	}
	blob := joinContents(got[0].messages)
	if !strings.Contains(blob, "CURRENT_TURN_OK") {
		t.Fatal("current user message was trimmed")
	}
	for _, tag := range []string{"A", "B", "C", "D"} {
		if !strings.Contains(blob, "ERR_"+tag) {
			t.Fatalf("sent view dropped the tail of tool %s", tag)
		}
	}
	if strings.Count(blob, "A") >= 12*1024 {
		t.Fatal("an early tool result in the current turn was sent in full")
	}
	latest := toolBody("D")
	if !strings.Contains(blob, latest) {
		t.Fatal("the latest tool result was trimmed while older calls could absorb the pressure")
	}
	stored := joinContents(result.Messages)
	if strings.Count(stored, "A") < 12*1024 || !strings.Contains(stored, latest) {
		t.Fatal("canonical history was rewritten while trimming the current turn")
	}
}

func TestWindow_KeptTurnsAreNotAged(t *testing.T) {
	big := strings.Repeat("X", 8000)
	var msgs []models.Message
	msgs = append(msgs,
		models.Message{Role: models.RoleHuman, Content: "turn-1"},
		models.Message{Role: models.RoleTool, Content: big, ToolResult: &models.ToolResult{CallID: "c1", ToolName: "bash", Content: big}},
		models.Message{Role: models.RoleHuman, Content: "turn-2"},
		models.Message{Role: models.RoleAI, Content: strings.Repeat("B", 2000)},
		models.Message{Role: models.RoleTool, Content: big, ToolResult: &models.ToolResult{CallID: "c2", ToolName: "bash", Content: big}},
		models.Message{Role: models.RoleHuman, Content: "turn-3"},
	)
	aging := &AgingConfig{Enabled: true, MinContextPressure: 0}

	windowed := &promptCaptureProvider{}
	a := New(AgentConfig{LLMProvider: windowed, KeepFullTurns: 2, Aging: aging})
	if _, err := a.Run(context.Background(), "s1", msgs); err != nil {
		t.Fatal(err)
	}
	got := joinContents(windowed.snapshot()[0].messages)
	if strings.Contains(got, "turn-1") {
		t.Fatal("window kept a dropped turn")
	}
	if strings.Count(got, "X") < len(big) {
		t.Fatal("kept turn's tool result was aged inside the window")
	}
	if strings.Contains(got, "re-call bash") {
		t.Fatal("aging hint landed inside the verbatim window")
	}

	aged := &promptCaptureProvider{}
	full := New(AgentConfig{LLMProvider: aged, Aging: aging})
	if _, err := full.Run(context.Background(), "s1", msgs); err != nil {
		t.Fatal(err)
	}
	fullText := joinContents(aged.snapshot()[0].messages)
	if !strings.Contains(fullText, "re-call bash") {
		t.Fatal("window off: expected aging to still trim the previous turn's tool result")
	}
}

func TestCompactOnOverflow_DoesNotRewriteUnsentHistory(t *testing.T) {
	huge := strings.Repeat("OLDDATA", 4000)
	var msgs []models.Message
	for i := 0; i < 6; i++ {
		msgs = append(msgs,
			models.Message{Role: models.RoleHuman, Content: fmt.Sprintf("old-%d", i)},
			models.Message{Role: models.RoleTool, Content: huge, ToolResult: &models.ToolResult{CallID: fmt.Sprintf("c%d", i), ToolName: "bash", Content: huge}},
		)
	}
	msgs = append(msgs, models.Message{Role: models.RoleHuman, Content: "current-turn"})
	a := New(AgentConfig{KeepFullTurns: 1})
	out, ok := a.compactOnOverflow(msgs, "sys", 1, "test")
	if ok {
		t.Fatal("compaction shrunk history the window does not send")
	}
	if !strings.Contains(joinContents(out), "OLDDATA") {
		t.Fatal("unsent history was rewritten")
	}
}

func TestOffloadStub_RecallRoundTrip(t *testing.T) {
	dir := t.TempDir()
	a := New(AgentConfig{OffloadBytes: 64, OffloadDir: dir})
	var body strings.Builder
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&body, "HEADLINE %d\n", i)
	}
	body.WriteString("FAIL_TAIL\n")
	original := body.String()
	result := models.ToolResult{CallID: "call-9", ToolName: "bash", Content: original}
	if !a.offloadIfNeeded(&result, dir) {
		t.Fatal("expected offload")
	}
	if !strings.HasPrefix(result.Content, "[offloaded: full output (") {
		t.Fatalf("stub = %q", result.Content)
	}
	if !strings.Contains(result.Content, "ref: call-9") || !strings.Contains(result.Content, "recall_output") {
		t.Fatalf("stub missing ref: %q", result.Content)
	}
	if !strings.Contains(result.Content, "FAIL_TAIL") {
		t.Fatalf("stub dropped the tail: %q", result.Content)
	}
	if strings.Contains(result.Content, "HEADLINE 0") {
		t.Fatalf("stub inlined the head: %q", result.Content)
	}
	if len(result.Content) >= len(original) {
		t.Fatalf("stub is not smaller: %d >= %d", len(result.Content), len(original))
	}

	tool := builtin.RecallOutputTool(dir)
	got, err := tool.Handler(context.Background(), models.ToolCall{
		ID: "r1", Name: "recall_output", Arguments: map[string]any{"ref": "call-9"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != original {
		t.Fatal("recall did not return the stored body")
	}

	for _, ref := range []string{"../secret", "call-9/../../secret", dir + "/../secret"} {
		if _, err := tool.Handler(context.Background(), models.ToolCall{
			ID: "bad", Name: "recall_output", Arguments: map[string]any{"ref": ref},
		}); err == nil {
			t.Fatalf("ref %q escaped the offload directory", ref)
		}
	}

	disabled := New(AgentConfig{OffloadBytes: -1})
	big := models.ToolResult{CallID: "big", ToolName: "bash", Content: strings.Repeat("x", offloadThresholdBytes+32)}
	if disabled.offloadIfNeeded(&big, dir) {
		t.Fatal("negative offload threshold still offloaded")
	}
}

type promptCapture struct {
	system   string
	tools    []string
	messages []models.Message
}

type promptCaptureProvider struct {
	mu   sync.Mutex
	reqs []promptCapture
}

func (p *promptCaptureProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (p *promptCaptureProvider) Stream(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	snap := promptCapture{system: req.SystemPrompt, messages: append([]models.Message(nil), req.Messages...)}
	for _, tool := range req.Tools {
		snap.tools = append(snap.tools, tool.Name)
	}
	p.mu.Lock()
	p.reqs = append(p.reqs, snap)
	p.mu.Unlock()
	ch := make(chan llm.StreamChunk, 1)
	go func() {
		defer close(ch)
		ch <- llm.StreamChunk{Message: &models.Message{Role: models.RoleAI, Content: "done"}, Done: true}
	}()
	return ch, nil
}

func (p *promptCaptureProvider) snapshot() []promptCapture {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]promptCapture, len(p.reqs))
	copy(out, p.reqs)
	return out
}

type recallThenStopProvider struct {
	n    int
	next []models.Message
}

func (p *recallThenStopProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (p *recallThenStopProvider) Stream(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	p.n++
	snap := append([]models.Message(nil), req.Messages...)
	callN := p.n
	ch := make(chan llm.StreamChunk, 1)
	go func() {
		defer close(ch)
		if callN == 1 {
			ch <- llm.StreamChunk{
				ToolCalls: []models.ToolCall{{
					ID:        "call-recall",
					Name:      "recall_output",
					Arguments: map[string]any{"ref": "call-recall"},
				}},
				Stop: "tool_calls",
				Done: true,
			}
			return
		}
		p.next = snap
		ch <- llm.StreamChunk{Message: &models.Message{Role: models.RoleAI, Content: "done"}, Done: true}
	}()
	return ch, nil
}

func (p *recallThenStopProvider) followUp() []models.Message {
	return p.next
}

type gateSummarizer struct {
	started chan struct{}
	release chan struct{}
	text    string
	once    sync.Once
}

func (g *gateSummarizer) Summarize(ctx context.Context, _, _ string) (string, error) {
	g.once.Do(func() { close(g.started) })
	select {
	case <-g.release:
		return g.text, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

type chatOnlyProvider struct {
	req   llm.ChatRequest
	reply string
}

func (p *chatOnlyProvider) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	p.req = req
	return llm.ChatResponse{Message: models.Message{Content: p.reply}}, nil
}

func (p *chatOnlyProvider) Stream(context.Context, llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	return nil, fmt.Errorf("stream should not be used for the session summary")
}

func TestRenderSummaryTranscript_KeepsHumanHeadAndToolTail(t *testing.T) {
	goal := "GOAL: ship the migration before Friday"
	tail := "ENDCONSTRAINT: do not touch pkg/legacy"
	middle := "HUMAN_MIDDLE_TOKEN"
	human := goal + "\n" + strings.Repeat("a", 4000) + middle + strings.Repeat("b", 8000) + "\n" + tail
	toolMiddle := "TOOL_MIDDLE_TOKEN"
	tool := "RAN: go test ./pkg/agent\n" + strings.Repeat("log ", 400) + toolMiddle + strings.Repeat(" log", 2000) + "\nFAIL_TAIL"
	out := renderSummaryTranscript([]models.Message{
		{Role: models.RoleHuman, Content: human},
		{Role: models.RoleTool, Content: tool},
	})
	if len(out) > summaryTranscriptCap {
		t.Fatalf("transcript is %d bytes, cap is %d", len(out), summaryTranscriptCap)
	}
	for _, want := range []string{goal, tail, "RAN: go test ./pkg/agent", "FAIL_TAIL"} {
		if !strings.Contains(out, want) {
			t.Fatalf("summarizer input missing %q\n%s", want, out)
		}
	}
	if strings.Contains(out, middle) || strings.Contains(out, toolMiddle) {
		t.Fatal("summarizer input kept the middle of a long message")
	}
}

func TestRenderSummaryTranscript_BudgetKeepsEarlyGoals(t *testing.T) {
	const n = 40
	msgs := make([]models.Message, 0, n)
	for i := 0; i < n; i++ {
		goal := fmt.Sprintf("GOAL-%02d: keep this opening", i)
		body := goal + "\n" + strings.Repeat("x", 6000) + "LATE_MIDDLE_TOKEN" + strings.Repeat("y", 6000)
		msgs = append(msgs, models.Message{Role: models.RoleHuman, Content: body})
		msgs = append(msgs, models.Message{Role: models.RoleTool, Content: strings.Repeat("dump ", 3000) + "OLD_TOOL_TAIL"})
	}
	out := renderSummaryTranscript(msgs)
	if len(out) > summaryTranscriptCap {
		t.Fatalf("transcript is %d bytes, cap is %d", len(out), summaryTranscriptCap)
	}
	if !strings.Contains(out, "GOAL-00: keep this opening") {
		t.Fatal("the first dropped turn's goal was cut from the summarizer input")
	}
	if !strings.Contains(out, fmt.Sprintf("GOAL-%02d: keep this opening", n-1)) {
		t.Fatal("the last dropped turn's goal was cut while shrinking heads")
	}
	if strings.Contains(out, "LATE_MIDDLE_TOKEN") {
		t.Fatal("budget shrink kept the middle of a user turn")
	}
}

func TestSessionSummary_EchoesEarlyGoal(t *testing.T) {
	goal := "GOAL: ship the migration before Friday"
	human := goal + "\n" + strings.Repeat("a", 5000) + "HUMAN_MIDDLE_TOKEN" + strings.Repeat("b", 8000) + "\nENDCONSTRAINT: do not touch pkg/legacy"
	echo := &echoSummarizer{}
	a := New(AgentConfig{
		LLMProvider:   &promptCaptureProvider{},
		Tools:         tools.NewRegistry(),
		KeepFullTurns: 1,
		Summarizer:    echo,
		Session:       NewSessionCarry(),
	})
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: human},
		{Role: models.RoleTool, Content: "RAN: go test ./pkg/agent\n" + strings.Repeat("log ", 800) + "\nFAIL_TAIL"},
		{Role: models.RoleHuman, Content: "current turn"},
	}
	if _, err := a.Run(context.Background(), "s1", msgs); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var text string
	for {
		var busy bool
		text, _, busy = a.summary.snapshot()
		if strings.Contains(text, goal) && !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("published summary = %q", text)
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := echo.transcript()
	if !strings.Contains(got, goal) || !strings.Contains(got, "FAIL_TAIL") || !strings.Contains(got, "ENDCONSTRAINT") {
		t.Fatalf("summarizer input = %s", got)
	}
	if strings.Contains(got, "HUMAN_MIDDLE_TOKEN") {
		t.Fatal("summarizer input included the middle of the dropped turn")
	}
	if !strings.Contains(text, goal) || !strings.Contains(text, "FAIL_TAIL") {
		t.Fatalf("echoed summary dropped the goal or the failure tail: %s", text)
	}
}

func TestSessionSummary_PanicAbortsFlight(t *testing.T) {
	a := New(AgentConfig{
		LLMProvider:   &promptCaptureProvider{},
		Tools:         tools.NewRegistry(),
		KeepFullTurns: 1,
		Summarizer:    panicSummarizer{},
		Session:       NewSessionCarry(),
	})
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: "turn-1"},
		{Role: models.RoleHuman, Content: "turn-2"},
	}
	if _, err := a.Run(context.Background(), "s1", msgs); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, _, busy := a.summary.snapshot()
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("summary flight stayed set after the background job panicked")
		}
		time.Sleep(10 * time.Millisecond)
	}
	id, _, ok := a.summary.begin(1)
	if !ok {
		t.Fatal("a later summary could not start")
	}
	a.summary.abort(id)
}

type echoSummarizer struct {
	mu  sync.Mutex
	got string
}

func (e *echoSummarizer) Summarize(_ context.Context, _, transcript string) (string, error) {
	e.mu.Lock()
	e.got = transcript
	e.mu.Unlock()
	return transcript, nil
}

func (e *echoSummarizer) transcript() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.got
}

type panicSummarizer struct{}

func (panicSummarizer) Summarize(context.Context, string, string) (string, error) {
	panic("summary boom")
}

func joinContents(msgs []models.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.Content)
		b.WriteString("\n")
	}
	return b.String()
}

func TestLLMSessionSummarizer_DisablesThinkingAndRaisesMaxTokens(t *testing.T) {
	cp := &chatOnlyProvider{reply: "concise summary"}
	s := NewLLMSessionSummarizer(cp, "glm-5.4")
	got, err := s.Summarize(context.Background(), "prev", "human: hello\nai: world")
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if got != "concise summary" {
		t.Fatalf("got %q, want concise summary", got)
	}
	if cp.req.ReasoningEffort != "disabled" {
		t.Fatalf("ReasoningEffort = %q, want disabled", cp.req.ReasoningEffort)
	}
	if cp.req.MaxTokens == nil || *cp.req.MaxTokens != 4096 {
		t.Fatalf("MaxTokens = %v, want 4096", cp.req.MaxTokens)
	}
}

func TestCompactTranscript_LLMConsolidationAndSingleTurnHeuristic(t *testing.T) {
	cp := &chatOnlyProvider{reply: "consolidated turns 1-2"}
	summarizer := NewLLMSessionSummarizer(cp, "glm-5.4")

	msgs := []models.Message{
		{Role: models.RoleHuman, Content: "investigate auth bug " + strings.Repeat("x", 1500)},
		{Role: models.RoleAI, Content: "reading auth.go", ToolCalls: []models.ToolCall{{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "auth.go"}}}},
		{Role: models.RoleTool, Content: strings.Repeat("file line\n", 400), ToolResult: &models.ToolResult{CallID: "c1", ToolName: "read_file"}},
		{Role: models.RoleAI, Content: "found nil check issue"},
		{Role: models.RoleHuman, Content: "check token refresh too " + strings.Repeat("y", 1500)},
		{Role: models.RoleAI, Content: "checked refresh.go"},
		{Role: models.RoleHuman, Content: "now patch auth.go"},
		{Role: models.RoleAI, Content: "patched auth.go"},
	}

	compacted, beforeTok, afterTok, changed, err := CompactTranscript(context.Background(), msgs, summarizer, "keep auth details")
	if err != nil {
		t.Fatalf("CompactTranscript: %v", err)
	}
	if !changed || afterTok >= beforeTok {
		t.Fatalf("expected compaction: changed=%v before=%d after=%d", changed, beforeTok, afterTok)
	}
	if len(compacted) != 3 {
		t.Fatalf("expected 3 messages (summary + latest user turn pair), got %d", len(compacted))
	}
	if compacted[0].Metadata[metaSessionSummary] != "true" || !strings.Contains(compacted[0].Content, "consolidated turns 1-2") {
		t.Fatalf("compacted[0] = %+v", compacted[0])
	}
	if !strings.Contains(cp.req.Messages[0].Content, "Focus instructions: keep auth details") {
		t.Fatalf("focus instructions not forwarded: %s", cp.req.Messages[0].Content)
	}

	// Single-turn transcript with oversized tool results falls back to heuristic compaction.
	single := []models.Message{
		{Role: models.RoleHuman, Content: "run suite"},
		{Role: models.RoleAI, ToolCalls: []models.ToolCall{{ID: "c1", Name: "bash", Arguments: map[string]any{"command": "go test"}}}},
		{Role: models.RoleTool, Content: strings.Repeat("PASS line\n", 500), ToolResult: &models.ToolResult{CallID: "c1", ToolName: "bash"}},
		{Role: models.RoleAI, ToolCalls: []models.ToolCall{{ID: "c2", Name: "bash", Arguments: map[string]any{"command": "go vet"}}}},
		{Role: models.RoleTool, Content: "ok", ToolResult: &models.ToolResult{CallID: "c2", ToolName: "bash"}},
		{Role: models.RoleAI, Content: "all green"},
	}
	cSingle, bSingle, aSingle, okSingle, err := CompactTranscript(context.Background(), single, nil, "")
	if err != nil || !okSingle || aSingle >= bSingle {
		t.Fatalf("single-turn heuristic compact failed: ok=%v before=%d after=%d err=%v", okSingle, bSingle, aSingle, err)
	}
	if cSingle[2].ToolResult == nil || cSingle[2].ToolResult.CallID != "c1" {
		t.Fatalf("compacted tool message lost CallID: %+v", cSingle[2])
	}
}

type steppedUsageProvider struct {
	step int
}

func (p *steppedUsageProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (p *steppedUsageProvider) Stream(context.Context, llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	p.step++
	n := p.step
	ch := make(chan llm.StreamChunk, 1)
	go func() {
		defer close(ch)
		if n == 1 {
			ch <- llm.StreamChunk{
				ToolCalls: []models.ToolCall{{ID: "t1", Name: "noop"}},
				Usage:     &llm.Usage{InputTokens: 50000, OutputTokens: 200, CacheReadTokens: 40000},
				Stop:      "tool_use",
				Done:      true,
			}
			return
		}
		ch <- llm.StreamChunk{
			Message: &models.Message{Role: models.RoleAI, Content: "done"},
			Usage:   &llm.Usage{InputTokens: 52000, OutputTokens: 300, CacheReadTokens: 48000},
			Stop:    "end_turn",
			Done:    true,
		}
	}()
	return ch, nil
}

func TestRunResultUsage_ContextTokensTracksLatestRequestNotCumulativeSum(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(models.Tool{
		Name:        "noop",
		Description: "noop",
		InputSchema: map[string]any{"type": "object"},
		Handler: func(context.Context, models.ToolCall) (models.ToolResult, error) {
			return models.ToolResult{Content: "ok"}, nil
		},
	})
	a := New(AgentConfig{LLMProvider: &steppedUsageProvider{}, Tools: reg})
	res, err := a.Run(context.Background(), "s1", []models.Message{{Role: models.RoleHuman, Content: "go"}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Usage.InputTokens != 102000 || res.Usage.CacheReadTokens != 88000 || res.Usage.OutputTokens != 500 {
		t.Fatalf("cumulative usage = %+v, want in=102000 cache=88000 out=500", res.Usage)
	}
	if res.Usage.ContextTokens != 52000 {
		t.Fatalf("ContextTokens = %d, want 52000 (latest single request, not cumulative 102000)", res.Usage.ContextTokens)
	}
}

type captureSummarizer struct {
	mu         sync.Mutex
	prev       string
	transcript string
	reply      string
	done       chan struct{}
}

func (c *captureSummarizer) Summarize(_ context.Context, previousSummary, transcript string) (string, error) {
	c.mu.Lock()
	c.prev = previousSummary
	c.transcript = transcript
	reply := c.reply
	done := c.done
	c.mu.Unlock()
	if done != nil {
		close(done)
	}
	return reply, nil
}

func TestWindowPromptView_PreservesCompactedLeadingSummary(t *testing.T) {
	var msgs []models.Message
	msgs = append(msgs, models.Message{
		Role:     models.RoleHuman,
		Content:  "[Session summary of compacted earlier turns. Later turns follow in full. This is a consolidation of the dialogue, not a new user request.]\nPRE_COMPACT_GOAL\n",
		Metadata: map[string]string{metaSessionSummary: "true"},
	})
	for i := 1; i <= 11; i++ {
		msgs = append(msgs,
			models.Message{Role: models.RoleHuman, Content: fmt.Sprintf("h%d", i)},
			models.Message{Role: models.RoleAI, Content: fmt.Sprintf("ai%d", i)},
		)
	}

	// 1. Before any background job finishes (or when SessionSummarizer is nil),
	// windowPromptView must keep the leading /compact summary rather than dropping it.
	aNoSum := New(AgentConfig{
		LLMProvider:   &promptCaptureProvider{},
		Tools:         tools.NewRegistry(),
		KeepFullTurns: 10,
		Session:       NewSessionCarry(),
	})
	viewNoSum := aNoSum.windowPromptView(msgs)
	if !strings.Contains(viewNoSum[0].Content, "PRE_COMPACT_GOAL") {
		t.Fatalf("windowPromptView dropped compacted summary when covered=0: %q", viewNoSum[0].Content)
	}
	if viewNoSum[1].Content != "h2" {
		t.Fatalf("kept window starts at %q, want h2", viewNoSum[1].Content)
	}

	// 2. Background consolidation must receive the leading /compact summary as
	// previousSummary and merge turn h1 into it without duplicating PRE_COMPACT_GOAL.
	sum := &captureSummarizer{reply: "MERGED_PRE_AND_H1", done: make(chan struct{})}
	carry := NewSessionCarry()
	a := New(AgentConfig{
		LLMProvider:   &promptCaptureProvider{},
		Tools:         tools.NewRegistry(),
		KeepFullTurns: 10,
		Session:       carry,
		Summarizer:    sum,
	})
	a.maybeStartSessionSummary(context.Background(), msgs)
	select {
	case <-sum.done:
	case <-time.After(2 * time.Second):
		t.Fatal("background session summary did not run")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if cov, busy := carry.SummaryCoverage(); cov == 1 && !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background session summary did not complete")
		}
		time.Sleep(5 * time.Millisecond)
	}

	sum.mu.Lock()
	gotPrev := sum.prev
	gotTranscript := sum.transcript
	sum.mu.Unlock()
	if gotPrev != "PRE_COMPACT_GOAL" {
		t.Fatalf("Summarize previousSummary = %q, want PRE_COMPACT_GOAL", gotPrev)
	}
	if !strings.Contains(gotTranscript, "h1") || strings.Contains(gotTranscript, "h2") {
		t.Fatalf("Summarize transcript = %q, want only turn 1", gotTranscript)
	}

	viewAfter := a.windowPromptView(msgs)
	if !strings.Contains(viewAfter[0].Content, "MERGED_PRE_AND_H1") {
		t.Fatalf("windowPromptView missing merged summary: %q", viewAfter[0].Content)
	}
	if strings.Contains(viewAfter[0].Content, "PRE_COMPACT_GOAL") {
		t.Fatalf("windowPromptView duplicated raw pre-compact summary after merge: %q", viewAfter[0].Content)
	}
}

type usageAnchorCaptureProvider struct {
	mu          sync.Mutex
	inputTokens int
	seen        [][]models.Message
	errOnce     error
}

func (p *usageAnchorCaptureProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (p *usageAnchorCaptureProvider) Stream(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamChunk, error) {
	p.mu.Lock()
	if p.errOnce != nil {
		err := p.errOnce
		p.errOnce = nil
		p.mu.Unlock()
		return nil, err
	}
	cp := make([]models.Message, len(req.Messages))
	copy(cp, req.Messages)
	p.seen = append(p.seen, cp)
	inTok := p.inputTokens
	p.mu.Unlock()

	ch := make(chan llm.StreamChunk, 1)
	var u *llm.Usage
	if inTok > 0 {
		u = &llm.Usage{InputTokens: inTok, OutputTokens: 10, TotalTokens: inTok + 10}
	}
	ch <- llm.StreamChunk{
		Message: &models.Message{Role: models.RoleAI, Content: "ok"},
		Usage:   u,
		Stop:    "end_turn",
		Done:    true,
	}
	close(ch)
	return ch, nil
}

func TestWindowPressure_HonorsProviderTokenAnchorAcrossWindowRollover(t *testing.T) {
	carry := NewSessionCarry()
	var msgs []models.Message
	bigBody := strings.Repeat("中文日志内容", 600) + "\nTAIL_MARKER"
	for i := 1; i <= 11; i++ {
		msgs = append(msgs,
			models.Message{Role: models.RoleHuman, Content: fmt.Sprintf("第%d轮排查", i)},
			models.Message{
				Role:       models.RoleTool,
				Content:    bigBody,
				ToolResult: &models.ToolResult{CallID: fmt.Sprintf("c%d", i), ToolName: "bash", Content: bigBody},
			},
		)
	}

	// Byte heuristic is ~12k tokens (< 75% of 30k = 22.5k), while provider reports 25k (83%).
	p1 := &usageAnchorCaptureProvider{inputTokens: 25000}
	a1 := New(AgentConfig{
		LLMProvider:    p1,
		Tools:          tools.NewRegistry(),
		KeepFullTurns:  10,
		ContextWindow:  30000,
		Session:        carry,
		NonInteractive: true,
	})
	res1, err := a1.Run(context.Background(), "s1", msgs)
	if err != nil {
		t.Fatalf("Run 1: %v", err)
	}

	// Turn 12 rolls the 10-turn window forward (len(runMessages) > len(windowed)).
	msgs2 := append(res1.Messages, models.Message{Role: models.RoleHuman, Content: "第12轮继续分析"})
	p2 := &usageAnchorCaptureProvider{inputTokens: 15000}
	a2 := New(AgentConfig{
		LLMProvider:    p2,
		Tools:          tools.NewRegistry(),
		KeepFullTurns:  10,
		ContextWindow:  30000,
		Session:        carry,
		NonInteractive: true,
	})
	var compactEvts []*CompactStats
	done := make(chan struct{})
	go func() {
		defer close(done)
		for evt := range a2.Events() {
			if evt.Type == AgentEventCompact && evt.CompactStats != nil {
				compactEvts = append(compactEvts, evt.CompactStats)
			}
		}
	}()
	if _, err := a2.Run(context.Background(), "s1", msgs2); err != nil {
		t.Fatalf("Run 2: %v", err)
	}
	<-done

	if len(compactEvts) == 0 {
		t.Fatal("expected guardWindowPressure to fire using carried provider token anchor across >10-turn window rollover")
	}
	sentBlob := joinContents(p2.seen[0])
	if !strings.Contains(sentBlob, "[…trimmed to fit the context window…]") {
		t.Fatalf("expected older kept tool bodies to be trimmed under provider-anchored window pressure")
	}
}

func TestWindowPressure_TrimsLargeToolArgsAndOlderThinkingWithoutMutatingCanonical(t *testing.T) {
	bigCode := strings.Repeat("func example() {}\n", 800)
	bigThought := strings.Repeat("analyzing edge case ", 600)
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: "implement feature"},
		{
			Role:           models.RoleAI,
			ThinkingBlocks: []models.ThinkingBlock{{Thinking: bigThought, Signature: "sig-step-1"}},
			ToolCalls: []models.ToolCall{{
				ID:        "call-1",
				Name:      "write_file",
				Arguments: map[string]any{"path": "pkg/a.go", "content": bigCode},
			}},
		},
		{
			Role:       models.RoleTool,
			Content:    "wrote pkg/a.go",
			ToolResult: &models.ToolResult{CallID: "call-1", ToolName: "write_file", Status: models.CallStatusCompleted},
		},
		{
			Role:           models.RoleAI,
			ThinkingBlocks: []models.ThinkingBlock{{Thinking: "final step check", Signature: "sig-latest"}},
			ToolCalls: []models.ToolCall{{
				ID:        "call-2",
				Name:      "read_file",
				Arguments: map[string]any{"path": "pkg/b.go"},
			}},
		},
		{
			Role:       models.RoleTool,
			Content:    "package b",
			ToolResult: &models.ToolResult{CallID: "call-2", ToolName: "read_file", Status: models.CallStatusCompleted},
		},
	}

	p := &usageAnchorCaptureProvider{}
	a := New(AgentConfig{
		LLMProvider:    p,
		Tools:          tools.NewRegistry(),
		KeepFullTurns:  10,
		ContextWindow:  2500,
		SystemPrompt:   "sys",
		NonInteractive: true,
	})
	res, err := a.Run(context.Background(), "s1", msgs)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	sent := p.seen[0]
	if _, ok := sent[1].ToolCalls[0].Arguments["_compacted"].(bool); !ok {
		t.Fatalf("expected oversized write_file Arguments in sent view to be compacted, got %v", sent[1].ToolCalls[0].Arguments)
	}
	if sent[1].ToolCalls[0].Arguments["path"] != "pkg/a.go" {
		t.Fatalf("expected compacted Arguments to retain file path, got %v", sent[1].ToolCalls[0].Arguments)
	}
	if len(sent[1].ThinkingBlocks) != 0 {
		t.Fatalf("expected older active-turn ThinkingBlocks to be stripped under pressure, got %d", len(sent[1].ThinkingBlocks))
	}
	if len(sent[3].ThinkingBlocks) != 1 || sent[3].ThinkingBlocks[0].Signature != "sig-latest" {
		t.Fatalf("latest assistant group ThinkingBlocks must remain intact, got %+v", sent[3].ThinkingBlocks)
	}
	if res.Messages[1].ToolCalls[0].Arguments["content"] != bigCode {
		t.Fatal("canonical history ToolCalls.Arguments was mutated in place")
	}
	if len(res.Messages[1].ThinkingBlocks) != 1 {
		t.Fatal("canonical history ThinkingBlocks was mutated in place")
	}
}

func TestRenderSummaryTranscript_IncludesToolCallPathsAndFailedToolNames(t *testing.T) {
	msgs := []models.Message{
		{Role: models.RoleHuman, Content: "fix compaction metering"},
		{
			Role: models.RoleAI,
			ToolCalls: []models.ToolCall{
				{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "pkg/agent/compact.go"}},
				{ID: "c2", Name: "edit_file", Arguments: map[string]any{"path": "pkg/agent/session_window.go", "old_string": "a", "new_string": "b"}},
			},
		},
		{
			Role:       models.RoleTool,
			Content:    "exit status 1: TestFoo failed",
			ToolResult: &models.ToolResult{CallID: "c3", ToolName: "bash", Status: models.CallStatusFailed},
		},
	}
	got := renderSummaryTranscript(msgs)
	for _, want := range []string{"pkg/agent/compact.go", "pkg/agent/session_window.go", "[bash failed]"} {
		if !strings.Contains(got, want) {
			t.Fatalf("renderSummaryTranscript missing %q:\n%s", want, got)
		}
	}
}

func TestGeminiOverflow_EmitsCompactEventAndCompactsShortTextLargeToolArgs(t *testing.T) {
	bigArgs := map[string]any{"path": "pkg/big.go", "content": strings.Repeat("x", 12000)}
	msgs := []models.Message{
		{ID: "h1", SessionID: "s1", Role: models.RoleHuman, Content: "write big file"},
		{
			ID: "a1", SessionID: "s1", Role: models.RoleAI, Content: "Writing file:",
			ToolCalls: []models.ToolCall{{ID: "c1", Name: "write_file", Arguments: bigArgs}},
		},
		{
			ID: "t1", SessionID: "s1", Role: models.RoleTool, Content: "ok",
			ToolResult: &models.ToolResult{CallID: "c1", ToolName: "write_file", Status: models.CallStatusCompleted},
		},
		{ID: "h2", SessionID: "s1", Role: models.RoleHuman, Content: "verify"},
	}
	p := &usageAnchorCaptureProvider{
		errOnce: fmt.Errorf("Error 400: The input token count (1050000) exceeds the maximum number of tokens allowed (1048576)."),
	}
	a := New(AgentConfig{
		LLMProvider:    p,
		Tools:          tools.NewRegistry(),
		KeepFullTurns:  10,
		ContextWindow:  1048576,
		NonInteractive: true,
	})
	var compactEvents int
	done := make(chan struct{})
	go func() {
		defer close(done)
		for evt := range a.Events() {
			if evt.Type == AgentEventCompact {
				compactEvents++
			}
		}
	}()
	res, err := a.Run(context.Background(), "s1", msgs)
	if err != nil {
		t.Fatalf("Run failed on Gemini overflow instead of compacting and retrying: %v", err)
	}
	<-done
	if compactEvents != 1 {
		t.Fatalf("compactEvents = %d, want 1", compactEvents)
	}
	if _, ok := res.Messages[1].ToolCalls[0].Arguments["_compacted"].(bool); !ok {
		t.Fatalf("expected large write_file args with short assistant text to compact on overflow, got %v", res.Messages[1].ToolCalls[0].Arguments)
	}
}
