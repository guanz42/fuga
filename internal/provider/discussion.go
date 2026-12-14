package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"fuga/internal/config"
)

// The restricted invocation is verified against CLI flags and runtime metadata.
var minDiscussionCodexVersion = semver{major: 0, minor: 174, patch: 0}

// RunDiscussion dispatches to a registered adapter that declares restricted discussion support.
func RunDiscussion(ctx context.Context, cfg config.DiscussionProviderConfig, req RunRequest) (RunResult, bool, error) {
	key := strings.ToLower(strings.TrimSpace(cfg.CLI))
	if key == "" {
		return RunResult{}, true, fmt.Errorf("%w: cli name is empty", ErrUnknownProvider)
	}
	spec, ok := lookupAdapter(key)
	if !ok {
		return RunResult{}, true, fmt.Errorf("%w: %q", ErrUnknownProvider, cfg.CLI)
	}
	if !spec.Capabilities.CanRestrictedDiscussion || spec.Discussion == nil {
		return RunResult{}, true, fmt.Errorf("%w: %q", ErrDiscussionNotSupported, cfg.CLI)
	}
	return spec.Discussion(ctx, cfg, req)
}

func runCodexDiscussion(ctx context.Context, cfg config.DiscussionProviderConfig, req RunRequest) (RunResult, bool, error) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		return RunResult{}, true, err
	}
	version, err := probeCLIVersion(ctx, binary, req.AttemptDir)
	if err != nil {
		return RunResult{}, true, err
	}
	if err := checkMinVersion("codex discussion", version, minDiscussionCodexVersion); err != nil {
		return RunResult{}, true, err
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return RunResult{}, true, err
	}
	authDir := os.Getenv("CODEX_HOME")
	if authDir == "" {
		authDir = filepath.Join(home, ".codex")
	}
	authDir, err = filepath.Abs(authDir)
	if err != nil {
		return RunResult{}, true, err
	}
	privateHome := filepath.Join(req.AttemptDir, "home")
	if err := os.Mkdir(privateHome, 0700); err != nil {
		return RunResult{}, true, err
	}
	env := []string{"HOME=" + privateHome, "CODEX_HOME=" + authDir, "PATH=/usr/bin:/bin"}
	for _, key := range []string{"OPENAI_API_KEY", "CODEX_API_KEY"} {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}

	out := filepath.Join(req.AttemptDir, "output.txt")
	var schema string
	if req.OutputSchemaJSON != "" {
		schema = filepath.Join(req.AttemptDir, "output-schema.json")
		if err := os.WriteFile(schema, []byte(req.OutputSchemaJSON), 0600); err != nil {
			return RunResult{}, true, err
		}
	}
	args := buildCodexExecArgs("read-only", cfg.Model, out, schema, AttemptBudget{Effort: cfg.Effort})
	args = append(args[:len(args)-1],
		"--ignore-user-config", "--ignore-rules", "--strict-config", "--skip-git-repo-check",
		"-c", `approval_policy="never"`,
		"-c", `model_provider="openai"`,
		"-c", `web_search="disabled"`,
		"-c", "mcp_servers={}",
		"-c", "project_doc_max_bytes=0",
		"--enable", "skip_host_skill_discovery",
	)
	// A read-only sandbox by itself still allows host reads through the shell.
	for _, feature := range []string{
		"shell_tool", "unified_exec", "view_image", "browser_use", "computer_use", "image_generation",
		"plugins", "apps", "hooks", "skill_mcp_dependency_install", "multi_agent", "multi_agent_v2", "goals",
	} {
		args = append(args, "--disable", feature)
	}
	args = append(args, "-")

	stderr := filepath.Join(req.AttemptDir, "stderr.log")
	proc, err := RunProcessGroup(ctx, ProcessSpec{
		Name:       binary,
		Args:       args,
		Dir:        privateHome,
		Env:        env,
		StdinBytes: []byte(req.Prompt),
		StdinPath:  filepath.Join(req.AttemptDir, "input"),
		StdoutPath: filepath.Join(req.AttemptDir, "stdout.log"),
		StderrPath: stderr,
	}, req.OnStart)
	var startErr *StartError
	cleared := proc.GroupCleared || errors.As(err, &startErr)
	if err != nil {
		return RunResult{}, cleared, err
	}
	log, err := readDiscussionArtifact(stderr, 1<<20)
	if err != nil {
		return RunResult{}, cleared, err
	}
	h := parseCodexHeader(log, nil)
	if !strings.EqualFold(h.provider, "openai") || h.model != cfg.Model || h.effort != cfg.Effort ||
		h.sandbox != "read-only" || h.approval != "never" {
		return RunResult{}, cleared, errors.New("unverified Codex discussion model or permissions")
	}
	output, err := readDiscussionArtifact(out, 48<<10)
	if err != nil {
		return RunResult{}, cleared, err
	}
	result := RunResult{
		Identity: ModelIdentity{
			CLI: "codex", Version: version, RequestedModel: cfg.Model, RawModel: h.model,
			ActualModel: NormalizeModelID(h.model), MetadataSource: codexMetadataSource,
		},
		OutputText: string(output),
		Usage:      Usage{TokensUsed: parseCodexTokensUsed(log, nil)},
	}
	return result, cleared, nil
}

func readDiscussionArtifact(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxBytes {
		return nil, errors.New("invalid discussion output artifact")
	}
	return os.ReadFile(path)
}

func runClaudeDiscussion(ctx context.Context, cfg config.DiscussionProviderConfig, req RunRequest) (RunResult, bool, error) {
	if err := ctx.Err(); err != nil {
		return RunResult{}, true, err
	}
	key := os.Getenv("ANTHROPIC_API_KEY")
	if key == "" {
		return RunResult{}, true, errors.New("discussion requires ANTHROPIC_API_KEY for Claude bare mode")
	}
	for _, file := range []string{
		"/Library/Application Support/ClaudeCode/managed-settings.json",
		"/Library/Application Support/ClaudeCode/managed-settings.d",
		"/Library/Application Support/ClaudeCode/managed-mcp.json",
	} {
		if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
			return RunResult{}, true, errors.New("Claude managed configuration requires verification for discussion")
		}
	}
	binary, err := exec.LookPath("claude")
	if err != nil {
		return RunResult{}, true, err
	}
	args := buildClaudeArgs("mcp__*", cfg.Model, req.OutputSchemaJSON, AttemptBudget{Effort: cfg.Effort})
	args = append(args, "--bare", "--tools", "", "--strict-mcp-config",
		"--mcp-config", "{\"mcpServers\":{}}", "--max-turns", "1")
	home := filepath.Join(req.AttemptDir, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		return RunResult{}, true, err
	}
	stdout := filepath.Join(req.AttemptDir, "stdout.log")
	proc, err := RunProcessGroup(ctx, ProcessSpec{
		Name: binary, Args: args, Dir: home,
		Env:        []string{"HOME=" + home, "PATH=/usr/bin:/bin", "ANTHROPIC_API_KEY=" + key},
		StdinBytes: []byte(req.Prompt), StdinPath: filepath.Join(req.AttemptDir, "input"),
		StdoutPath: stdout, StderrPath: filepath.Join(req.AttemptDir, "stderr.log"),
		IdleTimeout: 45 * time.Second,
	}, req.OnStart)
	var startErr *StartError
	cleared := proc.GroupCleared || errors.As(err, &startErr)
	if err != nil {
		return RunResult{}, cleared, err
	}
	info, err := os.Stat(stdout)
	if err != nil || info.Size() > 1<<20 {
		return RunResult{}, cleared, errors.New("invalid discussion output length")
	}
	raw, err := os.ReadFile(stdout)
	if err != nil {
		return RunResult{}, cleared, err
	}
	parsed := parseClaudeEnvelope(raw)
	var version string
	var initialized, finished bool
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var ev struct {
			IsError bool              `json:"is_error"`
			Type    string            `json:"type"`
			Subtype string            `json:"subtype"`
			Version string            `json:"claude_code_version"`
			Tools   []string          `json:"tools"`
			MCP     []json.RawMessage `json:"mcp_servers"`
			Message struct{ Content []struct{ Type, Name string } }
		}
		if json.Unmarshal(line, &ev) != nil || ev.Type == "" || finished || ev.IsError || ev.Type == "error" {
			return RunResult{}, cleared, errors.New("invalid or failed discussion stream")
		}
		if ev.Type == "result" {
			if !initialized || ev.Subtype != "" && ev.Subtype != "success" {
				return RunResult{}, cleared, errors.New("invalid discussion result")
			}
			finished = true
		}
		if ev.Type == "system" && ev.Subtype == "init" {
			if initialized || ev.Tools == nil || ev.MCP == nil {
				return RunResult{}, cleared, errors.New("unverified discussion capabilities")
			}
			initialized = true
			version = strings.TrimSpace(ev.Version)
			for _, tool := range ev.Tools {
				// Structured output is a result channel, not a host capability.
				if tool != "StructuredOutput" && tool != "EndConversation" {
					return RunResult{}, cleared, errors.New("discussion provider advertised an unexpected tool")
				}
			}
			if len(ev.MCP) > 0 {
				return RunResult{}, cleared, errors.New("discussion provider advertised MCP")
			}
		}
		for _, item := range ev.Message.Content {
			if item.Type == "tool_use" && item.Name != "StructuredOutput" {
				return RunResult{}, cleared, errors.New("discussion provider attempted a tool call")
			}
		}
	}
	res := RunResult{
		Identity: ModelIdentity{CLI: "claude", Version: version, RequestedModel: cfg.Model,
			RawModel: parsed.rawModel, ActualModel: parsed.actualModel, MetadataSource: claudeMetadataSource},
		OutputText: parsed.resultText, Usage: Usage{TokensUsed: parsed.tokensUsed, CostUSD: parsed.costUSD},
	}
	if !finished || !parsed.hasResult || !parsed.ok || parsed.actualModel == "" || checkMinVersion("claude", version, minClaudeVersion) != nil {
		return res, cleared, errors.New("discussion provider identity or result could not be verified")
	}
	return res, cleared, nil
}
