package chat

import (
	"fmt"
	"io"
	"strings"

	"charm.land/lipgloss/v2"
)

// BannerInfo holds data displayed in the startup banner.
type BannerInfo struct {
	Version       string
	Provider      string
	Model         string
	ModelAlias    string
	Effort        string
	ToolCount     int
	SkillCount    int
	SkillNames    []string
	SessionID     string
	ContextWindow int
}

// RenderBanner prints the startup banner.
func RenderBanner(w io.Writer, info BannerInfo) {
	styles := DefaultStyles()

	innerWidth := 50
	border := strings.Repeat("─", innerWidth)

	fmt.Fprintln(w)
	fmt.Fprintln(w, "  ┌"+border+"┐")

	title := styles.Banner.Render("deepai")
	if info.Version != "" {
		title += styles.BannerDim.Render(" v" + info.Version)
	}
	fmt.Fprintln(w, "  │"+padCenter(title, innerWidth)+"│")

	fmt.Fprintln(w, "  ├"+border+"┤")

	fmt.Fprintln(w, boxLine("服务商", info.Provider, innerWidth))
	modelDisplay := info.Model
	if info.ModelAlias != "" && info.ModelAlias != "default" {
		modelDisplay = info.ModelAlias + " (" + info.Model + ")"
	}
	fmt.Fprintln(w, boxLine("模型", modelDisplay, innerWidth))
	if info.Effort != "" {
		fmt.Fprintln(w, boxLine("推理", info.Effort, innerWidth))
	}
	fmt.Fprintln(w, boxLine("会话", info.SessionID, innerWidth))

	toolsLine := fmt.Sprintf("%d 个工具", info.ToolCount)
	if info.SkillCount > 0 {
		toolsLine += fmt.Sprintf("、%d 个技能", info.SkillCount)
		if len(info.SkillNames) > 0 {
			names := strings.Join(info.SkillNames, ", ")
			if lipgloss.Width(names) > 30 {
				names = truncateWidth(names, 27) + "..."
			}
			toolsLine += " (" + names + ")"
		}
	}
	fmt.Fprintln(w, boxLine("已加载", toolsLine, innerWidth))

	fmt.Fprintln(w, "  └"+border+"┘")
	fmt.Fprintln(w)

	helpLine := styles.Dim.Render("  输入提示词开始，/help 查看命令，Ctrl+C 中断，Ctrl+D 退出")
	fmt.Fprintln(w, helpLine)
	fmt.Fprintln(w)
}

// boxLine renders a label: value line inside the box, e.g. "  │ Provider: openai    │".
func boxLine(label, value string, innerWidth int) string {
	if value == "" {
		value = "-"
	}
	s := DefaultStyles()
	labelPart := " " + label + ": "
	labelW := lipgloss.Width(labelPart)
	remaining := innerWidth - labelW
	if remaining < 3 {
		remaining = 3
	}
	if lipgloss.Width(value) > remaining {
		value = truncateWidth(value, remaining-3) + "..."
	}
	content := s.Dim.Render(labelPart) + s.Assistant.Render(value)
	// Pad to fill inner width.
	if w := lipgloss.Width(content); w < innerWidth {
		content += strings.Repeat(" ", innerWidth-w)
	}
	return "  │" + content + "│"
}

func padCenter(s string, width int) string {
	n := lipgloss.Width(s)
	if n >= width {
		return s
	}
	padding := width - n
	left := padding / 2
	right := padding - left
	return strings.Repeat(" ", left) + s + strings.Repeat(" ", right)
}
