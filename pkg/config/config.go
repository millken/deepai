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

	MemoryAutoRefineDisabled bool `yaml:"memory_auto_refine_disabled,omitempty"`
	MemoryRefineInterval     int  `yaml:"memory_refine_interval,omitempty"`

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

	PRReviewAutoDisabled bool   `yaml:"pr_review_auto_disabled,omitempty"`
	PRAutoMerge          bool   `yaml:"pr_auto_merge,omitempty"`
	PRReviewRounds       int    `yaml:"pr_review_rounds,omitempty"`
	PRReviewMinSeverity  string `yaml:"pr_review_min_severity,omitempty"`

	MissionOnPlan          bool `yaml:"mission_on_plan,omitempty"`
	SubagentTimeoutMinutes int  `yaml:"subagent_timeout,omitempty"`

	Notifications []hook.NotificationConfig `yaml:"notifications,omitempty"`
	Control       *hook.ControlConfig       `yaml:"control,omitempty"`

	Models   []llm.ModelDef `yaml:"models,omitempty"`
	Schedule ScheduleYAML   `yaml:"schedule,omitempty"`
}

// ScheduleYAML is the `schedule:` section of ~/.deepai/config.yaml.
type ScheduleYAML struct {
	Enabled               *bool  `yaml:"enabled,omitempty"`
	Timezone              string `yaml:"timezone,omitempty"`
	Confirm               string `yaml:"confirm,omitempty"`
	ConfirmTimeout        string `yaml:"confirm_timeout,omitempty"`
	AllowNested           bool   `yaml:"allow_nested,omitempty"`
	MinInterval           string `yaml:"min_interval,omitempty"`
	MaxSchedules          int    `yaml:"max_schedules,omitempty"`
	MaxConcurrentRuns     int    `yaml:"max_concurrent_runs,omitempty"`
	MaxRunsPerDay         int    `yaml:"max_runs_per_day,omitempty"`
	RunHistory            int    `yaml:"run_history,omitempty"`
	DefaultTimeout        string `yaml:"default_timeout,omitempty"`
	DefaultAnswerTimeout  string `yaml:"default_answer_timeout,omitempty"`
	DefaultMaxAutoAnswers int    `yaml:"default_max_auto_answers,omitempty"`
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
	warnUnknownConfigKeys(path, data)
	return cfg, nil
}

type configKeyIssue struct {
	name string
	line int
}

var unknownFieldRE = regexp.MustCompile(`(?:line (\d+): )?field (\S+) not found in type`)

func warnUnknownConfigKeys(path string, data []byte) {
	for _, key := range unknownConfigKeys(data) {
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
