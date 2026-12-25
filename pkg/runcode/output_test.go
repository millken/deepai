package runcode

import (
	"strings"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/models"
)

// A script that only logs has no return value: the render must not print a
// "result:\nundefined" section in front of its logs, and must say so plainly
// when there is neither a return value nor any log output.
func TestRenderNilValueOmitsUndefinedResult(t *testing.T) {
	withLogs := Render(RunOutput{Outcome: OutcomeOK, Logs: "step one\nstep two"}, "s", "")
	if strings.Contains(withLogs.Content, "result:") || strings.Contains(withLogs.Content, "undefined") {
		t.Fatalf("logged-only run should not render a result section:\n%s", withLogs.Content)
	}
	if !strings.Contains(withLogs.Content, "logs:\nstep one\nstep two") || !strings.HasSuffix(withLogs.Content, "writes: none") {
		t.Fatalf("logged-only run lost its logs or writes line:\n%s", withLogs.Content)
	}

	empty := Render(RunOutput{Outcome: OutcomeOK}, "s", "")
	if strings.Contains(empty.Content, "undefined") {
		t.Fatalf("empty run must not say undefined:\n%s", empty.Content)
	}
	if !strings.Contains(empty.Content, "result: (none)") {
		t.Fatalf("empty run should mark the missing result explicitly:\n%s", empty.Content)
	}
}

// A bare "script timed out" left the model to guess the budget — and, when
// timeout_sec had been clamped, that it had asked for more than it got.
func TestRenderTimeoutTextCarriesBudget(t *testing.T) {
	cases := []struct {
		note  string
		wants []string
	}{
		{timeoutNote(0, defaultTimeoutSec*time.Second), []string{"script timed out after the 120s budget", "up to 600"}},
		{timeoutNote(700, maxTimeoutSec*time.Second), []string{"after the 600s budget", "timeout_sec=700 clamped to the 600s max"}},
	}
	for _, tc := range cases {
		res := Render(RunOutput{Outcome: OutcomeTimeout}, "s", tc.note)
		if res.Status != models.CallStatusFailed || res.Error != res.Content {
			t.Fatalf("status=%s error==content=%v, want failed with Error==Content", res.Status, res.Error == res.Content)
		}
		for _, want := range tc.wants {
			if !strings.Contains(res.Error, want) {
				t.Errorf("timeout text missing %q:\n%s", want, res.Error)
			}
		}
		if !strings.HasSuffix(res.Error, "writes: none") {
			t.Errorf("writes line must stay last:\n%s", res.Error)
		}
	}
}
