package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"fuga/internal/config"
)

var minDshVersion = semver{major: 0, minor: 2, patch: 2}

const (
	dshMetadataSource = "dsh_session_projcache"
	dshMacAppBinary   = "/Applications/DeepSeek Harness.app/Contents/Resources/runtime/cli/bin/dsh"
)

// DshAdapter adapts DeepSeek Harness (`dsh`) via its `--profile headless --json` NDJSON runner
// and reads authoritative runtime model metadata from `$DSH_HOME/storages/session_projcache/sessions/<id>.json`.
type DshAdapter struct {
	binary         string
	prefixArgs     []string
	dshHome        string
	role           Role
	permissionMode string
	upstream       string
	requestedModel string
	defaultBudget  AttemptBudget
}

func init() {
	RegisterAdapter(AdapterSpec{
		Name:         "dsh",
		Capabilities: config.MustLookupAgentSpec("dsh").Capabilities,
		Factory: func(role Role, cfg config.ProviderConfig) (Provider, error) {
			return NewDshAdapter(role, cfg)
		},
	})
}

// NewDshAdapter validates role permissions and builds a DshAdapter.
func NewDshAdapter(role Role, cfg config.ProviderConfig) (*DshAdapter, error) {
	bin, prefix := resolveDshCommand(cfg.Command)
	return newDshAdapterWithCommand(bin, prefix, resolveDshHome(), role, cfg)
}

func resolveDshCommand(cmd []string) (string, []string) {
	if len(cmd) > 0 && strings.TrimSpace(cmd[0]) != "" {
		return resolveProviderCommand("dsh", cmd)
	}
	if found, err := exec.LookPath("dsh"); err == nil && found != "" {
		return found, nil
	}
	if info, err := os.Stat(dshMacAppBinary); err == nil && !info.IsDir() {
		return dshMacAppBinary, nil
	}
	return "dsh", nil
}

func resolveDshHome() string {
	if env := strings.TrimSpace(os.Getenv("DSH_HOME")); env != "" {
		return env
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".dsh")
	}
	return ""
}

func newDshAdapterWithCommand(binary string, prefixArgs []string, dshHome string, role Role, cfg config.ProviderConfig) (*DshAdapter, error) {
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(cfg.Sandbox))
	}

	switch role {
	case RoleDev:
		if mode == "" {
			mode = "workspace-write"
		}
		if mode != "workspace-write" {
			return nil, fmt.Errorf("%w: dsh dev role requires permission mode \"workspace-write\", got %q", ErrUnsafePermissions, mode)
		}
	case RoleReview:
		if mode == "" {
			mode = "read-only"
		}
		if mode != "read-only" {
			return nil, fmt.Errorf("%w: dsh review role requires permission mode \"read-only\", got %q", ErrUnsafePermissions, mode)
		}
	default:
		return nil, fmt.Errorf("%w: invalid role %q", ErrRoleNotSupported, role)
	}

	return &DshAdapter{
		binary:         binary,
		prefixArgs:     prefixArgs,
		dshHome:        dshHome,
		role:           role,
		permissionMode: mode,
		upstream:       strings.TrimSpace(cfg.Provider),
		requestedModel: strings.TrimSpace(cfg.Model),
		defaultBudget: AttemptBudget{
			MaxBudgetUSD: cfg.MaxBudgetUSD,
			Effort:       strings.ToLower(strings.TrimSpace(cfg.Effort)),
		},
	}, nil
}

func (d *DshAdapter) Name() string { return "dsh" }

func (d *DshAdapter) Capabilities() RoleCapabilities {
	return config.MustLookupAgentSpec("dsh").Capabilities
}

// Probe validates CLI version and runs a read-only headless invocation, then resolves the
// authoritative runtime model identity from dsh's session_projcache record.
func (d *DshAdapter) Probe(ctx context.Context, req ProbeRequest) (ModelIdentity, error) {
	if req.AttemptDir == "" {
		return ModelIdentity{}, fmt.Errorf("dsh probe: attempt dir is required")
	}
	if err := os.MkdirAll(req.AttemptDir, 0o755); err != nil {
		return ModelIdentity{}, fmt.Errorf("dsh probe: create attempt dir: %w", err)
	}

	versionStr, err := probeCLIVersionWithPrefix(ctx, d.binary, d.prefixArgs, req.AttemptDir)
	if err != nil {
		return ModelIdentity{}, fmt.Errorf("dsh version probe: %w", err)
	}
	if err := checkMinVersion("dsh", versionStr, minDshVersion); err != nil {
		return ModelIdentity{}, err
	}

	modelReq := strings.TrimSpace(req.RequestedModel)
	if modelReq == "" {
		modelReq = d.requestedModel
	}

	patchPath, err := writeDshModelPatch(req.AttemptDir, d.upstream, modelReq)
	if err != nil {
		return ModelIdentity{}, fmt.Errorf("dsh probe write patch: %w", err)
	}

	args := buildDshHeadlessArgs(d.prefixArgs, patchPath, "read-only")
	stdoutPath := filepath.Join(req.AttemptDir, "stdout.log")
	stderrPath := filepath.Join(req.AttemptDir, "stderr.log")

	_, runErr := RunProcessGroup(ctx, ProcessSpec{
		Name:       d.binary,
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
		return ModelIdentity{}, fmt.Errorf("dsh probe exec failed: %w", runErr)
	}

	parsed := parseDshStreamOutput(stdoutBytes)
	rawModel := readDshSessionModel(d.dshHome, parsed.sessionID)
	id := ModelIdentity{
		CLI:            d.Name(),
		Version:        versionStr,
		RequestedModel: modelReq,
		RawModel:       rawModel,
		ActualModel:    NormalizeModelID(rawModel),
	}
	if id.ActualModel != "" {
		id.MetadataSource = dshMetadataSource
	}
	return id, nil
}

// Run executes dsh in headless JSON streaming mode and resolves runtime model identity from
// dsh's session_projcache file for the exact sessionId emitted in stdout.
func (d *DshAdapter) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if req.Role != "" && req.Role != d.role {
		return RunResult{}, fmt.Errorf("%w: dsh adapter configured for %q cannot run %q", ErrRoleNotSupported, d.role, req.Role)
	}
	if req.AttemptDir == "" {
		return RunResult{}, fmt.Errorf("dsh run: attempt dir is required")
	}
	if err := os.MkdirAll(req.AttemptDir, 0o755); err != nil {
		return RunResult{}, fmt.Errorf("dsh run: create attempt dir: %w", err)
	}

	versionStr, err := probeCLIVersionWithPrefix(ctx, d.binary, d.prefixArgs, req.AttemptDir)
	if err != nil {
		return RunResult{}, fmt.Errorf("dsh version check: %w", err)
	}
	if err := checkMinVersion("dsh", versionStr, minDshVersion); err != nil {
		return RunResult{}, err
	}

	modelReq := strings.TrimSpace(req.RequestedModel)
	if modelReq == "" {
		modelReq = d.requestedModel
	}

	patchPath, err := writeDshModelPatch(req.AttemptDir, d.upstream, modelReq)
	if err != nil {
		return RunResult{}, fmt.Errorf("dsh run write patch: %w", err)
	}

	args := buildDshHeadlessArgs(d.prefixArgs, patchPath, d.permissionMode)
	stdoutPath := filepath.Join(req.AttemptDir, "stdout.log")
	stderrPath := filepath.Join(req.AttemptDir, "stderr.log")

	var onStdoutLine func([]byte)
	if req.OnEvent != nil {
		onStdoutLine = newDshStreamHandler(req.OnEvent)
	}

	procRes, runErr := RunProcessGroup(ctx, ProcessSpec{
		Name:         d.binary,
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

	parsed := parseDshStreamOutput(stdoutBytes)
	rawModel := readDshSessionModel(d.dshHome, parsed.sessionID)
	id := ModelIdentity{
		CLI:            d.Name(),
		Version:        versionStr,
		RequestedModel: modelReq,
		RawModel:       rawModel,
		ActualModel:    NormalizeModelID(rawModel),
	}
	if id.ActualModel != "" {
		id.MetadataSource = dshMetadataSource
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
			CostUSD:    nil, // dsh does not report USD cost; must remain nil/null.
		},
		ExitCode:   procRes.ExitCode,
		DurationMS: procRes.DurationMS,
	}

	if runErr != nil {
		return result, fmt.Errorf("dsh exec failed: %w", runErr)
	}
	if !parsed.ok {
		return result, fmt.Errorf("dsh output missing valid final event")
	}
	if parsed.reasonKind != "" && parsed.reasonKind != "completed" {
		return result, fmt.Errorf("dsh finished with non-completed reason %q", parsed.reasonKind)
	}
	return result, nil
}

func buildDshHeadlessArgs(prefixArgs []string, patchPath, permissionMode string) []string {
	args := make([]string, 0, len(prefixArgs)+10)
	args = append(args, prefixArgs...)
	args = append(args, "--profile", "headless")
	if patchPath != "" {
		args = append(args, "--patch", patchPath)
	}
	args = append(args,
		"--json",
		"--permission-mode", permissionMode,
		"--approval-policy", "never",
		"-",
	)
	return args
}

func writeDshModelPatch(attemptDir, upstream, model string) (string, error) {
	upstream = strings.TrimSpace(upstream)
	model = strings.TrimSpace(model)
	if upstream == "" && model == "" {
		return "", nil
	}
	var sb strings.Builder
	sb.WriteString("- id: agent-default-model\n  config:\n")
	if upstream != "" {
		sb.WriteString("    provider: " + strconv.Quote(upstream) + "\n")
	}
	if model != "" {
		sb.WriteString("    model: " + strconv.Quote(model) + "\n")
	}
	patchPath := filepath.Join(attemptDir, "dsh-model.patch.yml")
	if err := os.WriteFile(patchPath, []byte(sb.String()), 0o644); err != nil {
		return "", err
	}
	return patchPath, nil
}

type dshProjCacheFile struct {
	Record struct {
		Rows struct {
			ModelSelection struct {
				Val struct {
					LastUsed struct {
						Provider string `json:"provider"`
						Model    string `json:"model"`
					} `json:"lastUsed"`
				} `json:"val"`
			} `json:"modelSelection"`
		} `json:"rows"`
	} `json:"record"`
}

func readDshSessionModel(dshHome, sessionID string) string {
	dshHome = strings.TrimSpace(dshHome)
	sessionID = strings.TrimSpace(sessionID)
	if dshHome == "" || sessionID == "" || strings.ContainsAny(sessionID, `/\`) || strings.Contains(sessionID, "..") {
		return ""
	}
	path := filepath.Join(dshHome, "storages", "session_projcache", "sessions", sessionID+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var doc dshProjCacheFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ""
	}
	return strings.TrimSpace(doc.Record.Rows.ModelSelection.Val.LastUsed.Model)
}

type dshUsage struct {
	InputTokens  *int64 `json:"inputTokens"`
	OutputTokens *int64 `json:"outputTokens"`
	TotalTokens  *int64 `json:"totalTokens"`
}

type dshEvent struct {
	Type      string    `json:"type"`
	SessionID string    `json:"sessionId"`
	Phase     string    `json:"phase"`
	Text      *string   `json:"text"`
	ToolName  string    `json:"toolName"`
	Name      string    `json:"name"`
	Usage     *dshUsage `json:"usage"`
	Reason    *struct {
		Kind string `json:"kind"`
	} `json:"reason"`
}

type parsedDshOutput struct {
	ok         bool
	hasResult  bool
	sessionID  string
	resultText string
	reasonKind string
	tokensUsed *int64
}

func parseDshStreamOutput(stdoutBytes []byte) parsedDshOutput {
	lines := bytes.Split(bytes.ReplaceAll(stdoutBytes, []byte("\r\n"), []byte("\n")), []byte("\n"))
	var out parsedDshOutput
	var totalTokens int64
	hasTokens := false
	var textBuf strings.Builder

	for _, rawLine := range lines {
		line := bytes.TrimSpace(rawLine)
		if len(line) < 2 || line[0] != '{' || line[len(line)-1] != '}' {
			continue
		}
		var ev dshEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if ev.SessionID != "" {
			out.sessionID = strings.TrimSpace(ev.SessionID)
		}
		switch ev.Type {
		case "text":
			if ev.Text != nil {
				textBuf.WriteString(*ev.Text)
			}
		case "status":
			if ev.Phase == "step_end" && ev.Usage != nil {
				if tok := extractDshTokens(ev.Usage); tok != nil {
					totalTokens += *tok
					hasTokens = true
				}
			}
		case "final":
			out.ok = true
			if ev.Reason != nil {
				out.reasonKind = strings.TrimSpace(ev.Reason.Kind)
			}
			if ev.Text != nil {
				out.hasResult = true
				out.resultText = *ev.Text
			} else if textBuf.Len() > 0 {
				out.hasResult = true
				out.resultText = textBuf.String()
			}
		}
	}

	if hasTokens {
		out.tokensUsed = &totalTokens
	}
	return out
}

func extractDshTokens(u *dshUsage) *int64 {
	if u == nil {
		return nil
	}
	if u.TotalTokens != nil && *u.TotalTokens >= 0 {
		v := *u.TotalTokens
		return &v
	}
	var sum int64
	hasAny := false
	for _, p := range []*int64{u.InputTokens, u.OutputTokens} {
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

func newDshStreamHandler(emit func(StreamEvent)) func(line []byte) {
	return func(line []byte) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) < 2 || trimmed[0] != '{' {
			return
		}
		var ev dshEvent
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			return
		}
		switch ev.Type {
		case "session":
			emitEvent(emit, StreamEvent{
				Type:    EventTurnStarted,
				Summary: "dsh session initialized",
			})
		case "tool_call":
			name := firstNonEmptyStr(ev.ToolName, ev.Name, "tool")
			emitEvent(emit, StreamEvent{
				Type:     EventToolStart,
				ToolName: name,
				Summary:  name,
			})
		case "tool_result":
			name := firstNonEmptyStr(ev.ToolName, ev.Name, "tool")
			emitEvent(emit, StreamEvent{
				Type:     EventToolEnd,
				ToolName: name,
				Summary:  name,
			})
		case "text":
			if ev.Text != nil && strings.TrimSpace(*ev.Text) != "" {
				emitEvent(emit, StreamEvent{
					Type:    EventTextDelta,
					Summary: *ev.Text,
				})
			}
		case "status":
			if ev.Phase == "step_end" && ev.Usage != nil {
				if tok := extractDshTokens(ev.Usage); tok != nil {
					emitEvent(emit, StreamEvent{
						Type:       EventUsageUpdate,
						TokensUsed: tok,
						Summary:    fmt.Sprintf("tokens=%d", *tok),
					})
				}
			}
		case "final":
			summary := "completed"
			if ev.Text != nil && strings.TrimSpace(*ev.Text) != "" {
				summary = *ev.Text
			}
			emitEvent(emit, StreamEvent{
				Type:    EventResult,
				Summary: summary,
			})
		}
	}
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
