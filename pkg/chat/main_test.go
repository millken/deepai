package chat

import (
	"os"
	"testing"

	"github.com/millken/deepai/pkg/agent"
)

// TestMain strips ambient DEEPAI_* exports before any test runs: agent.New
// reads them inside every Repl, and a `go test` launched from a deepai session
// inherits DEEPAI_TOKEN_METRICS=1 and appends fixture sessions to the user's
// real metrics file (pkg/agent's TestMain does the same for its own package).
// Tests that exercise the env path opt back in explicitly via t.Setenv.
func TestMain(m *testing.M) {
	os.Unsetenv("DEEPAI_TOKEN_METRICS")
	os.Unsetenv("DEEPAI_TOKEN_AGING")
	os.Unsetenv(agent.EnvMaxOutputTokens)
	os.Unsetenv(agent.EnvStreamIdleTimeout)
	os.Exit(m.Run())
}
