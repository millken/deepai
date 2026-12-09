package chat

import (
	"fmt"
	"io"
	"os"
	"time"

	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"github.com/millken/deepai/pkg/models"
)

// PickSession shows an interactive session picker and returns the selected session.
// When cwd is non-empty, only sessions from that working directory are listed.
// Falls back to the latest session in non-TTY environments.
func PickSession(repo models.SessionRepository, cwd string) (*models.Session, error) {
	var (
		metas []models.SessionMeta
		err   error
	)
	if cwd != "" {
		metas, err = repo.ListRecentInDir(cwd, 50)
	} else {
		metas, err = repo.ListRecent(50)
	}
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	if len(metas) == 0 {
		if cwd != "" {
			return nil, fmt.Errorf("当前目录没有会话记录（可用 --continue-any 查看全部目录的会话）")
		}
		return nil, fmt.Errorf("没有会话记录")
	}

	// Non-TTY: return latest.
	if !isTTY() {
		var sess *models.Session
		if cwd != "" {
			sess, err = repo.LatestInDir(cwd)
		} else {
			sess, err = repo.Latest()
		}
		if err != nil {
			return nil, err
		}
		if sess == nil {
			return nil, fmt.Errorf("没有会话记录")
		}
		fmt.Fprintf(os.Stderr, "  自动恢复最近的会话：%s\n", sess.ID)
		return sess, nil
	}

	// Build option labels. Only show the CWD column in global mode (--continue-any);
	// when already scoped to one project directory, show turn/message stats, last
	// active time, and model instead of repeating the same path on every row.
	showCWD := cwd == ""
	now := time.Now()
	huhOpts := make([]huh.Option[string], len(metas))
	for i, m := range metas {
		huhOpts[i] = huh.NewOption(formatSessionOptionLabel(m, showCWD, now), m.ID)
	}

	var selected string
	if err := huh.NewSelect[string]().
		Title("选择要恢复的会话").
		Options(huhOpts...).
		Filtering(true).
		Value(&selected).
		Run(); err != nil {
		return nil, fmt.Errorf("session picker: %w", err)
	}

	if selected == "" {
		return nil, fmt.Errorf("未选择会话")
	}

	return repo.Load(selected)
}

func formatSessionOptionLabel(m models.SessionMeta, showCWD bool, now time.Time) string {
	title := m.Title
	if title == "" {
		title = "（无标题）"
	}
	ts := m.UpdatedAt
	if ts.IsZero() {
		ts = m.CreatedAt
	}
	stats := fmt.Sprintf("%3d 轮 / %4d 条", m.UserTurns, m.MsgCount)

	if showCWD {
		timeCol := ""
		if !ts.IsZero() {
			timeCol = "  " + ts.Format("01-02 15:04")
		}
		return fmt.Sprintf("%s %s%s  %s", fitDisplayCol(title, 34), stats, timeCol, truncatePathHead(m.CWD, 26))
	}

	timeCol := ""
	if !ts.IsZero() {
		timeCol = fmt.Sprintf("%s (%s)", ts.Format("01-02 15:04"), formatRelativeTime(now.Sub(ts)))
	}
	if m.Model != "" {
		return fmt.Sprintf("%s %s  %s  %s", fitDisplayCol(title, 36), stats, fitDisplayCol(timeCol, 22), m.Model)
	}
	if timeCol != "" {
		return fmt.Sprintf("%s %s  %s", fitDisplayCol(title, 36), stats, timeCol)
	}
	return fmt.Sprintf("%s %s", fitDisplayCol(title, 36), stats)
}

func formatRelativeTime(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d分钟前", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d小时前", int(d/time.Hour))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%d天前", int(d/(24*time.Hour)))
	case d < 365*24*time.Hour:
		return fmt.Sprintf("%d个月前", int(d/(30*24*time.Hour)))
	default:
		return fmt.Sprintf("%d年前", int(d/(365*24*time.Hour)))
	}
}

func isTTY() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func Truncate(s string, n int) string {
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "..."
}

func fitDisplayCol(s string, width int) string {
	if lipgloss.Width(s) > width {
		if width <= 3 {
			return truncateWidth(s, width)
		}
		s = truncateWidth(s, width-3) + "..."
	}
	return padRightWidth(s, width)
}

// truncatePathHead shortens a path to at most n runes, eliding the FRONT and
// keeping the tail — unlike Truncate, which keeps the front. For a path,
// the tail (.../myrepo, .../subdir) is what tells one project apart from
// another; the leading /Users/name/github.com/... prefix is usually shared
// across every session in the picker and tells the user nothing.
func truncatePathHead(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 3 {
		return string(r[len(r)-n:])
	}
	return "..." + string(r[len(r)-(n-3):])
}

// ShowDeletePicker shows an interactive picker for multiple matching sessions.
// Returns the selected session ID.
func ShowDeletePicker(metas []models.SessionMeta) (string, error) {
	if !isTTY() || len(metas) == 1 {
		return metas[0].ID, nil
	}

	opts := make([]huh.Option[string], len(metas))
	for i, m := range metas {
		title := m.Title
		if title == "" {
			title = "（无标题）"
		}
		label := fmt.Sprintf("%s %3d 条消息", fitDisplayCol(title, 40), m.MsgCount)
		opts[i] = huh.NewOption(label, m.ID)
	}

	var selected string
	if err := huh.NewSelect[string]().
		Title("找到多个匹配。要删除哪个会话？").
		Options(opts...).
		Value(&selected).
		Run(); err != nil {
		return "", fmt.Errorf("delete picker: %w", err)
	}
	return selected, nil
}

// IsTerminal checks if w is a terminal.
func IsTerminal(w io.Writer) bool {
	if f, ok := w.(*os.File); ok {
		fi, err := f.Stat()
		if err != nil {
			return false
		}
		return fi.Mode()&os.ModeCharDevice != 0
	}
	return false
}

// ResolveMultiple handles multiple matches for delete operations.
func ResolveMultiple(repo models.SessionRepository, input string) (*models.Session, []models.SessionMeta, error) {
	candidates, err := repo.ResolveAll(input)
	if err != nil {
		return nil, nil, err
	}

	if len(candidates) == 1 {
		sess, err := repo.Load(candidates[0].ID)
		return sess, nil, err
	}

	// Multiple matches for delete: return candidates for interactive selection.
	return nil, candidates, nil
}
