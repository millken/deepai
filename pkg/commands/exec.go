package commands

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/millken/deepai/pkg/agent"
	"github.com/millken/deepai/pkg/chat"
	"github.com/millken/deepai/pkg/llm"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
	"github.com/millken/deepai/pkg/tools/builtin"
	"github.com/spf13/cobra"
)

type execEnvelope struct {
	Result    string `json:"result"`
	SessionID string `json:"session_id"`
	IsError   bool   `json:"is_error"`
}

var execFlags struct {
	Query        string
	Resume       string
	Model        string
	OutputFormat string
	ReadOnly     bool
	MaxToolCalls int
}

func addExec(topLevel *cobra.Command) {
	cmd := &cobra.Command{
		Use:   "exec",
		Short: "Run a single non-interactive query (headless mode for workflows and scripts)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runExec(cmd.Context(), os.Stdout)
		},
	}
	cmd.Flags().StringVarP(&execFlags.Query, "query", "q", "", "Prompt to execute")
	cmd.Flags().StringVarP(&execFlags.Resume, "resume", "r", "", "Resume an existing session by ID")
	cmd.Flags().StringVarP(&execFlags.Model, "model", "m", "", "Override model from config")
	cmd.Flags().StringVar(&execFlags.OutputFormat, "output-format", "text", "Output format: text or json")
	cmd.Flags().BoolVar(&execFlags.ReadOnly, "read-only", false, "Restrict tools to read-only file inspection")
	cmd.Flags().IntVar(&execFlags.MaxToolCalls, "max-tool-calls", 0, "Max executed tool calls per run (0=unlimited)")
	topLevel.AddCommand(cmd)
}

func emitExecResult(w io.Writer, format string, env execEnvelope) error {
	if strings.EqualFold(strings.TrimSpace(format), "json") {
		raw, err := json.Marshal(env)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(raw))
		return err
	}
	if env.IsError {
		return errors.New(env.Result)
	}
	_, err := fmt.Fprintln(w, env.Result)
	return err
}

func runExec(ctx context.Context, out io.Writer) error {
	query := strings.TrimSpace(execFlags.Query)
	if query == "" {
		err := errors.New("--query is required")
		_ = emitExecResult(out, execFlags.OutputFormat, execEnvelope{Result: err.Error(), IsError: true})
		return err
	}
	format := strings.ToLower(strings.TrimSpace(execFlags.OutputFormat))
	if format != "" && format != "text" && format != "json" {
		return fmt.Errorf("unsupported --output-format %q (want text or json)", execFlags.OutputFormat)
	}

	fail := func(sessionID string, err error) error {
		if format == "json" {
			_ = emitExecResult(out, format, execEnvelope{Result: err.Error(), SessionID: sessionID, IsError: true})
		}
		return err
	}

	cfg, err := LoadConfig(ConfigFile())
	if err != nil {
		return fail("", err)
	}
	applyTokenEfficiencyEnv(cfg)
	if cfg.Provider == "" && len(cfg.Models) == 0 {
		return fail("", errors.New("no provider configured"))
	}

	var modelRegistry *llm.ModelRegistry
	if len(cfg.Models) > 0 {
		defaultName := resolveDefaultAlias(cfg.Models, execFlags.Model, cfg.Model)
		modelRegistry, err = llm.NewModelRegistry(cfg.Models, defaultName)
		if err != nil {
			return fail("", fmt.Errorf("build model registry: %w", err))
		}
		if execFlags.Model != "" && !modelRegistry.Has(execFlags.Model) {
			def, _ := modelRegistry.Resolve(defaultName)
			provider := def.Provider
			if provider == "" {
				provider = cfg.Provider
			}
			tmpReg, err2 := llm.NewModelRegistry(append(cfg.Models, llm.ModelDef{
				Name: execFlags.Model, Provider: provider, Model: execFlags.Model, BaseURL: cfg.BaseURL,
			}), execFlags.Model)
			if err2 != nil {
				return fail("", fmt.Errorf("build model registry with -m override: %w", err2))
			}
			modelRegistry = tmpReg
		}
	} else {
		modelName := cfg.Model
		if execFlags.Model != "" {
			modelName = execFlags.Model
		}
		if modelName == "" {
			modelName = "default"
		}
		modelRegistry = llm.NewSingleModelRegistry(cfg.Provider, modelName, cfg.BaseURL)
	}

	if cfg.ContextWindow <= 0 {
		cfg.ContextWindow = 192000
	}
	provider, resolvedModel, err := modelRegistry.ProviderFor(modelRegistry.DefaultName())
	if err != nil {
		return fail("", fmt.Errorf("resolve default model: %w", err))
	}

	workDir, err := os.Getwd()
	if err != nil {
		return fail("", err)
	}

	registry := tools.NewRegistry()
	for _, tool := range builtin.FileTools() {
		if execFlags.ReadOnly {
			switch tool.Name {
			case "read_file", "grep", "glob", "code_map":
			default:
				continue
			}
		}
		mustRegisterTool(registry, tool)
	}
	if !execFlags.ReadOnly {
		mustRegisterTool(registry, builtin.BashTool())
	}

	var systemPrompt string
	for _, p := range []string{GlobalInstructions(), ProjectInstructions(workDir)} {
		data, readErr := os.ReadFile(p)
		if readErr != nil {
			continue
		}
		if content := strings.TrimSpace(string(data)); content != "" {
			if systemPrompt != "" {
				systemPrompt += "\n\n"
			}
			systemPrompt += content
		}
	}

	dsn := DBFile() + "?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fail("", fmt.Errorf("open database: %w", err))
	}
	defer db.Close()

	sessStore := chat.NewSQLiteSessionStoreFromDB(db)
	if err := sessStore.Migrate(); err != nil {
		return fail("", fmt.Errorf("migrate session schema: %w", err))
	}

	var sess *models.Session
	var history []models.Message
	if rid := strings.TrimSpace(execFlags.Resume); rid != "" {
		sess, err = sessStore.Load(rid)
		if err != nil {
			return fail(rid, fmt.Errorf("load session %q: %w", rid, err))
		}
		history, err = sessStore.LoadMessages(sess.ID)
		if err != nil {
			return fail(sess.ID, fmt.Errorf("load session messages: %w", err))
		}
	} else {
		sess, err = sessStore.Create(models.CreateOpts{CWD: workDir})
		if err != nil {
			return fail("", fmt.Errorf("create session: %w", err))
		}
	}

	userMsg := models.Message{Role: "user", Content: query}
	history = append(history, userMsg)
	_ = sessStore.AppendMessage(sess.ID, userMsg)

	ag := agent.New(agent.AgentConfig{
		LLMProvider:     provider,
		Tools:           registry,
		MaxToolCalls:    execFlags.MaxToolCalls,
		Model:           resolvedModel,
		ReasoningEffort: strings.TrimSpace(cfg.ReasoningEffort),
		SystemPrompt:    systemPrompt,
		Temperature:     cfg.Temperature,
		MaxTokens:       subagentMaxTokens(),
		RequestTimeout:  resolveRequestTimeout(cfg.RequestTimeout),
		ContextWindow:   cfg.ContextWindow,
		WorkDir:         workDir,
		PlanMode:        execFlags.ReadOnly,
	})

	res, err := ag.Run(ctx, sess.ID, history)
	if err != nil {
		return fail(sess.ID, err)
	}
	if strings.TrimSpace(res.FinalOutput) != "" {
		_ = sessStore.AppendMessage(sess.ID, models.Message{Role: "assistant", Content: res.FinalOutput})
	}
	return emitExecResult(out, format, execEnvelope{
		Result:    res.FinalOutput,
		SessionID: sess.ID,
		IsError:   false,
	})
}
