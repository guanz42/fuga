package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"fuga/internal/config"
)

var minClaudeVersion = semver{major: 2, minor: 1, patch: 332}

const (
	claudeMetadataSource      = "claude_json_modelUsage"
	defaultClaudeDisallowed   = "Edit,Write,Bash"
)

var requiredClaudeDisallowedTools = []string{"Edit", "Write", "Bash"}

// ClaudeReadOnlyAdapter adapts Claude Code strictly for read-only Review (and Probe) roles.
// Writable Dev role is rejected prior to execution.
type ClaudeReadOnlyAdapter struct {
	binary          string
	disallowedTools string
	requestedModel  string
	defaultBudget   AttemptBudget
}

func init() {
	RegisterAdapter(AdapterSpec{
		Name:         "claude",
		Capabilities: config.MustLookupAgentSpec("claude").Capabilities,
		Factory: func(role Role, cfg config.ProviderConfig) (Provider, error) {
			return NewClaudeReadOnlyAdapter(role, cfg)
		},
		Discussion: runClaudeDiscussion,
	})
}

// NewClaudeReadOnlyAdapter validates read-only role admission and disallowedTools boundaries.
func NewClaudeReadOnlyAdapter(role Role, cfg config.ProviderConfig) (*ClaudeReadOnlyAdapter, error) {
	bin, _ := resolveProviderCommand("claude", cfg.Command)
	return newClaudeReadOnlyAdapterWithBinary(bin, role, cfg)
}

func newClaudeReadOnlyAdapterWithBinary(binary string, role Role, cfg config.ProviderConfig) (*ClaudeReadOnlyAdapter, error) {
	if role != RoleReview {
		return nil, fmt.Errorf("%w: claude adapter only supports read-only review role, got %q", ErrRoleNotSupported, role)
	}
	disallowed := strings.TrimSpace(cfg.DisallowedTools)
	if disallowed == "" {
		disallowed = defaultClaudeDisallowed
	}
	if err := validateClaudeDisallowedTools(disallowed); err != nil {
		return nil, err
	}

	return &ClaudeReadOnlyAdapter{
		binary:          binary,
		disallowedTools: disallowed,
		requestedModel:  strings.TrimSpace(cfg.Model),
		defaultBudget: AttemptBudget{
			MaxBudgetUSD: cfg.MaxBudgetUSD,
			Effort:       strings.ToLower(strings.TrimSpace(cfg.Effort)),
		},
	}, nil
}

func validateClaudeDisallowedTools(raw string) error {
	tokens := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
	present := make(map[string]bool, len(tokens))
	for _, t := range tokens {
		if t != "" {
			present[t] = true
		}
	}
	var missing []string
	for _, req := range requiredClaudeDisallowedTools {
		if !present[req] {
			missing = append(missing, req)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: claude disallowed_tools %q is missing required tools: %s", ErrUnsafePermissions, raw, strings.Join(missing, ", "))
	}
	return nil
}

func (c *ClaudeReadOnlyAdapter) Name() string { return "claude" }

func (c *ClaudeReadOnlyAdapter) Capabilities() RoleCapabilities {
	return config.MustLookupAgentSpec("claude").Capabilities
}

// Probe validates CLI version and runs a read-only JSON-output invocation to obtain trusted modelUsage metadata.
func (c *ClaudeReadOnlyAdapter) Probe(ctx context.Context, req ProbeRequest) (ModelIdentity, error) {
	if req.AttemptDir == "" {
		return ModelIdentity{}, fmt.Errorf("claude probe: attempt dir is required")
	}
	if err := os.MkdirAll(req.AttemptDir, 0o755); err != nil {
		return ModelIdentity{}, fmt.Errorf("claude probe: create attempt dir: %w", err)
	}

	versionStr, err := probeCLIVersion(ctx, c.binary, req.AttemptDir)
	if err != nil {
		return ModelIdentity{}, fmt.Errorf("claude version probe: %w", err)
	}
	if err := checkMinVersion("claude", versionStr, minClaudeVersion); err != nil {
		return ModelIdentity{}, err
	}

	modelReq := strings.TrimSpace(req.RequestedModel)
	if modelReq == "" {
		modelReq = c.requestedModel
	}

	args := buildClaudeArgs(c.disallowedTools, modelReq, "", AttemptBudget{})
	stdoutPath := filepath.Join(req.AttemptDir, "stdout.log")
	stderrPath := filepath.Join(req.AttemptDir, "stderr.log")

	_, runErr := RunProcessGroup(ctx, ProcessSpec{
		Name:       c.binary,
		Args:       args,
		Dir:        req.WorkDir,
		StdinBytes: []byte(probePromptText),
		StdinPath:  filepath.Join(req.AttemptDir, "stdin.txt"),
		StdoutPath: stdoutPath,
		StderrPath: stderrPath,
	}, req.OnStart)

	rawLogPath := filepath.Join(req.AttemptDir, "raw.log")
	stdoutBytes, _ := os.ReadFile(stdoutPath)
	stderrBytes, _ := os.ReadFile(stderrPath)
	_ = writeCombinedLog(rawLogPath, stdoutBytes, stderrBytes)

	if runErr != nil {
		return ModelIdentity{}, fmt.Errorf("claude probe exec failed: %w", runErr)
	}

	parsed := parseClaudeEnvelope(stdoutBytes)
	id := ModelIdentity{
		CLI:            c.Name(),
		Version:        versionStr,
		RequestedModel: modelReq,
		RawModel:       parsed.rawModel,
		ActualModel:    parsed.actualModel,
	}
	if id.ActualModel != "" {
		id.MetadataSource = claudeMetadataSource
	}
	return id, nil
}

// Run executes Claude Code in read-only print JSON mode and extracts the structured envelope,
// trusted modelUsage identity, session_id, and nullable usage/cost.
func (c *ClaudeReadOnlyAdapter) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if req.Role != "" && req.Role != RoleReview {
		return RunResult{}, fmt.Errorf("%w: claude adapter cannot run role %q", ErrRoleNotSupported, req.Role)
	}
	if req.AttemptDir == "" {
		return RunResult{}, fmt.Errorf("claude run: attempt dir is required")
	}
	if err := os.MkdirAll(req.AttemptDir, 0o755); err != nil {
		return RunResult{}, fmt.Errorf("claude run: create attempt dir: %w", err)
	}

	versionStr, err := probeCLIVersion(ctx, c.binary, req.AttemptDir)
	if err != nil {
		return RunResult{}, fmt.Errorf("claude version check: %w", err)
	}
	if err := checkMinVersion("claude", versionStr, minClaudeVersion); err != nil {
		return RunResult{}, err
	}

	modelReq := strings.TrimSpace(req.RequestedModel)
	if modelReq == "" {
		modelReq = c.requestedModel
	}

	budget := resolveAttemptBudget(c.defaultBudget, req.Budget)
	args := buildClaudeArgs(c.disallowedTools, modelReq, req.OutputSchemaJSON, budget)
	stdoutPath := filepath.Join(req.AttemptDir, "stdout.log")
	stderrPath := filepath.Join(req.AttemptDir, "stderr.log")

	var onStdoutLine func([]byte)
	if req.OnEvent != nil {
		onStdoutLine = newClaudeStreamHandler(req.OnEvent)
	}

	procRes, runErr := RunProcessGroup(ctx, ProcessSpec{
		Name:         c.binary,
		Args:         args,
		Dir:          req.WorkDir,
		StdinBytes:   []byte(req.Prompt),
		StdinPath:    filepath.Join(req.AttemptDir, "stdin.txt"),
		StdoutPath:   stdoutPath,
		StderrPath:   stderrPath,
		OnStdoutLine: onStdoutLine,
		IdleTimeout:  req.IdleTimeout,
	}, req.OnStart)

	rawLogPath := filepath.Join(req.AttemptDir, "raw.log")
	stdoutBytes, _ := os.ReadFile(stdoutPath)
	stderrBytes, _ := os.ReadFile(stderrPath)
	_ = writeCombinedLog(rawLogPath, stdoutBytes, stderrBytes)

	parsed := parseClaudeEnvelope(stdoutBytes)
	id := ModelIdentity{
		CLI:            c.Name(),
		Version:        versionStr,
		RequestedModel: modelReq,
		RawModel:       parsed.rawModel,
		ActualModel:    parsed.actualModel,
	}
	if id.ActualModel != "" {
		id.MetadataSource = claudeMetadataSource
	}

	outPath := req.OutputPath
	if outPath != "" && parsed.hasResult {
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err == nil {
			_ = os.WriteFile(outPath, []byte(parsed.resultText), 0o644)
		}
	}

	result := RunResult{
		Identity:   id,
		SessionID:  parsed.sessionID,
		OutputText: parsed.resultText,
		OutputPath: outPath,
		RawLogPath: rawLogPath,
		Usage: Usage{
			TokensUsed: parsed.tokensUsed,
			CostUSD:    parsed.costUSD,
		},
		ExitCode:   procRes.ExitCode,
		DurationMS: procRes.DurationMS,
	}

	if runErr != nil {
		return result, fmt.Errorf("claude exec failed: %w", runErr)
	}
	if !parsed.ok {
		return result, fmt.Errorf("claude output missing valid JSON envelope")
	}
	return result, nil
}

func buildClaudeArgs(disallowedTools, model, schemaJSON string, budget AttemptBudget) []string {
	args := []string{
		"-p",
		"--no-session-persistence",
		"--disallowedTools", disallowedTools,
		"--output-format", "stream-json",
		"--verbose",
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if schema := strings.TrimSpace(schemaJSON); schema != "" {
		args = append(args, "--json-schema", schema)
	}
	if budget.MaxBudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(budget.MaxBudgetUSD, 'f', -1, 64))
	}
	if effort := strings.ToLower(strings.TrimSpace(budget.Effort)); effort != "" {
		args = append(args, "--effort", effort)
	}
	return args
}

func resolveAttemptBudget(base, override AttemptBudget) AttemptBudget {
	out := base
	if override.MaxBudgetUSD > 0 {
		out.MaxBudgetUSD = override.MaxBudgetUSD
	}
	if eff := strings.ToLower(strings.TrimSpace(override.Effort)); eff != "" {
		out.Effort = eff
	}
	return out
}

type claudeEnvelope struct {
	Type             string                     `json:"type"`
	Result           *string                    `json:"result"`
	StructuredOutput json.RawMessage            `json:"structured_output"`
	SessionID        string                     `json:"session_id"`
	TotalCostUSD     *float64                   `json:"total_cost_usd"`
	Usage            *claudeUsage               `json:"usage"`
	ModelUsage       map[string]json.RawMessage `json:"modelUsage"`
}

type claudeUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
}

type parsedClaudeOutput struct {
	ok          bool
	hasResult   bool
	resultText  string
	sessionID   string
	rawModel    string
	actualModel string
	tokensUsed  *int64
	costUSD     *float64
}

// parseClaudeEnvelope scans stdout from the last line backwards for the final JSON envelope.
// Model identity is trusted ONLY when modelUsage resolves to exactly one unique normalized model;
// missing, empty, or multi-model modelUsage maps leave actualModel empty (unknown).
func parseClaudeEnvelope(stdoutBytes []byte) parsedClaudeOutput {
	lines := bytes.Split(bytes.ReplaceAll(stdoutBytes, []byte("\r\n"), []byte("\n")), []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) < 2 || line[0] != '{' || line[len(line)-1] != '}' {
			continue
		}
		var env claudeEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			continue
		}
		if env.Type != "result" && env.Result == nil && len(env.ModelUsage) == 0 {
			continue
		}
		out := parsedClaudeOutput{
			ok:        true,
			sessionID: strings.TrimSpace(env.SessionID),
			costUSD:   env.TotalCostUSD,
		}
		if structured := bytes.TrimSpace(env.StructuredOutput); len(structured) > 0 && string(structured) != "null" {
			out.hasResult = true
			out.resultText = string(structured)
		} else if env.Result != nil {
			out.hasResult = true
			out.resultText = *env.Result
		}
		if env.Usage != nil {
			out.tokensUsed = sumClaudeTokens(env.Usage)
		}
		out.rawModel, out.actualModel = resolveUniqueClaudeModel(env.ModelUsage)
		return out
	}
	return parseClaudePartialStream(lines)
}

// parseClaudePartialStream recovers observed session_id and deduplicated token usage from
// stream-json assistant frames when a Claude invocation is interrupted (e.g. timeout) before
// emitting the final result envelope. Model identity and cost remain empty/nil because neither
// modelUsage nor total_cost_usd was emitted.
func parseClaudePartialStream(lines [][]byte) parsedClaudeOutput {
	type partialFrame struct {
		Type      string `json:"type"`
		SessionID string `json:"session_id"`
		Message   *struct {
			ID    string       `json:"id"`
			Usage *claudeUsage `json:"usage"`
		} `json:"message"`
	}

	var out parsedClaudeOutput
	byMsgID := make(map[string]*claudeUsage)
	var msgOrder []string
	var anonUsages []*claudeUsage

	for _, rawLine := range lines {
		line := bytes.TrimSpace(rawLine)
		if len(line) < 2 || line[0] != '{' || line[len(line)-1] != '}' {
			continue
		}
		var frame partialFrame
		if err := json.Unmarshal(line, &frame); err != nil {
			continue
		}
		if out.sessionID == "" && strings.TrimSpace(frame.SessionID) != "" {
			out.sessionID = strings.TrimSpace(frame.SessionID)
		}
		if frame.Type != "assistant" || frame.Message == nil || frame.Message.Usage == nil {
			continue
		}
		if id := strings.TrimSpace(frame.Message.ID); id != "" {
			if _, seen := byMsgID[id]; !seen {
				msgOrder = append(msgOrder, id)
			}
			byMsgID[id] = frame.Message.Usage
		} else {
			anonUsages = append(anonUsages, frame.Message.Usage)
		}
	}

	var total int64
	hasTokens := false
	for _, id := range msgOrder {
		if tok := sumClaudeTokens(byMsgID[id]); tok != nil {
			total += *tok
			hasTokens = true
		}
	}
	for _, u := range anonUsages {
		if tok := sumClaudeTokens(u); tok != nil {
			total += *tok
			hasTokens = true
		}
	}
	if hasTokens {
		out.tokensUsed = &total
	}
	return out
}

func sumClaudeTokens(u *claudeUsage) *int64 {
	var total int64
	hasAny := false
	for _, ptr := range []*int64{
		u.InputTokens,
		u.OutputTokens,
		u.CacheCreationInputTokens,
		u.CacheReadInputTokens,
	} {
		if ptr != nil {
			total += *ptr
			hasAny = true
		}
	}
	if !hasAny {
		return nil
	}
	return &total
}

func resolveUniqueClaudeModel(modelUsage map[string]json.RawMessage) (rawModel, actualModel string) {
	if len(modelUsage) == 0 {
		return "", ""
	}
	keys := make([]string, 0, len(modelUsage))
	for k := range modelUsage {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var uniqueNorm string
	var chosenRaw string
	for _, k := range keys {
		norm := NormalizeModelID(k)
		if norm == "" {
			return "", ""
		}
		if uniqueNorm == "" {
			uniqueNorm = norm
			chosenRaw = strings.TrimSpace(k)
			continue
		}
		if norm != uniqueNorm {
			// Multiple distinct models present; cannot attribute unambiguously -> unknown.
			return "", ""
		}
	}
	return chosenRaw, uniqueNorm
}

type claudeStreamMessage struct {
	Type         string                     `json:"type"`
	Subtype      string                     `json:"subtype"`
	Model        string                     `json:"model"`
	Result       *string                    `json:"result"`
	TotalCostUSD *float64                   `json:"total_cost_usd"`
	Usage        *claudeUsage               `json:"usage"`
	ModelUsage   map[string]json.RawMessage `json:"modelUsage"`
	Message      *struct {
		Model   string `json:"model"`
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
	} `json:"message"`
}

func newClaudeStreamHandler(emit func(StreamEvent)) func(line []byte) {
	return func(line []byte) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) < 2 || trimmed[0] != '{' {
			return
		}
		var msg claudeStreamMessage
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			return
		}
		switch msg.Type {
		case "system":
			if msg.Subtype == "init" {
				emitEvent(emit, StreamEvent{
					Type:     EventTurnStarted,
					RawModel: strings.TrimSpace(msg.Model),
					Summary:  "claude session initialized",
				})
			}
		case "assistant":
			if msg.Message == nil {
				return
			}
			for _, block := range msg.Message.Content {
				switch block.Type {
				case "tool_use":
					emitEvent(emit, StreamEvent{
						Type:     EventToolStart,
						ToolName: strings.TrimSpace(block.Name),
						Summary:  compactToolInputSummary(block.Name, block.Input),
					})
				case "text":
					if text := strings.TrimSpace(block.Text); text != "" {
						emitEvent(emit, StreamEvent{
							Type:    EventTextDelta,
							Summary: text,
						})
					}
				}
			}
		case "result":
			rawModel, _ := resolveUniqueClaudeModel(msg.ModelUsage)
			var tokens *int64
			if msg.Usage != nil {
				tokens = sumClaudeTokens(msg.Usage)
			}
			summary := "completed"
			if msg.Result != nil && strings.TrimSpace(*msg.Result) != "" {
				summary = *msg.Result
			}
			emitEvent(emit, StreamEvent{
				Type:       EventResult,
				RawModel:   rawModel,
				TokensUsed: tokens,
				CostUSD:    msg.TotalCostUSD,
				Summary:    summary,
			})
		}
	}
}

func compactToolInputSummary(toolName string, raw json.RawMessage) string {
	if len(raw) == 0 {
		return toolName
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return toolName
	}
	for _, key := range []string{"file_path", "path", "pattern", "command", "query", "url"} {
		if v, ok := fields[key]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return toolName + ": " + s
			}
		}
	}
	return toolName
}
