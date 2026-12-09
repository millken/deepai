package chat

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/millken/deepai/pkg/agent"
	"github.com/millken/deepai/pkg/models"
)

func feedParagraphs(m *tuiModel, n int) {
	var raw strings.Builder
	for i := range n {
		fmt.Fprintf(&raw, "paragraph %d with some text\n\n", i)
	}
	m.handleAgentEvent(agent.AgentEvent{Type: agent.AgentEventTextChunk, Text: raw.String()})
}

// The live region shows the tail of the very text flushPartial commits, so the
// commit does not reshuffle what the user was reading.
func TestLivePartialView_TailOfCommittedMarkdown(t *testing.T) {
	m := newTUIModel(BannerInfo{Model: "test"})
	m.width = 80
	feedParagraphs(m, 40)

	live := m.livePartialView(5)
	if lineCount(live) != 5 {
		t.Fatalf("live region = %d rows, want 5:\n%s", lineCount(live), live)
	}
	committed := m.flushPartial()
	if !strings.HasSuffix(committed, live) {
		t.Fatalf("live tail is not a suffix of the committed text\nlive:\n%s\ncommitted tail:\n%s", live, tailLines(committed, 8))
	}
}

func TestLivePartialView_ThrottlesGlamourAndResetsOnFlush(t *testing.T) {
	m := newTUIModel(BannerInfo{Model: "test"})
	m.width = 80

	m.handleAgentEvent(agent.AgentEvent{Type: agent.AgentEventTextChunk, Text: "one"})
	first := m.livePartialView(10)
	if m.liveMDSrcLen != 3 || !strings.Contains(first, "one") {
		t.Fatalf("first frame should render: srcLen=%d live=%q", m.liveMDSrcLen, first)
	}

	// Grew within the throttle window: the previous render stays on screen.
	m.handleAgentEvent(agent.AgentEvent{Type: agent.AgentEventTextChunk, Text: " two"})
	if got := m.livePartialView(10); got != first || m.liveMDSrcLen != 3 {
		t.Fatalf("frame inside the throttle window should reuse the cache: srcLen=%d live=%q", m.liveMDSrcLen, got)
	}

	// Past the window (the spinner tick lands after it): re-rendered.
	m.liveMDAt = time.Now().Add(-time.Second)
	if got := m.livePartialView(10); m.liveMDSrcLen != 7 || !strings.Contains(got, "two") {
		t.Fatalf("frame after the throttle window should re-render: srcLen=%d live=%q", m.liveMDSrcLen, got)
	}

	// flushPartial invalidates the cache, so the next message can never show
	// the previous one's render even if it starts inside the window.
	m.flushPartial()
	if m.liveMD != "" || m.liveMDSrcLen != 0 {
		t.Fatalf("flushPartial should reset the live cache: %q / %d", m.liveMD, m.liveMDSrcLen)
	}
	m.handleAgentEvent(agent.AgentEvent{Type: agent.AgentEventTextChunk, Text: "next"})
	if got := m.livePartialView(10); m.liveMDSrcLen != 4 || !strings.Contains(got, "next") {
		t.Fatalf("fresh message should render immediately after a flush: srcLen=%d live=%q", m.liveMDSrcLen, got)
	}

	// Window resize invalidates the live markdown cache immediately, even inside
	// the throttle window with no new text chunks arriving.
	m.Update(tea.WindowSizeMsg{Width: 50, Height: 24})
	if m.liveMD != "" || m.liveMDSrcLen != 0 {
		t.Fatalf("WindowSizeMsg should reset liveMD cache: %q / %d", m.liveMD, m.liveMDSrcLen)
	}
}

func TestLivePartialView_RawModeWrapsAndStyles(t *testing.T) {
	m := newTUIModel(BannerInfo{Model: "test"})
	m.width = 80
	m.renderMD = false
	m.handleAgentEvent(agent.AgentEvent{Type: agent.AgentEventTextChunk, Text: "# raw\n\n" + strings.Repeat("x", 100)})
	got := m.livePartialView(10)
	if !strings.Contains(got, "# raw") || !strings.Contains(m.styles.Assistant.Render("x"), "\x1b[") {
		t.Fatalf("raw mode should keep the source and the Assistant style, got %q", got)
	}
	if !strings.Contains(got, "\x1b[") {
		t.Fatalf("raw mode live region lost its Assistant styling: %q", got)
	}
}

func TestLiveRows(t *testing.T) {
	m := &tuiModel{}
	if got := m.liveRows(10); got != 16 {
		t.Fatalf("before the first WindowSizeMsg liveRows = %d, want 16", got)
	}
	m.height = 30
	if got := m.liveRows(10); got != 19 {
		t.Fatalf("liveRows(10) on a 30-row window = %d, want 19", got)
	}
	if got := m.liveRows(29); got != 4 {
		t.Fatalf("liveRows should never drop below 4, got %d", got)
	}
}

// A long reply fills the window instead of a fixed 16 rows, and the frame as a
// whole still fits the terminal with the status line on the last row.
func TestView_LiveRegionFillsWindowWithinHeight(t *testing.T) {
	m := newTUIModel(BannerInfo{Model: "test"})
	m.width = 120
	m.height = 20
	m.Update(turnStartMsg{turn: 1, input: "go"})
	feedParagraphs(m, 40)

	view := m.View().Content
	if rows := lineCount(view); rows > m.height {
		t.Fatalf("frame is %d rows on a %d-row terminal:\n%s", rows, m.height, view)
	}
	if rows := lineCount(view); rows < 15 {
		t.Fatalf("frame is only %d rows on a %d-row terminal, want the streaming text to fill it:\n%s", rows, m.height, view)
	}
	if !strings.Contains(view, "响应中…") {
		t.Fatalf("status line missing from the frame:\n%s", view)
	}
	if strings.Contains(view, "paragraph 0 ") {
		t.Fatalf("the head of a 40-paragraph reply should have scrolled out of the live region:\n%s", view)
	}
}

// plain strips ANSI escape sequences so assertions can match styled output,
// where adjacent tokens ("  │ " + "c", a highlighted "step 29") are separated
// by SGR codes.
func plain(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '\x1b' {
			j := i + 1
			if j < len(s) && s[j] == '[' {
				j++
				for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
					j++
				}
			}
			if j < len(s) {
				j++
			}
			i = j
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func TestUsageGauge_Format(t *testing.T) {
	cases := map[string]struct {
		u    agent.Usage
		want string
	}{
		"cached share":      {agent.Usage{InputTokens: 84000, CacheReadTokens: 79800, OutputTokens: 1200}, "↧ 84.0k (缓存 95%) ↗ 1.2k"},
		"no cache reported": {agent.Usage{InputTokens: 2300, OutputTokens: 500}, "↧ 2.3k ↗ 500"},
		"cache without in":  {agent.Usage{CacheReadTokens: 500, OutputTokens: 10}, "↧ 0 ↗ 10"},
	}
	for name, c := range cases {
		if got := usageGauge(&c.u); got != c.want {
			t.Errorf("%s: usageGauge = %q, want %q", name, got, c.want)
		}
	}
}

func TestBusyStatus_LiveUsageAndLiveContext(t *testing.T) {
	m := newTUIModel(BannerInfo{Model: "test", ContextWindow: 200000})
	m.Update(contextStateMsg{contextWindow: 200000, contextTokens: 150000}) // previous turn: 75%
	m.Update(turnStartMsg{turn: 2, input: "go"})
	m.width = 200

	// Before the turn's first round-trip the previous turn's fill is shown and
	// there is no token segment.
	if status := plain(m.busyStatus()); !strings.Contains(status, "ctx 75%") || strings.Contains(status, "↧") {
		t.Fatalf("busyStatus before any usage event: %q", status)
	}

	// An AgentEventUsage refreshes both the context fill and the token line.
	m.handleAgentEvent(agent.AgentEvent{Type: agent.AgentEventUsage, Usage: &agent.Usage{
		InputTokens: 40000, CacheReadTokens: 30000, OutputTokens: 1000, ContextTokens: 40000,
	}})
	status := plain(m.busyStatus())
	for _, want := range []string{"ctx 20%", "· ↧ 40.0k (缓存 75%) ↗ 1.0k", "Ctrl+C 中断"} {
		if !strings.Contains(status, want) {
			t.Fatalf("busyStatus missing %q: %q", want, status)
		}
	}

	// Mid-turn auto-compaction updates liveUsage.ContextTokens immediately so a
	// red high-water warning clears without waiting for the next LLM round-trip.
	m.handleAgentEvent(agent.AgentEvent{Type: agent.AgentEventUsage, Usage: &agent.Usage{
		InputTokens: 160000, OutputTokens: 500, ContextTokens: 160000,
	}})
	if !strings.Contains(plain(m.busyStatus()), "ctx 80%（即将压缩）") {
		t.Fatalf("expected high-water ctx warning before compact: %q", plain(m.busyStatus()))
	}
	m.handleAgentEvent(agent.AgentEvent{Type: agent.AgentEventCompact, CompactStats: &agent.CompactStats{
		AfterTokens: 30000, ContextWindow: 200000, MessagesAfter: 6, Ratio: 0.80, AfterRatio: 0.15,
	}})
	if got := plain(m.busyStatus()); !strings.Contains(got, "ctx 15%") || strings.Contains(got, "即将压缩") {
		t.Fatalf("compact event should refresh live ctx gauge to 15%%: %q", got)
	}

	// A provider that reports nothing hides the segment again.
	m.handleAgentEvent(agent.AgentEvent{Type: agent.AgentEventUsage, Usage: &agent.Usage{}})
	if status = plain(m.busyStatus()); strings.Contains(status, "↧") {
		t.Fatalf("zero usage should hide the token segment: %q", status)
	}

	// After the turn the gauge reads the final usage, not the live one.
	m.handleAgentEvent(agent.AgentEvent{Type: agent.AgentEventUsage, Usage: &agent.Usage{ContextTokens: 40000}})
	m.Update(turnEndMsg{usage: &agent.Usage{ContextTokens: 90000}})
	if ctx := m.contextGauge(); !strings.Contains(plain(ctx), "ctx 45%") {
		t.Fatalf("contextGauge after the turn = %q, want the final usage (45%%)", ctx)
	}

	// A new turn starts from a clean slate.
	m.Update(turnStartMsg{turn: 3, input: "go"})
	if m.liveUsage != nil {
		t.Fatalf("turnStartMsg should reset liveUsage, got %+v", m.liveUsage)
	}
}

func TestIdleFooter_PreservesContextWarningOn80ColTerminal(t *testing.T) {
	m := newTUIModel(BannerInfo{Model: "claude-sonnet-4-5", Effort: "default(max)", ContextWindow: 200000})
	m.width = 80
	m.lastUsage = &agent.Usage{ContextTokens: 156000}
	footer := plain(m.idleFooter())
	if !strings.Contains(footer, "ctx 78%（即将压缩）") {
		t.Fatalf("80-col idleFooter truncated context warning: %q", footer)
	}
}

func TestFitDisplayCol_AlignsCJKAndASCII(t *testing.T) {
	for _, title := range []string{"", "（无标题）", "fix tui bug", "审查 deepai 未提交的代码，这里主要是优化 TUI 的体验并且测试超长中文标题截断"} {
		col := fitDisplayCol(title, 40)
		if w := lipgloss.Width(col); w != 40 {
			t.Fatalf("fitDisplayCol(%q, 40) display width = %d, want 40: %q", title, w, col)
		}
	}
	now := time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)
	r := &ChatRepl{
		sess: &models.Session{ID: "20261208_170000_aaaa"},
		sessMgr: &stubSessionRepo{metas: []models.SessionMeta{
			{ID: "20261208_170000_aaaa", Title: "", MsgCount: 3, CreatedAt: now},
			{ID: "20261208_160000_bbbb", Title: "优化 TUI 的体验", MsgCount: 12, CreatedAt: now},
			{ID: "20261208_150000_cccc", Title: "english session title", MsgCount: 108, CreatedAt: now},
		}},
	}
	lines := strings.Split(strings.TrimRight(plain(r.sessionListText(false)), "\n"), "\n")
	if len(lines) < 4 {
		t.Fatalf("unexpected sessionListText output:\n%s", strings.Join(lines, "\n"))
	}
	wantDateCol := lipgloss.Width(lines[0][:strings.Index(lines[0], "创建时间")])
	for i := 1; i <= 3; i++ {
		gotCol := lipgloss.Width(lines[i][:strings.Index(lines[i], "2026-12-08")])
		if gotCol != wantDateCol {
			t.Fatalf("row %d date column at %d, want %d (header aligned):\n%s\n%s", i, gotCol, wantDateCol, lines[0], lines[i])
		}
	}
}

type stubSessionRepo struct {
	models.SessionRepository
	metas []models.SessionMeta
}

func (s *stubSessionRepo) ListRecent(limit int) ([]models.SessionMeta, error) {
	return s.metas, nil
}
