package workflow

import (
	"os"
	"testing"

	"github.com/millken/deepai/pkg/agent"
)

// TestMain strips ambient DEEPAI_* exports before any test runs: the authoring
// agent is built through agent.New, and a `go test` launched from a deepai
// session inherits DEEPAI_TOKEN_METRICS=1 and appends the "workflow-author"
// fixture session to the user's real metrics file (pkg/agent's TestMain does
// the same for its own package). Tests that exercise the env path opt back in
// explicitly via t.Setenv.
func TestMain(m *testing.M) {
	os.Unsetenv("DEEPAI_TOKEN_METRICS")
	os.Unsetenv("DEEPAI_TOKEN_AGING")
	os.Unsetenv(agent.EnvMaxOutputTokens)
	os.Unsetenv(agent.EnvStreamIdleTimeout)
	os.Exit(m.Run())
}
