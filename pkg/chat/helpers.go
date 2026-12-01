package chat

import "unicode/utf8"

func (r *ChatRepl) drainInterrupt() {
	ch := r.ui.InterruptCh()
	if ch == nil {
		return
	}
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "\n(truncated)"
}
