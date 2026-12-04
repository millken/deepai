package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// yamlAgentConfig represents the YAML file structure for agent definitions.
type yamlAgentConfig struct {
	Type             string   `yaml:"type"`
	Name             string   `yaml:"name"`
	Description      string   `yaml:"description"`
	SystemPrompt     string   `yaml:"system_prompt"`
	SystemPromptFile string   `yaml:"system_prompt_file"`
	DefaultTools     []string `yaml:"tools"`
	MaxToolCalls     *int     `yaml:"max_tool_calls"`
	LegacyMaxTurns   *int     `yaml:"max_turns"`
	Temperature      *float64 `yaml:"temperature"`
	Model            string   `yaml:"model"`
	Skills           []string `yaml:"skills"`
	OutputSchema     string   `yaml:"output_schema"`
}

// validateSafeName rejects names containing path separators or ".." to prevent path traversal.
func validateSafeName(name string) error {
	if strings.Contains(name, "..") || strings.ContainsAny(name, "/\\") {
		return fmt.Errorf("invalid name %q: must not contain \"..\" or path separators", name)
	}
	return nil
}

// loadAgentYAML loads an agent definition from .deepai/agents/{type}.yaml.
// Returns nil, nil if the file does not exist (not an error).
func loadAgentYAML(t AgentType, workDir string) (*AgentTypeConfig, error) {
	if workDir == "" {
		return nil, nil
	}
	if err := validateSafeName(string(t)); err != nil {
		return nil, err
	}
	path := filepath.Join(workDir, ".deepai", "agents", string(t)+".yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read agent yaml %s: %w", path, err)
	}

	var yc yamlAgentConfig
	if err := yaml.Unmarshal(data, &yc); err != nil {
		return nil, fmt.Errorf("parse agent yaml %s: %w", path, err)
	}

	cfg := &AgentTypeConfig{
		Type:         AgentType(yc.Type),
		Name:         yc.Name,
		Description:  yc.Description,
		SystemPrompt: yc.SystemPrompt,
		DefaultTools: yc.DefaultTools,
		Model:        yc.Model,
		Skills:       yc.Skills,
	}
	if yc.MaxToolCalls != nil {
		cfg.MaxToolCalls = *yc.MaxToolCalls
		cfg.maxToolCallsSet = true
	} else if yc.LegacyMaxTurns != nil {
		cfg.MaxToolCalls = *yc.LegacyMaxTurns
		cfg.maxToolCallsSet = true
	}
	if yc.Temperature != nil {
		cfg.Temperature = *yc.Temperature
		cfg.temperatureSet = true
	}
	if yc.OutputSchema != "" {
		schema, ok := namedSchemas[yc.OutputSchema]
		if !ok {
			return nil, fmt.Errorf("agent yaml %s: unknown output_schema %q", path, yc.OutputSchema)
		}
		cfg.OutputSchema = schema
	}

	if yc.SystemPromptFile != "" {
		agentsDir := filepath.Join(workDir, ".deepai", "agents")
		promptPath := filepath.Join(agentsDir, yc.SystemPromptFile)
		absPath, err := filepath.Abs(promptPath)
		if err != nil {
			return nil, fmt.Errorf("resolve prompt file path: %w", err)
		}
		absDir, err := filepath.Abs(agentsDir)
		if err != nil {
			return nil, fmt.Errorf("resolve agents dir: %w", err)
		}
		rel, err := filepath.Rel(absDir, absPath)
		if err != nil {
			return nil, fmt.Errorf("prompt file escapes agents directory: %s", yc.SystemPromptFile)
		}
		if strings.HasPrefix(rel, "..") {
			return nil, fmt.Errorf("prompt file escapes agents directory: %s", yc.SystemPromptFile)
		}
		promptData, err := os.ReadFile(absPath)
		if err != nil {
			return nil, fmt.Errorf("read prompt file %s: %w", promptPath, err)
		}
		cfg.SystemPrompt = strings.TrimSpace(string(promptData))
	}

	if cfg.Type == "" {
		cfg.Type = t
	}

	return cfg, nil
}

// mergeConfig overlays YAML/MD config onto base.
func mergeConfig(base AgentTypeConfig, override *AgentTypeConfig, baseIsBuiltin bool) AgentTypeConfig {
	if override == nil {
		return base
	}
	result := base

	if override.Type != "" {
		result.Type = override.Type
	}
	if override.Name != "" {
		result.Name = override.Name
	}
	if override.Description != "" {
		result.Description = override.Description
	}
	if strings.TrimSpace(override.SystemPrompt) != "" {
		result.SystemPrompt = override.SystemPrompt
	}
	if len(override.DefaultTools) > 0 {
		result.DefaultTools = append([]string(nil), override.DefaultTools...)
	}
	if override.MaxToolCalls > 0 || override.maxToolCallsSet {
		result.MaxToolCalls = override.MaxToolCalls
		result.maxToolCallsSet = true
	}
	if override.Temperature > 0 || override.temperatureSet {
		result.Temperature = override.Temperature
		result.temperatureSet = true
	}
	if strings.TrimSpace(override.Model) != "" {
		result.Model = override.Model
	}
	if len(override.Skills) > 0 {
		result.Skills = append([]string(nil), override.Skills...)
	}
	if override.Plugin != "" {
		result.Plugin = override.Plugin
	}
	if override.OutputSchema != nil {
		result.OutputSchema = override.OutputSchema
	}

	if !baseIsBuiltin && len(result.DefaultTools) == 0 {
		result.DefaultTools = []string{"read_file", "glob", "grep"}
	}
	return result
}

func resolveAgentTypeConfig(t AgentType, workDir string) AgentTypeConfig {
	return resolveAgentTypeConfigWithPlugins(t, workDir, nil)
}

func resolveAgentTypeConfigWithPlugins(t AgentType, workDir string, pluginAgentDirs []string) AgentTypeConfig {
	cfg, _ := resolveAgentTypeConfigWithPluginsReported(t, workDir, pluginAgentDirs)
	return cfg
}

func resolveAgentTypeConfigWithPluginsReported(t AgentType, workDir string, pluginAgentDirs []string) (AgentTypeConfig, []string) {
	cfg, problems, _ := resolveAgentTypeConfigResolved(t, workDir, pluginAgentDirs)
	return cfg, problems
}

func resolveAgentTypeConfigResolved(t AgentType, workDir string, pluginAgentDirs []string) (AgentTypeConfig, []string, bool) {
	var problems []string
	_, isBuiltin := BuiltinAgentTypes[t]
	if err := validateSafeName(string(t)); err != nil {
		problems = append(problems, fmt.Sprintf("%s: %v", string(t), err))
	} else {
		yamlPath := filepath.Join(workDir, ".deepai", "agents", string(t)+".yaml")
		if cfg, err := loadAgentYAML(t, workDir); err != nil {
			msg := err.Error()
			if !strings.Contains(msg, yamlPath) {
				msg = fmt.Sprintf("%s: %s", yamlPath, msg)
			}
			problems = append(problems, msg)
		} else if cfg != nil {
			return mergeConfig(BuiltinAgentTypes[t], cfg, isBuiltin), problems, true
		}

		mdPath := filepath.Join(workDir, ".deepai", "agents", string(t)+".md")
		if cfg, err := loadAgentMDFileReported(mdPath); err != nil {
			problems = append(problems, err.Error())
		} else if cfg != nil {
			return mergeConfig(BuiltinAgentTypes[t], cfg, isBuiltin), problems, true
		}

		for _, dir := range pluginAgentDirs {
			pluginPath := filepath.Join(dir, string(t)+".md")
			if cfg, err := loadAgentMDFileReported(pluginPath); err != nil {
				problems = append(problems, err.Error())
			} else if cfg != nil {
				cfg.Plugin = readAgentPluginName(filepath.Dir(dir))
				return mergeConfig(BuiltinAgentTypes[t], cfg, isBuiltin), problems, true
			}
		}
	}
	if cfg, ok := BuiltinAgentTypes[t]; ok {
		return cfg, problems, true
	}
	return BuiltinAgentTypes[AgentTypeGeneral], problems, false
}

// ResolveAgentTypeConfig resolves a role's effective profile using the same
// priority chain as SubagentExecutor.Execute.
func ResolveAgentTypeConfig(t AgentType, workDir string, pluginAgentDirs []string) (AgentTypeConfig, []string, bool) {
	return resolveAgentTypeConfigResolved(t, workDir, pluginAgentDirs)
}

func loadAgentMDFileReported(path string) (*AgentTypeConfig, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, nil
	}
	cfg, err := ParseAgentMarkdown(path)
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

func readAgentPluginName(pluginRoot string) string {
	data, err := os.ReadFile(filepath.Join(pluginRoot, ".claude-plugin", "plugin.json"))
	if err == nil {
		var m struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(data, &m) == nil && strings.TrimSpace(m.Name) != "" {
			return strings.TrimSpace(m.Name)
		}
	}
	return filepath.Base(filepath.Clean(pluginRoot))
}

// resolveLegacyToolSelectors maps removed builtin names (list_dir, find) onto
// glob ONLY when no tool or group with that literal name is registered, so
// pre-#73 agent profiles still resolve while same-named MCP/custom tools remain
// addressable in allowlists.
func resolveLegacyToolSelectors(selectors []string, hasSelector func(string) bool) []string {
	if len(selectors) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(selectors))
	out := make([]string, 0, len(selectors))
	for _, raw := range selectors {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if (name == "list_dir" || name == "find") && !hasSelector(name) && hasSelector("glob") {
			name = "glob"
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}
