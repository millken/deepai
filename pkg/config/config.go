package config

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/millken/deepai/pkg/hook"
	"github.com/millken/deepai/pkg/llm"
	"gopkg.in/yaml.v3"
)

// Config represents the deepai configuration stored in ~/.deepai/config.yaml.
// Secrets (API keys) are stored separately in ~/.deepai/.env.
type Config struct {
	Provider        string   `yaml:"provider,omitempty"`
	Model           string   `yaml:"model,omitempty"`
	DatabaseURL     string   `yaml:"database_url,omitempty"`
	ContextWindow   int      `yaml:"context_window,omitempty"`
	BaseURL         string   `yaml:"base_url,omitempty"`
	RequestTimeout  int      `yaml:"request_timeout,omitempty"`
	ReasoningEffort string   `yaml:"reasoning_effort,omitempty"`
	Temperature     *float64 `yaml:"temperature,omitempty"`
	Mode            string   `yaml:"mode,omitempty"`

	TokenMetrics string `yaml:"token_metrics,omitempty"`
	TokenAging   bool   `yaml:"token_aging,omitempty"`
	RunCode      bool   `yaml:"run_code,omitempty"`
	ToolSearch   bool   `yaml:"tool_search,omitempty"`

	SessionKeepTurns       int    `yaml:"session_keep_turns,omitempty"`
	SessionSummaryDisabled bool   `yaml:"session_summary_disabled,omitempty"`
	SessionSummaryModel    string `yaml:"session_summary_model,omitempty"`
	ToolOffloadBytes       int    `yaml:"tool_offload_bytes,omitempty"`

	ReviewAfterEdit       bool   `yaml:"review_after_edit,omitempty"`
	ReviewTokenBudget     int    `yaml:"review_token_budget,omitempty"`
	ReviewTimeoutMinutes  int    `yaml:"review_timeout,omitempty"`
	ReviewMaxToolCalls    int    `yaml:"review_max_tool_calls,omitempty"`
	ReviewModel           string `yaml:"review_model,omitempty"`
	ReviewReasoningEffort string `yaml:"review_reasoning_effort,omitempty"`

	SubagentTimeoutMinutes int `yaml:"subagent_timeout,omitempty"`

	Notifications []hook.NotificationConfig `yaml:"notifications,omitempty"`
	Control       *hook.ControlConfig       `yaml:"control,omitempty"`

	Models []llm.ModelDef `yaml:"models,omitempty"`
}

// IsAutonomous reports whether the configured mode skips user prompts.
func (c Config) IsAutonomous() bool {
	return strings.EqualFold(strings.TrimSpace(c.Mode), "autonomous")
}

// ApplyTokenEfficiencyEnv bridges config.yaml token-efficiency settings to the
// environment variables read at the agent.New() chokepoint. Explicit env values
// win over config.yaml.
func ApplyTokenEfficiencyEnv(cfg Config) {
	if v := strings.TrimSpace(cfg.TokenMetrics); v != "" && os.Getenv("DEEPAI_TOKEN_METRICS") == "" {
		os.Setenv("DEEPAI_TOKEN_METRICS", v)
	}
	if cfg.TokenAging && os.Getenv("DEEPAI_TOKEN_AGING") == "" {
		os.Setenv("DEEPAI_TOKEN_AGING", "1")
	}
	if cfg.RunCode && os.Getenv("DEEPAI_RUN_CODE") == "" {
		os.Setenv("DEEPAI_RUN_CODE", "1")
	}
	if cfg.ToolSearch && os.Getenv("DEEPAI_TOOL_SEARCH") == "" {
		os.Setenv("DEEPAI_TOOL_SEARCH", "1")
	}
}

// LoadConfig reads and parses config.yaml, warning on unrecognized keys.
func LoadConfig(path string) (Config, error) {
	var cfg Config
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("read config: %w", err)
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config: %w", err)
	}
	consumed := map[string]bool{}
	if applyEffortAlias(&cfg, data) {
		consumed[effortAliasKey] = true
	}
	warnUnknownConfigKeys(path, data, consumed)
	return cfg, nil
}

// effortAliasKey is what users write for ReasoningEffort — every UI surface
// (the /model picker, the status bar) calls the setting "effort" — so it is
// accepted as an alias of reasoning_effort instead of being dropped with a
// warning that only ever reaches error.log, leaving the session on the
// provider's default (max) effort.
const effortAliasKey = "effort"

// applyEffortAlias fills an unset ReasoningEffort from a top-level `effort:`
// string and reports whether it did.
func applyEffortAlias(cfg *Config, data []byte) bool {
	if strings.TrimSpace(cfg.ReasoningEffort) != "" {
		return false
	}
	var top map[string]any
	if err := yaml.Unmarshal(data, &top); err != nil {
		return false
	}
	v, ok := top[effortAliasKey].(string)
	if !ok {
		return false
	}
	cfg.ReasoningEffort = strings.TrimSpace(v)
	return true
}

type configKeyIssue struct {
	name string
	line int
}

var unknownFieldRE = regexp.MustCompile(`(?:line (\d+): )?field (\S+) not found in type`)

func warnUnknownConfigKeys(path string, data []byte, consumed map[string]bool) {
	for _, key := range unknownConfigKeys(data) {
		if consumed[key.name] {
			continue
		}
		msg := fmt.Sprintf("%s: unknown key %q was ignored — check for a typo", path, key.name)
		if key.line > 0 {
			msg = fmt.Sprintf("%s line %d: unknown key %q was ignored — check for a typo",
				path, key.line, key.name)
		}
		fmt.Fprintf(os.Stderr, "  config warning: %s\n", msg)
		slog.Warn("unknown config key ignored", "path", path, "key", key.name, "line", key.line)
	}
}

func unknownConfigKeys(data []byte) []configKeyIssue {
	var probe Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err := dec.Decode(&probe)
	if err == nil {
		return nil
	}
	var typeErr *yaml.TypeError
	if !errors.As(err, &typeErr) {
		return nil
	}
	var out []configKeyIssue
	for _, e := range typeErr.Errors {
		m := unknownFieldRE.FindStringSubmatch(e)
		if m == nil {
			continue
		}
		line, _ := strconv.Atoi(m[1])
		out = append(out, configKeyIssue{name: m[2], line: line})
	}
	return out
}
