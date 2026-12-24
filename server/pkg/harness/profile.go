package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
)

// Profile maps product settings to complete official configuration rows.
// Patches replace row configuration; they do not merge nested fields.
type Profile struct {
	Home, WorkDir, Gateway, Model, Instructions string
	LaunchHome                                  string
	API                                         string
	ContextTokens, MaxOutputTokens              int64
	ImageInput                                  bool
	Preannotation                               bool
	ConnectionTest                              bool
	Permissions                                 Config
	MCP                                         json.RawMessage
	ToolEnv                                     map[string]string
	AllowedTools                                []string
	ShellEnvNames                               []string
}

func (p Profile) Patch(d Distribution) ([]byte, error) {
	if !filepath.IsAbs(p.Home) || !filepath.IsAbs(p.WorkDir) || p.Model == "" || p.Gateway == "" {
		return nil, errors.New("incomplete managed Harness profile")
	}
	api := "openai-completions"
	if p.API == "responses" {
		api = "openai-responses"
	} else if p.API != "" && p.API != "chat_completions" {
		return nil, errors.New("unsupported Harness model protocol")
	}
	rows := []map[string]any{}
	disabled := []string{"hmr", "plugin-manager", "tool-plugin-manager", "config-editor", "settings", "deepseek-account", "llm-deepseek", "llm-deepseek-account", "deepseek-llm-api-extensions", "session-title-llm", "web-search-deepseek", "web-deepseek-api", "tool-web", "skill-office", "workspace-dependencies", "schedule", "tool-schedule", "tool-ask-user", "present", "subagent", "subagent-spawn-in-process", "subagent-fork-in-process", "tool-subagent-control", "tool-subagent", "tool-subagent-fork", "permission", "session-telemetry-otel", "session-log-deepseek", "plugin-package-inventory-deepseek", "workflow-ptc", "tool-workflow"}
	for _, id := range disabled {
		rows = append(rows, map[string]any{"id": id, "disabled": true})
	}
	row := func(id string, config any) { rows = append(rows, map[string]any{"id": id, "config": config}) }
	row("sdk-jsonrpc-server", map[string]any{"maxTokensAsSuccess": false})
	rows = append(rows, map[string]any{"id": "tool-working-directory", "disabled": true})
	row("system-prompt", map[string]any{"personaPrefix": p.Instructions})
	row("credentials", map[string]any{"watch": false, "dshHome": p.LaunchHome})
	row("attachment-local", map[string]any{"dshHome": p.Home})
	row("skill-filesystem", map[string]any{"includeDefaultRoots": false, "watch": false, "customSkillDirs": []string{filepath.Join(p.WorkDir, ".agents", "skills"), filepath.Join(p.WorkDir, ".multica", "skills")}})
	row("session-persistence-jsonl", map[string]any{"root": filepath.Join(p.Home, "sessions"), "compression": "none"})
	mode := "read-only"
	if p.Permissions.WriteFiles {
		mode = "workspace-write"
	}
	row("sandbox-policy", map[string]any{"mode": mode, "workspaceRoot": p.WorkDir})
	row("approval", map[string]any{"policy": "never"})
	rows = append(rows, map[string]any{"id": "tool-bash", "disabled": !p.Permissions.Shell || runtime.GOOS == "windows"}, map[string]any{"id": "tool-pwsh", "disabled": !p.Permissions.Shell || runtime.GOOS != "windows"}, map[string]any{"id": "tool-jobs", "disabled": !p.Permissions.Shell})
	// Only task-selected business credentials are explicitly forwarded. The model
	// gateway key stays in the parent and is scrubbed by upstream subprocesses.
	row("tool-skill", map[string]any{})
	if p.Preannotation || p.ConnectionTest {
		for _, id := range []string{"tool-skill", "skill-filesystem", "tool-fs", "tool-fs-search", "tool-working-directory"} {
			rows = append(rows, map[string]any{"id": id, "disabled": true})
		}
	}
	row("shell-env", map[string]any{"dshHome": p.LaunchHome})
	input := []string{"text"}
	if p.ImageInput {
		input = append(input, "image")
	}
	// The official adapter records image/offload decisions when this budget is
	// exceeded. Original attachment objects and tool/text history remain intact.
	provider := map[string]any{"api": api, "apiKeyEnv": "DSH_MULTICA_MODEL_TOKEN", "baseURL": p.Gateway, "models": []any{map[string]any{"id": p.Model, "contextWindow": p.ContextTokens, "maxTokens": p.MaxOutputTokens, "input": input}}, "transport": "sse", "maxRequestImageBytes": 4 << 20, "retryPolicy": map[string]any{"mode": "normal", "maxRetries": 1}}
	if p.Preannotation {
		// The submission-only profile has no read tool to recover omitted input.
		// Keep the upstream image budget for its complete original image batch.
		delete(provider, "maxRequestImageBytes")
	}
	if p.ConnectionTest {
		provider["retryPolicy"] = map[string]any{"mode": "normal", "maxRetries": 0}
		rows = append(rows, map[string]any{"id": "llm-retry", "disabled": true})
	}
	row("llm-pi-ai", map[string]any{"providers": map[string]any{"multica": provider}})
	lifecycle := map[string]any{"id": "multica-lifecycle", "name": d.Lifecycle}
	lifecycleConfig := map[string]any{}
	if p.Permissions.Shell && !p.Preannotation {
		names := []string{}
		for _, name := range p.ShellEnvNames {
			upper := strings.ToUpper(name)
			if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString(name) || strings.HasPrefix(upper, "DSH_") || strings.HasPrefix(upper, "MULTICA_") || upper == "NODE_OPTIONS" {
				return nil, errors.New("invalid business shell environment name")
			}
			names = append(names, name)
		}
		sort.Strings(names)
		lifecycleConfig["shellEnvNames"] = names
	}
	if p.Preannotation {
		if len(p.AllowedTools) != 1 {
			return nil, errors.New("preannotation requires exactly one submission tool")
		}
		lifecycleConfig["allowedTools"] = p.AllowedTools
	}
	if p.ConnectionTest {
		if p.Permissions.Shell || p.Permissions.WriteFiles || p.Preannotation || len(p.AllowedTools) > 1 {
			return nil, errors.New("connection tests require an isolated read-only profile")
		}
		lifecycleConfig["allowedTools"] = append([]string{}, p.AllowedTools...)
	}
	lifecycle["config"] = lifecycleConfig
	inserts := []map[string]any{lifecycle}
	var mcp struct {
		Servers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if len(p.MCP) > 0 && json.Unmarshal(p.MCP, &mcp) != nil {
		return nil, errors.New("invalid Harness MCP configuration")
	}
	names := make([]string, 0, len(mcp.Servers))
	for name := range mcp.Servers {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) > 32 {
		return nil, errors.New("too many Harness MCP servers")
	}
	for i, name := range names {
		if !regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`).MatchString(name) {
			return nil, fmt.Errorf("invalid MCP namespace %q", name)
		}
		s := mcp.Servers[name]
		config := map[string]any{"serverName": name, "failOnStartupError": true, "toolCallTimeoutMs": 60000}
		if s.URL != "" {
			config["transport"] = "streamable-http"
			config["url"] = s.URL
			config["headers"] = s.Headers
		} else {
			if !p.Permissions.Shell {
				return nil, errors.New("stdio MCP requires shell permission")
			}
			if s.Command == "" {
				return nil, errors.New("MCP command is missing")
			}
			env := map[string]string{}
			for k, v := range p.ToolEnv {
				env[k] = v
			}
			for k, v := range s.Env {
				upper := strings.ToUpper(k)
				if strings.HasPrefix(upper, "DSH_") || upper == "NODE_OPTIONS" {
					return nil, errors.New("MCP cannot override managed Harness environment variables")
				}
				env[k] = v
			}
			config["transport"] = "stdio"
			config["command"] = s.Command
			config["args"] = s.Args
			config["env"] = env
			config["cwd"] = p.WorkDir
		}
		inserts = append(inserts, map[string]any{"id": fmt.Sprintf("multica-mcp-%d", i), "name": "@deepseek-ai/dsh-mcp-client", "config": config})
	}
	rows = append(rows, map[string]any{"insert": inserts})
	return json.MarshalIndent(rows, "", "  ")
}
