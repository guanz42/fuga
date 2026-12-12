package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"fuga/internal/config"
)

// Use a private Pi profile with only the user's model registry. In particular,
// do not load global settings, extensions, project trust, or conversation history.
func runPiDiscussion(ctx context.Context, cfg config.DiscussionProviderConfig, req RunRequest) (RunResult, bool, error) {
	upstream, model, err := cfg.PiTarget()
	if err != nil {
		return RunResult{}, true, err
	}
	binary, err := exec.LookPath("pi")
	if err != nil {
		return RunResult{}, true, err
	}
	version, err := probeCLIVersion(ctx, binary, req.AttemptDir)
	if err != nil {
		return RunResult{}, true, err
	}
	if err := checkMinVersion("pi discussion", version, semver{major: 1, minor: 10}); err != nil {
		return RunResult{}, true, err
	}
	source := os.Getenv("PI_CODING_AGENT_DIR")
	if source == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return RunResult{}, true, err
		}
		source = filepath.Join(home, ".pi", "agent")
	}
	registry, err := filepath.Abs(filepath.Join(source, "models.json"))
	if err != nil {
		return RunResult{}, true, err
	}
	private := filepath.Join(req.AttemptDir, "home")
	if err := os.Mkdir(private, 0700); err != nil {
		return RunResult{}, true, err
	}
	if err := os.Symlink(registry, filepath.Join(private, "models.json")); err != nil {
		return RunResult{}, true, err
	}
	path := "/usr/bin:/bin"
	if node, err := exec.LookPath("node"); err == nil {
		path = filepath.Dir(node) + ":" + path
	}
	system := "Answer without tools."
	if req.OutputSchemaJSON != "" {
		system += " Return a single JSON object matching this schema. No markdown or commentary.\n" + req.OutputSchemaJSON
	}
	args := buildPiArgs(nil, upstream, model, "", "", AttemptBudget{Effort: cfg.Effort})
	args = append(args, "--no-tools", "--no-mcp", "--no-extensions", "--no-skills", "--no-context-files",
		"--no-prompt-templates", "--no-themes", "--no-approve", "--system-prompt", system)
	stdout := filepath.Join(req.AttemptDir, "stdout.log")
	proc, err := RunProcessGroup(ctx, ProcessSpec{
		Name: binary, Args: args, Dir: private,
		Env:        []string{"HOME=" + private, "PI_CODING_AGENT_DIR=" + private, "PATH=" + path},
		StdinBytes: []byte(req.Prompt), StdinPath: filepath.Join(req.AttemptDir, "input"),
		StdoutPath: stdout, StderrPath: filepath.Join(req.AttemptDir, "stderr.log"),
	}, req.OnStart)
	var startErr *StartError
	cleared := proc.GroupCleared || errors.As(err, &startErr)
	if err != nil {
		return RunResult{}, cleared, err
	}
	raw, err := readDiscussionArtifact(stdout, 8<<20)
	if err != nil {
		return RunResult{}, cleared, err
	}
	result, err := parsePiDiscussion(raw, upstream, model, version)
	return result, cleared, err
}

func parsePiDiscussion(raw []byte, upstream, model, version string) (RunResult, error) {
	invalid := errors.New("unverified Pi discussion result, model or permissions")
	var result RunResult
	var finished, settled bool
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		var ev struct {
			Type               string
			Aborted, WillRetry bool
			Message            struct {
				Role, Provider, Model, StopReason string
				Content                           json.RawMessage
			}
		}
		if json.Unmarshal(line, &ev) != nil || ev.Type == "" || settled || ev.Aborted || ev.WillRetry ||
			strings.HasPrefix(ev.Type, "tool") || ev.Type == "error" {
			return RunResult{}, invalid
		}
		m := ev.Message
		if m.Role == "assistant" {
			if m.Provider != upstream || m.Model != model {
				return RunResult{}, invalid
			}
			var blocks []piContentBlock
			if json.Unmarshal(m.Content, &blocks) != nil {
				return RunResult{}, invalid
			}
			for _, b := range blocks {
				if b.Type != "thinking" && b.Type != "text" {
					return RunResult{}, invalid
				}
			}
		}
		switch ev.Type {
		case "turn_end":
			if finished || m.Role != "assistant" || m.StopReason != "stop" {
				return RunResult{}, invalid
			}
			finished = true
			parsed := parsePiJSONStream(line)
			if !parsed.hasResult || parsed.actualModel == "" {
				return RunResult{}, invalid
			}
			result = RunResult{
				Identity: ModelIdentity{CLI: "pi", Version: version, RequestedModel: upstream + "/" + model,
					RawModel: parsed.rawModel, ActualModel: parsed.actualModel, MetadataSource: piMetadataSource},
				OutputText: parsed.resultText, Usage: Usage{TokensUsed: parsed.tokensUsed, CostUSD: parsed.costUSD},
			}
		case "agent_settled":
			settled = true
		}
	}
	if !finished || !settled {
		return RunResult{}, invalid
	}
	return result, nil
}
