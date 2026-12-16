package config

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestUnknownConfigKeys_CatchesTheTypoThatCostASession(t *testing.T) {
	data := []byte("provider: anthropic\nmodel: glm-5.2\ncotext_window: 1000000\nrequest_timeout: 0\ntoken_aging: true\n")

	got := unknownConfigKeys(data)
	if len(got) != 1 {
		t.Fatalf("want exactly 1 unknown key, got %+v", got)
	}
	if got[0].name != "cotext_window" {
		t.Errorf("name = %q, want cotext_window", got[0].name)
	}
	if got[0].line != 3 {
		t.Errorf("line = %d, want 3", got[0].line)
	}
}

func TestLoadConfig_UnknownKeyIsNotFatal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(
		"provider: anthropic\nmodel: glm-5.2\ncotext_window: 1000000\ntoken_aging: true\nsome_future_knob: 7\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("unknown keys must not fail the load: %v", err)
	}
	if cfg.Provider != "anthropic" || cfg.Model != "glm-5.2" || !cfg.TokenAging {
		t.Errorf("recognized fields were lost: %+v", cfg)
	}
	if cfg.ContextWindow != 0 {
		t.Errorf("the typo'd key must stay ignored, got ContextWindow=%d", cfg.ContextWindow)
	}
}

func TestUnknownConfigKeys_CleanConfigIsSilent(t *testing.T) {
	data := []byte("provider: anthropic\nmodel: glm-5.2\ncontext_window: 1000000\ntoken_aging: true\n")
	if got := unknownConfigKeys(data); len(got) != 0 {
		t.Errorf("a valid config reported unknown keys: %+v", got)
	}
}

func TestUnknownConfigKeys_EmptyAndTypeErrorsAreSilent(t *testing.T) {
	if got := unknownConfigKeys(nil); len(got) != 0 {
		t.Errorf("empty config reported unknown keys: %+v", got)
	}
	if got := unknownConfigKeys([]byte("context_window: not-a-number\n")); len(got) != 0 {
		t.Errorf("type error was misreported as an unknown key: %+v", got)
	}
}

func TestUnknownConfigKeys_HookKeysTypedRight(t *testing.T) {
	data := []byte("provider: anthropic\n" +
		"notifications:\n" +
		"  - events: [ask, idle]\n" +
		"    webhook_url: https://example.com/hook\n" +
		"  - events: [turn_end]\n" +
		"    command: [\"/Users/x/.deepai/hooks/notify.sh\"]\n" +
		"control:\n" +
		"  command: [\"/Users/x/.deepai/hooks/control.sh\"]\n" +
		"  poll_seconds: 5\n")
	if got := unknownConfigKeys(data); len(got) != 0 {
		t.Fatalf("valid hook config reported unknown keys: %+v", got)
	}

	bad := []byte("notifications:\n  - events: [ask]\n    webhook_ur: https://example.com/hook\n")
	got := unknownConfigKeys(bad)
	if len(got) != 1 {
		t.Fatalf("want exactly 1 unknown key, got %+v", got)
	}
	if got[0].name != "webhook_ur" {
		t.Errorf("name = %q, want webhook_ur", got[0].name)
	}
	if got[0].line != 3 {
		t.Errorf("line = %d, want 3", got[0].line)
	}
}

func TestInstructionsPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	wantGlobal := filepath.Join(home, ".deepai", "AGENTS.md")
	if got := GlobalInstructions(); got != wantGlobal {
		t.Errorf("GlobalInstructions() = %q, want %q", got, wantGlobal)
	}

	workDir := t.TempDir()
	wantProject := filepath.Join(workDir, "AGENTS.md")
	if got := ProjectInstructions(workDir); got != wantProject {
		t.Errorf("ProjectInstructions(%q) = %q, want %q", workDir, got, wantProject)
	}
}

func TestInputHistoryFileForDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	if got, want := InputHistoryFileForDir(""), InputHistoryFile(); got != want {
		t.Errorf("InputHistoryFileForDir(\"\") = %q, want %q", got, want)
	}

	dirA := t.TempDir()
	dirB := t.TempDir()
	histA := InputHistoryFileForDir(dirA)
	histB := InputHistoryFileForDir(dirB)

	if histA == histB {
		t.Fatalf("distinct dirs produced identical history path %q", histA)
	}
	wantPrefix := filepath.Join(home, ".deepai", "history") + string(filepath.Separator)
	if filepath.Dir(histA)+string(filepath.Separator) != wantPrefix {
		t.Errorf("histA = %q, want under %q", histA, wantPrefix)
	}

	// Trailing slash and symlink to the same directory must resolve to the same file.
	if got := InputHistoryFileForDir(dirA + string(filepath.Separator)); got != histA {
		t.Errorf("trailing slash path = %q, want %q", got, histA)
	}
	link := filepath.Join(t.TempDir(), "link-to-a")
	if err := os.Symlink(dirA, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if got := InputHistoryFileForDir(link); got != histA {
		t.Errorf("symlink path = %q, want %q", got, histA)
	}
}

func TestLoadConfig_EffortAliasFillsReasoningEffort(t *testing.T) {
	for _, tc := range []struct {
		name, body, wantEffort string
		wantWarn               bool
	}{
		{"alias only", "model: glm-5.4\neffort: medium\n", "medium", false},
		{"canonical key wins", "reasoning_effort: high\neffort: medium\n", "high", true},
		{"non-string alias stays ignored", "effort: [medium]\n", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			saved := os.Stderr
			os.Stderr = w
			cfg, loadErr := LoadConfig(path)
			w.Close()
			os.Stderr = saved
			out, _ := io.ReadAll(r)
			r.Close()
			if loadErr != nil {
				t.Fatalf("load: %v", loadErr)
			}
			if cfg.ReasoningEffort != tc.wantEffort {
				t.Fatalf("ReasoningEffort = %q, want %q", cfg.ReasoningEffort, tc.wantEffort)
			}
			if got := bytes.Contains(out, []byte(`unknown key "effort"`)); got != tc.wantWarn {
				t.Errorf("effort warning on stderr = %v, want %v; stderr: %q", got, tc.wantWarn, out)
			}
		})
	}
}
