package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
)

const appName = ".deepai"

// Version may be set at compile-time via -ldflags.
var Version string

// ResolveVersion returns Version or falls back to Go build info.
func ResolveVersion() string {
	if Version == "" {
		if i, ok := debug.ReadBuildInfo(); ok {
			Version = i.Main.Version
		}
	}
	return Version
}

// Home returns the deepai home directory (~/.deepai).
// Computed dynamically from os.UserHomeDir so tests using t.Setenv("HOME", ...)
// do not collide with a cached sync.Once value.
func Home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(h, appName)
}

// ConfigFile returns the path to config.yaml.
func ConfigFile() string {
	return filepath.Join(Home(), "config.yaml")
}

// EnvFile returns the path to .env.
func EnvFile() string {
	return filepath.Join(Home(), ".env")
}

// SandboxDir returns the path to the sandbox session root (~/.deepai/sandbox).
func SandboxDir() string {
	return filepath.Join(Home(), "sandbox")
}

// DBFile returns the path to the unified SQLite database.
func DBFile() string {
	return filepath.Join(Home(), "deepai.db")
}

// InputHistoryFile returns the path to the global CLI input history file.
func InputHistoryFile() string {
	return filepath.Join(Home(), "input_history")
}

// InputHistoryFileForDir returns the project-scoped CLI input history file
// under ~/.deepai/history/<hash> for workDir (with symlinks resolved and cleaned).
// Falls back to the global InputHistoryFile when workDir is empty.
func InputHistoryFileForDir(workDir string) string {
	if workDir == "" {
		return InputHistoryFile()
	}
	canonical := workDir
	if resolved, err := filepath.EvalSymlinks(workDir); err == nil {
		canonical = resolved
	}
	canonical = filepath.Clean(canonical)
	sum := sha256.Sum256([]byte(canonical))
	return filepath.Join(Home(), "history", hex.EncodeToString(sum[:16]))
}

// LogsDir returns the path to ~/.deepai/logs.
func LogsDir() string {
	h := Home()
	if h == "" {
		return ""
	}
	return filepath.Join(h, "logs")
}

// DefaultErrorLogFile returns the default Warn/Error log path (~/.deepai/logs/error.log).
func DefaultErrorLogFile() string {
	d := LogsDir()
	if d == "" {
		return ""
	}
	return filepath.Join(d, "error.log")
}

// GlobalInstructions returns the path to the global AGENTS.md.
func GlobalInstructions() string {
	return filepath.Join(Home(), "AGENTS.md")
}

// ProjectInstructions returns the path to the project-level AGENTS.md.
func ProjectInstructions(workDir string) string {
	return filepath.Join(workDir, "AGENTS.md")
}

// EnsureHome creates ~/.deepai and all standard sub-directories.
func EnsureHome() error {
	dir := Home()
	if dir == "" {
		return fmt.Errorf("cannot determine home directory")
	}
	for _, sub := range []string{"sessions", "logs", "memories", "offload"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0700); err != nil {
			return fmt.Errorf("create %s/%s: %w", dir, sub, err)
		}
	}
	return os.MkdirAll(dir, 0700)
}
