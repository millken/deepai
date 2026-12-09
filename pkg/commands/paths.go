package commands

import "github.com/millken/deepai/pkg/config"

const appName = ".deepai"

// Home returns the deepai home directory (~/.deepai).
func Home() string { return config.Home() }

// ConfigFile returns the path to config.yaml.
func ConfigFile() string { return config.ConfigFile() }

// EnvFile returns the path to .env.
func EnvFile() string { return config.EnvFile() }

// SandboxDir returns the path to the sandbox session root (~/.deepai/sandbox).
func SandboxDir() string { return config.SandboxDir() }

// DBFile returns the path to the unified SQLite database.
func DBFile() string { return config.DBFile() }

// InputHistoryFile returns the path to the global CLI input history file.
func InputHistoryFile() string { return config.InputHistoryFile() }

// InputHistoryFileForDir returns the project-scoped CLI input history file for workDir.
func InputHistoryFileForDir(workDir string) string { return config.InputHistoryFileForDir(workDir) }

// LogsDir returns the path to ~/.deepai/logs.
func LogsDir() string { return config.LogsDir() }

// DefaultErrorLogFile returns the default Warn/Error log path (~/.deepai/logs/error.log).
func DefaultErrorLogFile() string { return config.DefaultErrorLogFile() }

// GlobalInstructions returns the path to the global AGENTS.md.
func GlobalInstructions() string { return config.GlobalInstructions() }

// ProjectInstructions returns the path to the project-level AGENTS.md.
func ProjectInstructions(workDir string) string { return config.ProjectInstructions(workDir) }

// EnsureHome creates ~/.deepai and all standard sub-directories.
func EnsureHome() error { return config.EnsureHome() }
