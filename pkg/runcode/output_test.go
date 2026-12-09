package runcode

import (
	"strings"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/models"
)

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
