package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"fuga/internal/config"
)

var minAgyVersion = semver{major: 1, minor: 5, patch: 0}

const agyMetadataSource = "agy_cli_log"

var agySelectedModelRe = regexp.MustCompile(`Propagating selected model override to backend:\s+label="([^"]+)"`)

// AgyAdapter adapts the Antigravity CLI (`agy`) for writable Dev and read-only Review roles
// using its native `--output-format stream-json` headless print mode and per-attempt `--log-file`.
type AgyAdapter struct {
	binary         string
	prefixArgs     []string
	role           Role
	mode           string
	sandbox        bool
	requestedModel string
	defaultBudget  AttemptBudget
}

func init() {
	RegisterAdapter(AdapterSpec{
		Name:         "agy",
		Capabilities: config.MustLookupAgentSpec("agy").Capabilities,
		Factory: func(role Role, cfg config.ProviderConfig) (Provider, error) {
			return NewAgyAdapter(role, cfg)
		},
	})
}

// NewAgyAdapter validates role permissions and builds an AgyAdapter.
func NewAgyAdapter(role Role, cfg config.ProviderConfig) (*AgyAdapter, error) {
	bin, prefix := resolveProviderCommand("agy", cfg.Command)
	return newAgyAdapterWithCommand(bin, prefix, role, cfg)
}

func newAgyAdapterWithCommand(binary string, prefixArgs []string, role Role, cfg config.ProviderConfig) (*AgyAdapter, error) {
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	sandbox := true
	if sb := strings.ToLower(strings.TrimSpace(cfg.Sandbox)); sb == "false" || sb == "off" || sb == "0" {
		sandbox = false
	}

	switch role {
	case RoleDev:
		if mode == "" {
			mode = "accept-edits"
		}
		if mode != "accept-edits" && mode != "auto" {
			return nil, fmt.Errorf("%w: agy dev role requires mode \"accept-edits\" or \"auto\", got %q", ErrUnsafePermissions, mode)
		}
	case RoleReview:
		if mode == "" {
			mode = "plan"
		}
		if mode != "plan" {
			return nil, fmt.Errorf("%w: agy review role requires read-only mode \"plan\", got %q", ErrUnsafePermissions, mode)
		}
		sandbox = true
	default:
		return nil, fmt.Errorf("%w: invalid role %q", ErrRoleNotSupported, role)
	}

	return &AgyAdapter{
		binary:         binary,
		prefixArgs:     prefixArgs,
		role:           role,
		mode:           mode,
		sandbox:        sandbox,
		requestedModel: strings.TrimSpace(cfg.Model),
		defaultBudget: AttemptBudget{
			MaxBudgetUSD: cfg.MaxBudgetUSD,
			Effort:       strings.ToLower(strings.TrimSpace(cfg.Effort)),
		},
	}, nil
}

func (a *AgyAdapter) Name() string { return "agy" }

func (a *AgyAdapter) Capabilities() RoleCapabilities {
	return config.MustLookupAgentSpec("agy").Capabilities
}

// Probe validates CLI version and runs a read-only plan invocation to extract trusted model metadata
// from the per-attempt agy CLI log.
func (a *AgyAdapter) Probe(ctx context.Context, req ProbeRequest) (ModelIdentity, error) {
	if req.AttemptDir == "" {
		return ModelIdentity{}, fmt.Errorf("agy probe: attempt dir is required")
	}
	if err := os.MkdirAll(req.AttemptDir, 0o755); err != nil {
		return ModelIdentity{}, fmt.Errorf("agy probe: create attempt dir: %w", err)
	}

	versionStr, err := probeCLIVersionWithPrefix(ctx, a.binary, a.prefixArgs, req.AttemptDir)
	if err != nil {
		return ModelIdentity{}, fmt.Errorf("agy version probe: %w", err)
	}
	if err := checkMinVersion("agy", versionStr, minAgyVersion); err != nil {
		return ModelIdentity{}, err
	}

	modelReq := strings.TrimSpace(req.RequestedModel)
	if modelReq == "" {
		modelReq = a.requestedModel
	}

	logFilePath := filepath.Join(req.AttemptDir, "agy-cli.log")
	args := buildAgyArgs(a.prefixArgs, "plan", true, logFilePath, modelReq, AttemptBudget{}, probePromptText)
	stdoutPath := filepath.Join(req.AttemptDir, "stdout.log")
	stderrPath := filepath.Join(req.AttemptDir, "stderr.log")
	_ = os.WriteFile(filepath.Join(req.AttemptDir, "stdin.txt"), []byte(probePromptText), 0o644)

	_, runErr := RunProcessGroup(ctx, ProcessSpec{
		Name:       a.binary,
		Args:       args,
		Dir:        req.WorkDir,
		StdoutPath: stdoutPath,
		StderrPath: stderrPath,
	}, req.OnStart)

	rawLogPath := filepath.Join(req.AttemptDir, "raw.log")
	stdoutBytes, _ := os.ReadFile(stdoutPath)
	stderrBytes, _ := os.ReadFile(stderrPath)
	_ = writeCombinedLog(rawLogPath, stdoutBytes, stderrBytes)

	if runErr != nil {
		return ModelIdentity{}, fmt.Errorf("agy probe exec failed: %w", runErr)
	}

	logBytes, _ := os.ReadFile(logFilePath)
	rawModel := parseAgySelectedModel(logBytes)
	id := ModelIdentity{
		CLI:            a.Name(),
		Version:        versionStr,
		RequestedModel: modelReq,
		RawModel:       rawModel,
		ActualModel:    NormalizeModelID(rawModel),
	}
	if id.ActualModel != "" {
		id.MetadataSource = agyMetadataSource
	}
	return id, nil
}

// Run executes agy in headless stream-json mode and extracts normalized response, usage,
// conversation_id, and trusted runtime model identity from agy-cli.log.
func (a *AgyAdapter) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if req.Role != "" && req.Role != a.role {
		return RunResult{}, fmt.Errorf("%w: agy adapter configured for %q cannot run %q", ErrRoleNotSupported, a.role, req.Role)
	}
	if req.AttemptDir == "" {
		return RunResult{}, fmt.Errorf("agy run: attempt dir is required")
	}
	if err := os.MkdirAll(req.AttemptDir, 0o755); err != nil {
		return RunResult{}, fmt.Errorf("agy run: create attempt dir: %w", err)
	}

	versionStr, err := probeCLIVersionWithPrefix(ctx, a.binary, a.prefixArgs, req.AttemptDir)
	if err != nil {
		return RunResult{}, fmt.Errorf("agy version check: %w", err)
	}
	if err := checkMinVersion("agy", versionStr, minAgyVersion); err != nil {
		return RunResult{}, err
	}

	modelReq := strings.TrimSpace(req.RequestedModel)
	if modelReq == "" {
		modelReq = a.requestedModel
	}

	budget := resolveAttemptBudget(a.defaultBudget, req.Budget)
	logFilePath := filepath.Join(req.AttemptDir, "agy-cli.log")
	args := buildAgyArgs(a.prefixArgs, a.mode, a.sandbox, logFilePath, modelReq, budget, req.Prompt)
	stdoutPath := filepath.Join(req.AttemptDir, "stdout.log")
	stderrPath := filepath.Join(req.AttemptDir, "stderr.log")
	_ = os.WriteFile(filepath.Join(req.AttemptDir, "stdin.txt"), []byte(req.Prompt), 0o644)

	var onStdoutLine func([]byte)
	if req.OnEvent != nil {
		onStdoutLine = newAgyStreamHandler(req.OnEvent)
	}

	procRes, runErr := RunProcessGroup(ctx, ProcessSpec{
		Name:         a.binary,
		Args:         args,
		Dir:          req.WorkDir,
		StdoutPath:   stdoutPath,
		StderrPath:   stderrPath,
		OnStdoutLine: onStdoutLine,
		IdleTimeout:  req.IdleTimeout,
	}, req.OnStart)

	rawLogPath := filepath.Join(req.AttemptDir, "raw.log")
	stdoutBytes, _ := os.ReadFile(stdoutPath)
	stderrBytes, _ := os.ReadFile(stderrPath)
	_ = writeCombinedLog(rawLogPath, stdoutBytes, stderrBytes)

	parsed := parseAgyStreamOutput(stdoutBytes)
	logBytes, _ := os.ReadFile(logFilePath)
	rawModel := parseAgySelectedModel(logBytes)

	id := ModelIdentity{
		CLI:            a.Name(),
		Version:        versionStr,
		RequestedModel: modelReq,
		RawModel:       rawModel,
		ActualModel:    NormalizeModelID(rawModel),
	}
	if id.ActualModel != "" {
		id.MetadataSource = agyMetadataSource
	}

	outPath := req.OutputPath
	if outPath != "" && parsed.hasResult {
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err == nil {
			_ = os.WriteFile(outPath, []byte(parsed.response), 0o644)
		}
	}

	result := RunResult{
		Identity:   id,
		SessionID:  parsed.conversationID,
		OutputText: parsed.response,
		OutputPath: outPath,
		RawLogPath: rawLogPath,
		Usage: Usage{
			TokensUsed: parsed.tokensUsed,
			CostUSD:    nil, // agy CLI does not report USD cost; must remain nil/null.
		},
		ExitCode:   procRes.ExitCode,
		DurationMS: procRes.DurationMS,
	}

	if runErr != nil {
		return result, fmt.Errorf("agy exec failed: %w", runErr)
	}
	if !parsed.ok {
		return result, fmt.Errorf("agy output missing valid result event")
	}
	if parsed.status != "" && !strings.EqualFold(parsed.status, "SUCCESS") {
		if parsed.errMsg != "" {
			return result, fmt.Errorf("agy returned status %s: %s", parsed.status, parsed.errMsg)
		}
		return result, fmt.Errorf("agy returned status %s", parsed.status)
	}
	return result, nil
}

func buildAgyArgs(prefixArgs []string, mode string, sandbox bool, logFilePath, model string, budget AttemptBudget, prompt string) []string {
	args := make([]string, 0, len(prefixArgs)+12)
	args = append(args, prefixArgs...)
	args = append(args, "--mode", mode)
	if sandbox {
		args = append(args, "--sandbox")
	}
	args = append(args,
		"--output-format", "stream-json",
		"--log-file", logFilePath,
	)
	if model != "" {
		args = append(args, "--model", model)
	}
	if effort := strings.ToLower(strings.TrimSpace(budget.Effort)); effort != "" {
		args = append(args, "--effort", effort)
	}
	// Attach prompt via -p=<prompt> because agy treats -p as a string flag.
	args = append(args, "-p="+prompt)
	return args
}

func parseAgySelectedModel(logBytes []byte) string {
	matches := agySelectedModelRe.FindAllSubmatch(logBytes, -1)
	if len(matches) == 0 {
		return ""
	}
	return strings.TrimSpace(string(matches[len(matches)-1][1]))
}

type agyUsage struct {
	InputTokens     *int64 `json:"input_tokens"`
	OutputTokens    *int64 `json:"output_tokens"`
	ThinkingTokens  *int64 `json:"thinking_tokens"`
	CacheReadTokens *int64 `json:"cache_read_tokens"`
	TotalTokens     *int64 `json:"total_tokens"`
}

type agyStreamEnvelope struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	StepUpdate     *struct {
		ConversationID string    `json:"conversation_id"`
		State          string    `json:"state"`
		StepType       string    `json:"step_type"`
		TextDelta      string    `json:"text_delta"`
		ToolName       string    `json:"tool_name"`
		Usage          *agyUsage `json:"usage"`
	} `json:"step_update"`
	Result *struct {
		ConversationID string    `json:"conversation_id"`
		Status         string    `json:"status"`
		Response       *string   `json:"response"`
		Error          string    `json:"error"`
		Usage          *agyUsage `json:"usage"`
	} `json:"result"`
}

type parsedAgyOutput struct {
	ok             bool
	hasResult      bool
	conversationID string
	status         string
	response       string
	errMsg         string
	tokensUsed     *int64
}

func parseAgyStreamOutput(stdoutBytes []byte) parsedAgyOutput {
	lines := bytes.Split(bytes.ReplaceAll(stdoutBytes, []byte("\r\n"), []byte("\n")), []byte("\n"))
	var out parsedAgyOutput
	var deltaBuf strings.Builder

	for _, rawLine := range lines {
		line := bytes.TrimSpace(rawLine)
		if len(line) < 2 || line[0] != '{' || line[len(line)-1] != '}' {
			continue
		}
		var env agyStreamEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			continue
		}
		if env.ConversationID != "" && out.conversationID == "" {
			out.conversationID = strings.TrimSpace(env.ConversationID)
		}
		switch env.Event {
		case "step_update":
			if env.StepUpdate != nil {
				if env.StepUpdate.ConversationID != "" {
					out.conversationID = strings.TrimSpace(env.StepUpdate.ConversationID)
				}
				if env.StepUpdate.TextDelta != "" {
					deltaBuf.WriteString(env.StepUpdate.TextDelta)
				}
				if tok := extractAgyTokens(env.StepUpdate.Usage); tok != nil {
					out.tokensUsed = tok
				}
			}
		case "result":
			if env.Result != nil {
				out.ok = true
				if env.Result.ConversationID != "" {
					out.conversationID = strings.TrimSpace(env.Result.ConversationID)
				}
				out.status = strings.TrimSpace(env.Result.Status)
				out.errMsg = strings.TrimSpace(env.Result.Error)
				if env.Result.Response != nil {
					out.hasResult = true
					out.response = *env.Result.Response
				} else if deltaBuf.Len() > 0 {
					out.hasResult = true
					out.response = deltaBuf.String()
				}
				if tok := extractAgyTokens(env.Result.Usage); tok != nil {
					out.tokensUsed = tok
				}
			}
		}
	}
	return out
}

func extractAgyTokens(u *agyUsage) *int64 {
	if u == nil {
		return nil
	}
	if u.TotalTokens != nil && *u.TotalTokens >= 0 {
		v := *u.TotalTokens
		return &v
	}
	var sum int64
	hasAny := false
	for _, p := range []*int64{u.InputTokens, u.OutputTokens, u.CacheReadTokens} {
		if p != nil {
			sum += *p
			hasAny = true
		}
	}
	if !hasAny {
		return nil
	}
	return &sum
}

func newAgyStreamHandler(emit func(StreamEvent)) func(line []byte) {
	return func(line []byte) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) < 2 || trimmed[0] != '{' {
			return
		}
		var env agyStreamEnvelope
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return
		}
		switch env.Event {
		case "init":
			emitEvent(emit, StreamEvent{
				Type:    EventTurnStarted,
				Summary: "agy session initialized",
			})
		case "step_update":
			if env.StepUpdate == nil {
				return
			}
			su := env.StepUpdate
			if su.ToolName != "" {
				emitEvent(emit, StreamEvent{
					Type:     EventToolStart,
					ToolName: su.ToolName,
					Summary:  su.ToolName,
				})
			} else if su.StepType != "" && su.StepType != "agent_response" && su.StepType != "user_input" {
				emitEvent(emit, StreamEvent{
					Type:     EventToolStart,
					ToolName: su.StepType,
					Summary:  su.StepType,
				})
			}
			if text := strings.TrimSpace(su.TextDelta); text != "" {
				emitEvent(emit, StreamEvent{
					Type:    EventTextDelta,
					Summary: text,
				})
			}
			if tok := extractAgyTokens(su.Usage); tok != nil {
				emitEvent(emit, StreamEvent{
					Type:       EventUsageUpdate,
					TokensUsed: tok,
					Summary:    fmt.Sprintf("tokens=%d", *tok),
				})
			}
		case "result":
			if env.Result == nil {
				return
			}
			tok := extractAgyTokens(env.Result.Usage)
			summary := env.Result.Status
			if env.Result.Error != "" {
				summary = env.Result.Error
			} else if env.Result.Response != nil && strings.TrimSpace(*env.Result.Response) != "" {
				summary = *env.Result.Response
			}
			emitEvent(emit, StreamEvent{
				Type:       EventResult,
				TokensUsed: tok,
				Summary:    summary,
			})
		}
	}
}
