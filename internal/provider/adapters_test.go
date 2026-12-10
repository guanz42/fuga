package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fuga/internal/config"
)

func TestNormalizeModelIDHandlesEffortParenthesesAndColonSuffixes(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"Gemini 4 Neon (High)", "gemini-4-neon"},
		{"agy-cli/gemini-4-neon", "gemini-4-neon"},
		{"magpie/workbuddy/deepseek-v4.1-flash:high", "deepseek-v4.1-flash"},
		{"deepseek-v4.1-flash[1m]:medium", "deepseek-v4.1-flash"},
		{"anthropic/claude-sonnet-4-5:xhigh", "claude-sonnet-4-5"},
		{"OpenAI/GPT-6.2-Sol (Low)", "gpt-6.2-sol"},
	}
	for _, tc := range cases {
		if got := NormalizeModelID(tc.raw); got != tc.want {
			t.Errorf("NormalizeModelID(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// agy label and dsh/pi gateway model ID for the same underlying model must collide.
	if err := AssertHeterogeneous("Gemini 4 Neon (High)", "agy-cli/gemini-4-neon"); !errors.Is(err, ErrSameModelIdentity) {
		t.Fatalf("expected same-model rejection between agy label and agy-cli/ id, got %v", err)
	}
	// Pre-release semver (dsh 0.2.2-rc.5) must satisfy baseline 0.2.2.
	if err := checkMinVersion("dsh", "0.2.2-rc.5", minDshVersion); err != nil {
		t.Fatalf("checkMinVersion(0.2.2-rc.5) failed: %v", err)
	}
}

func TestFileLineTailerHandlesLongLinesAndTrailingFlush(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "out.log")
	longPayload := strings.Repeat("x", 128*1024) // > 64KiB bufio.Scanner default limit

	var mu sync.Mutex
	var got []string
	_, err := RunProcessGroup(context.Background(), ProcessSpec{
		Name:       "/bin/sh",
		Args:       []string{"-c", "printf '%s\\n' \"$LONG_LINE\"; printf 'trailing-no-newline'"},
		Env:        append(os.Environ(), "LONG_LINE="+longPayload),
		StdoutPath: logPath,
		StderrPath: filepath.Join(tmp, "err.log"),
		OnStdoutLine: func(line []byte) {
			mu.Lock()
			got = append(got, string(line))
			mu.Unlock()
		},
	}, nil)
	if err != nil {
		t.Fatalf("RunProcessGroup: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("expected 2 tailed lines, got %d", len(got))
	}
	if len(got[0]) != len(longPayload) {
		t.Fatalf("first line len = %d, want %d", len(got[0]), len(longPayload))
	}
	if got[1] != "trailing-no-newline" {
		t.Fatalf("second line = %q, want trailing-no-newline", got[1])
	}
}

func TestClaudeStreamJSONStreamingEventsAndTimeoutRetention(t *testing.T) {
	args := buildClaudeArgs("Edit,Write,Bash", "sonnet", "", AttemptBudget{Effort: "medium"})
	if !slices.Contains(args, "stream-json") || !slices.Contains(args, "--verbose") {
		t.Fatalf("claude args must use --output-format stream-json --verbose, got %v", args)
	}

	tmp := t.TempDir()
	fakeClaude := writeFakeExecutable(t, tmp, "fake-claude-stream", `
if [ "$1" = "--version" ]; then
  echo "2.1.337 (Claude Code)"
  exit 0
fi
cat >/dev/null
echo '{"type":"system","subtype":"init","model":"workbuddy/deepseek-v4.1-flash[1m]","session_id":"sess-stream-1"}'
echo '{"type":"assistant","message":{"model":"workbuddy/deepseek-v4.1-flash","content":[{"type":"tool_use","name":"Read","input":{"file_path":"internal/provider/claude.go"}},{"type":"text","text":"inspecting claude adapter"}]}}'
echo '{"type":"result","subtype":"success","result":"{\"verdict\":\"PASS\"}","session_id":"sess-stream-1","total_cost_usd":0.12,"usage":{"input_tokens":200,"output_tokens":30},"modelUsage":{"workbuddy/deepseek-v4.1-flash[1m]":{}}}'
`)

	adapter, err := newClaudeReadOnlyAdapterWithBinary(fakeClaude, RoleReview, config.ProviderConfig{CLI: "claude"})
	if err != nil {
		t.Fatalf("newClaudeReadOnlyAdapterWithBinary: %v", err)
	}

	var mu sync.Mutex
	var events []StreamEvent
	res, err := adapter.Run(context.Background(), RunRequest{
		Role:       RoleReview,
		WorkDir:    tmp,
		AttemptDir: filepath.Join(tmp, "att-1"),
		OutputPath: filepath.Join(tmp, "att-1", "out.json"),
		Prompt:     "review",
		OnEvent: func(ev StreamEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.OutputText != `{"verdict":"PASS"}` || res.Identity.ActualModel != "deepseek-v4.1-flash" {
		t.Fatalf("unexpected result: %+v", res)
	}

	mu.Lock()
	var types []EventType
	for _, ev := range events {
		types = append(types, ev.Type)
	}
	mu.Unlock()
	for _, want := range []EventType{EventTurnStarted, EventToolStart, EventTextDelta, EventResult} {
		if !slices.Contains(types, want) {
			t.Fatalf("stream events missing %s; got %v", want, types)
		}
	}

	// Verify mid-run cancellation/interruption retains already-streamed events and stdout.log lines
	// without relying on a racy wall-clock sleep vs subprocess startup race.
	slowClaude := writeFakeExecutable(t, tmp, "slow-claude", `
if [ "$1" = "--version" ]; then
  echo "2.1.337 (Claude Code)"
  exit 0
fi
cat >/dev/null
echo '{"type":"system","subtype":"init","model":"workbuddy/deepseek-v4.1-flash[1m]","session_id":"sess-slow"}'
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"a.go"}}]}}'
exec sleep 30
`)
	slowAdapter, _ := newClaudeReadOnlyAdapterWithBinary(slowClaude, RoleReview, config.ProviderConfig{CLI: "claude"})
	tctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var slowEvents []StreamEvent
	_, err = slowAdapter.Run(tctx, RunRequest{
		Role:       RoleReview,
		WorkDir:    tmp,
		AttemptDir: filepath.Join(tmp, "att-slow"),
		Prompt:     "review",
		OnEvent: func(ev StreamEvent) {
			mu.Lock()
			slowEvents = append(slowEvents, ev)
			n := len(slowEvents)
			mu.Unlock()
			if n >= 2 {
				cancel()
			}
		},
	})
	if err == nil {
		t.Fatalf("expected cancellation/timeout error from slow-claude")
	}
	mu.Lock()
	gotCount := len(slowEvents)
	mu.Unlock()
	if gotCount < 2 {
		t.Fatalf("expected streamed events preserved before cancel, got %d (err=%v)", gotCount, err)
	}
}

func TestAgyAdapterPermissionsProbeRunAndStreaming(t *testing.T) {
	// Review role must reject writable modes; dev role must reject plan mode.
	if _, err := NewFromConfig(RoleReview, config.ProviderConfig{CLI: "agy", Mode: "accept-edits"}); !errors.Is(err, ErrUnsafePermissions) {
		t.Fatalf("agy review accept-edits: got %v, want ErrUnsafePermissions", err)
	}
	if _, err := NewFromConfig(RoleDev, config.ProviderConfig{CLI: "agy", Mode: "plan"}); !errors.Is(err, ErrUnsafePermissions) {
		t.Fatalf("agy dev plan: got %v, want ErrUnsafePermissions", err)
	}

	tmp := t.TempDir()
	fakeAgy := writeFakeExecutable(t, tmp, "fake-agy", `
if [ "$1" = "--version" ]; then
  echo "1.5.25"
  exit 0
fi
LOG_FILE=""
MODE=""
while [ $# -gt 0 ]; do
  case "$1" in
    --log-file) LOG_FILE="$2"; shift 2 ;;
    --mode) MODE="$2"; shift 2 ;;
    *) shift ;;
  esac
done
if [ -n "$LOG_FILE" ]; then
  echo 'I1210 16:24:09.456189 1 model_config_manager.go:379] Propagating selected model override to backend: label="Gemini 4 Neon (High)"' > "$LOG_FILE"
fi
echo '{"event":"init","conversation_id":"conv-agy-1","init":{"permission_mode":"'"$MODE"'"}}'
echo '{"event":"step_update","step_update":{"conversation_id":"conv-agy-1","step_type":"agent_response","text_delta":"OK","usage":{"total_tokens":11990}}}'
echo '{"event":"result","result":{"conversation_id":"conv-agy-1","status":"SUCCESS","response":"{\"ok\":true}","usage":{"total_tokens":11990}}}'
`)

	adapter, err := newAgyAdapterWithCommand(fakeAgy, nil, RoleReview, config.ProviderConfig{
		CLI:    "agy",
		Effort: "medium",
	})
	if err != nil {
		t.Fatalf("newAgyAdapterWithCommand: %v", err)
	}
	if !adapter.Capabilities().CanWriteWorkspace || !adapter.Capabilities().CanReadOnlyReview || !adapter.Capabilities().SupportsEffort {
		t.Fatalf("unexpected agy capabilities: %+v", adapter.Capabilities())
	}

	id, err := adapter.Probe(context.Background(), ProbeRequest{
		WorkDir:    tmp,
		AttemptDir: filepath.Join(tmp, "agy-probe"),
	})
	if err != nil {
		t.Fatalf("agy Probe: %v", err)
	}
	if id.ActualModel != "gemini-4-neon" || id.RawModel != "Gemini 4 Neon (High)" || id.MetadataSource != agyMetadataSource || id.Version != "1.5.25" {
		t.Fatalf("unexpected agy probe identity: %+v", id)
	}

	var mu sync.Mutex
	var events []StreamEvent
	res, err := adapter.Run(context.Background(), RunRequest{
		Role:       RoleReview,
		WorkDir:    tmp,
		AttemptDir: filepath.Join(tmp, "agy-run"),
		OutputPath: filepath.Join(tmp, "agy-run", "out.json"),
		Prompt:     "review design",
		OnEvent: func(ev StreamEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("agy Run: %v", err)
	}
	if res.OutputText != `{"ok":true}` || res.SessionID != "conv-agy-1" {
		t.Fatalf("unexpected agy run result: %+v", res)
	}
	if res.Usage.TokensUsed == nil || *res.Usage.TokensUsed != 11990 || res.Usage.CostUSD != nil {
		t.Fatalf("unexpected agy usage: %+v", res.Usage)
	}
	if len(events) < 3 {
		t.Fatalf("expected streaming events from agy, got %d", len(events))
	}

	// Missing model line in agy-cli.log must fail closed (ActualModel="").
	noLogAgy := writeFakeExecutable(t, tmp, "nolog-agy", `
if [ "$1" = "--version" ]; then echo "1.5.25"; exit 0; fi
echo '{"event":"result","result":{"conversation_id":"c2","status":"SUCCESS","response":"OK"}}'
`)
	noLogAdapter, _ := newAgyAdapterWithCommand(noLogAgy, nil, RoleReview, config.ProviderConfig{CLI: "agy"})
	noLogID, err := noLogAdapter.Probe(context.Background(), ProbeRequest{WorkDir: tmp, AttemptDir: filepath.Join(tmp, "agy-nolog")})
	if err != nil {
		t.Fatalf("noLog probe err: %v", err)
	}
	if noLogID.ActualModel != "" || noLogID.MetadataSource != "" {
		t.Fatalf("missing agy log model must stay unknown, got %+v", noLogID)
	}
}

func TestPiAdapterPermissionsProbeRunAndStreaming(t *testing.T) {
	// Review role must reject writable tools or wildcards.
	for _, cfg := range []config.ProviderConfig{
		{CLI: "pi", AllowedTools: "read,write"},
		{CLI: "pi", AllowedTools: "read,*"},
		{CLI: "pi", DisallowedTools: "edit,write"}, // missing bash
	} {
		if _, err := NewFromConfig(RoleReview, cfg); !errors.Is(err, ErrUnsafePermissions) {
			t.Fatalf("pi review %+v: got %v, want ErrUnsafePermissions", cfg, err)
		}
	}

	tmp := t.TempDir()
	fakePi := writeFakeExecutable(t, tmp, "fake-pi", `
if [ "$1" = "--version" ]; then
  echo "1.6.1"
  exit 0
fi
cat >/dev/null
echo '{"type":"session","version":3,"id":"sess-pi-1","cwd":"/tmp"}'
echo '{"type":"message_start","message":{"role":"assistant","model":"workbuddy/deepseek-v4.1-flash","provider":"magpie"}}'
echo '{"type":"turn_end","message":{"role":"assistant","model":"workbuddy/deepseek-v4.1-flash","provider":"magpie","content":[{"type":"toolCall","name":"read","arguments":{"path":"go.mod"}}],"usage":{"totalTokens":1000,"cost":{"total":0.001,"totalFromProvider":false}}}}'
echo '{"type":"turn_end","message":{"role":"assistant","model":"workbuddy/deepseek-v4.1-flash","provider":"magpie","content":[{"type":"text","text":"{\"verdict\":\"PASS\"}"}],"usage":{"totalTokens":500,"cost":{"total":0.002,"totalFromProvider":false}}}}'
echo '{"type":"agent_settled","aborted":false}'
`)

	adapter, err := newPiAdapterWithCommand(fakePi, nil, RoleReview, config.ProviderConfig{
		CLI:      "pi",
		Provider: "magpie",
		Model:    "workbuddy/deepseek-v4.1-flash",
		Effort:   "medium",
	})
	if err != nil {
		t.Fatalf("newPiAdapterWithCommand: %v", err)
	}
	if !adapter.Capabilities().SupportsEffort || adapter.Capabilities().SupportsMaxBudgetUSD {
		t.Fatalf("unexpected pi capabilities: %+v", adapter.Capabilities())
	}

	piArgs := buildPiArgs(nil, "magpie", "m1", defaultPiReviewTools, defaultPiReviewExcluded, AttemptBudget{Effort: "medium"})
	if !slices.Contains(piArgs, "--thinking") || !slices.Contains(piArgs, "medium") || !slices.Contains(piArgs, "--no-session") {
		t.Fatalf("unexpected pi args: %v", piArgs)
	}

	id, err := adapter.Probe(context.Background(), ProbeRequest{WorkDir: tmp, AttemptDir: filepath.Join(tmp, "pi-probe")})
	if err != nil {
		t.Fatalf("pi Probe: %v", err)
	}
	if id.ActualModel != "deepseek-v4.1-flash" || id.MetadataSource != piMetadataSource || id.Version != "1.6.1" {
		t.Fatalf("unexpected pi probe identity: %+v", id)
	}

	var mu sync.Mutex
	var events []StreamEvent
	res, err := adapter.Run(context.Background(), RunRequest{
		Role:       RoleReview,
		WorkDir:    tmp,
		AttemptDir: filepath.Join(tmp, "pi-run"),
		OutputPath: filepath.Join(tmp, "pi-run", "findings.json"),
		Prompt:     "review",
		OnEvent: func(ev StreamEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("pi Run: %v", err)
	}
	if res.OutputText != `{"verdict":"PASS"}` || res.SessionID != "sess-pi-1" {
		t.Fatalf("unexpected pi result: %+v", res)
	}
	// Tokens summed across turns (1000+500=1500), cost nil because totalFromProvider=false (honest unknown).
	if res.Usage.TokensUsed == nil || *res.Usage.TokensUsed != 1500 || res.Usage.CostUSD != nil {
		t.Fatalf("unexpected pi usage: %+v", res.Usage)
	}
	if len(events) < 4 {
		t.Fatalf("expected streaming events from pi, got %d", len(events))
	}

	// Ambiguous multi-model stream must yield unknown identity.
	parsedAmbig := parsePiJSONStream([]byte(
		`{"type":"turn_end","message":{"role":"assistant","model":"model-a","content":[{"type":"text","text":"a"}]}}` + "\n" +
			`{"type":"turn_end","message":{"role":"assistant","model":"model-b","content":[{"type":"text","text":"b"}]}}` + "\n",
	))
	if parsedAmbig.actualModel != "" {
		t.Fatalf("multi-model pi output must be unknown, got %q", parsedAmbig.actualModel)
	}

	// Interrupted stream killed after message_end before turn_end must preserve partial tokens
	// without double-counting completed turns that emitted both message_end and turn_end.
	parsedPartial := parsePiJSONStream([]byte(
		`{"type":"session","id":"sess-pi-partial"}` + "\n" +
			`{"type":"message_end","message":{"role":"assistant","model":"workbuddy/deepseek-v4.1-flash","usage":{"totalTokens":1000,"cost":{"total":0.001,"totalFromProvider":false}}}}` + "\n" +
			`{"type":"turn_end","message":{"role":"assistant","model":"workbuddy/deepseek-v4.1-flash","content":[{"type":"toolCall","name":"read","arguments":{"path":"go.mod"}}],"usage":{"totalTokens":1000,"cost":{"total":0.001,"totalFromProvider":false}}}}` + "\n" +
			`{"type":"message_end","message":{"role":"assistant","model":"workbuddy/deepseek-v4.1-flash","usage":{"totalTokens":1800,"cost":{"total":0.002,"totalFromProvider":false}}}}` + "\n",
	))
	if parsedPartial.tokensUsed == nil || *parsedPartial.tokensUsed != 2800 {
		t.Fatalf("partial pi tokens = %v, want 2800", parsedPartial.tokensUsed)
	}
	if parsedPartial.costUSD != nil {
		t.Fatalf("unverified partial pi cost must stay nil, got %v", *parsedPartial.costUSD)
	}
}

func TestDshAdapterPermissionsPatchProbeRunAndStreaming(t *testing.T) {
	// Reject unsafe permissions.
	for _, tc := range []struct {
		role Role
		cfg  config.ProviderConfig
	}{
		{RoleDev, config.ProviderConfig{CLI: "dsh", Mode: "danger-full-access"}},
		{RoleDev, config.ProviderConfig{CLI: "dsh", Mode: "read-only"}},
		{RoleReview, config.ProviderConfig{CLI: "dsh", Mode: "workspace-write"}},
		{RoleReview, config.ProviderConfig{CLI: "dsh", Mode: "danger-full-access"}},
	} {
		if _, err := NewFromConfig(tc.role, tc.cfg); !errors.Is(err, ErrUnsafePermissions) {
			t.Fatalf("dsh %s %+v: got %v, want ErrUnsafePermissions", tc.role, tc.cfg, err)
		}
	}

	tmp := t.TempDir()
	dshHome := filepath.Join(tmp, "dsh-home")
	projCacheDir := filepath.Join(dshHome, "storages", "session_projcache", "sessions")
	if err := os.MkdirAll(projCacheDir, 0o755); err != nil {
		t.Fatal(err)
	}

	fakeDsh := writeFakeExecutable(t, tmp, "fake-dsh", `
if [ "$1" = "--version" ]; then
  echo "0.2.2-rc.5"
  exit 0
fi
PATCH=""
PERM=""
APPROVAL=""
while [ $# -gt 0 ]; do
  case "$1" in
    --patch) PATCH="$2"; shift 2 ;;
    --permission-mode) PERM="$2"; shift 2 ;;
    --approval-policy) APPROVAL="$2"; shift 2 ;;
    *) shift ;;
  esac
done
if [ "$APPROVAL" != "never" ]; then
  echo "missing --approval-policy never" >&2
  exit 2
fi
if [ -n "$PATCH" ] && [ ! -f "$PATCH" ]; then
  echo "missing patch file" >&2
  exit 2
fi
cat >/dev/null
cat > "`+projCacheDir+`/session-dsh-1.json" <<JSON
{"version":7,"record":{"rows":{"sandboxMode":{"val":"$PERM"},"modelSelection":{"val":{"lastUsed":{"provider":"magpie","model":"workbuddy/deepseek-v4.1-flash"}}}}}}
JSON
echo '{"type":"session","sessionId":"session-dsh-1","cwd":"/tmp"}'
echo '{"type":"status","phase":"turn_start","turn":1}'
echo '{"type":"tool_call","toolName":"read_file"}'
echo '{"type":"tool_result","toolName":"read_file"}'
echo '{"type":"text","text":"{\"verdict\":\"PASS\"}"}'
echo '{"type":"status","phase":"step_end","turn":1,"step":1,"usage":{"inputTokens":1000,"outputTokens":20,"totalTokens":1020}}'
echo '{"type":"status","phase":"step_end","turn":1,"step":2,"usage":{"inputTokens":500,"outputTokens":10,"totalTokens":510}}'
echo '{"type":"final","sessionId":"session-dsh-1","reason":{"kind":"completed"},"text":"{\"verdict\":\"PASS\"}"}'
`)

	adapter, err := newDshAdapterWithCommand(fakeDsh, nil, dshHome, RoleReview, config.ProviderConfig{
		CLI:      "dsh",
		Provider: "magpie",
		Model:    "workbuddy/deepseek-v4.1-flash",
	})
	if err != nil {
		t.Fatalf("newDshAdapterWithCommand: %v", err)
	}

	id, err := adapter.Probe(context.Background(), ProbeRequest{WorkDir: tmp, AttemptDir: filepath.Join(tmp, "dsh-probe")})
	if err != nil {
		t.Fatalf("dsh Probe: %v", err)
	}
	if id.ActualModel != "deepseek-v4.1-flash" || id.MetadataSource != dshMetadataSource || id.Version != "0.2.2-rc.5" {
		t.Fatalf("unexpected dsh probe identity: %+v", id)
	}

	// Verify model patch file was generated with expected YAML content.
	patchRaw, err := os.ReadFile(filepath.Join(tmp, "dsh-probe", "dsh-model.patch.yml"))
	if err != nil || !strings.Contains(string(patchRaw), "agent-default-model") || !strings.Contains(string(patchRaw), `"workbuddy/deepseek-v4.1-flash"`) {
		t.Fatalf("unexpected dsh patch file: err=%v content=%q", err, string(patchRaw))
	}

	var mu sync.Mutex
	var events []StreamEvent
	res, err := adapter.Run(context.Background(), RunRequest{
		Role:       RoleReview,
		WorkDir:    tmp,
		AttemptDir: filepath.Join(tmp, "dsh-run"),
		OutputPath: filepath.Join(tmp, "dsh-run", "findings.json"),
		Prompt:     "review",
		OnEvent: func(ev StreamEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("dsh Run: %v", err)
	}
	if res.OutputText != `{"verdict":"PASS"}` || res.SessionID != "session-dsh-1" {
		t.Fatalf("unexpected dsh result: %+v", res)
	}
	if res.Usage.TokensUsed == nil || *res.Usage.TokensUsed != 1530 || res.Usage.CostUSD != nil {
		t.Fatalf("unexpected dsh usage: %+v", res.Usage)
	}
	if len(events) < 5 {
		t.Fatalf("expected streaming events from dsh, got %d", len(events))
	}

	// Missing session_projcache entry must yield unknown model identity (Fail-Closed).
	if got := readDshSessionModel(dshHome, "session-missing"); got != "" {
		t.Fatalf("expected empty model for missing session cache, got %q", got)
	}
}

// TestRealCLIReadOnlyProbes runs live read-only Probe checks against locally installed CLIs
// when FUGA_REAL_CLI_SMOKE=1 is set. Skipped during standard offline unit test runs.
func TestRealCLIReadOnlyProbes(t *testing.T) {
	if os.Getenv("FUGA_REAL_CLI_SMOKE") != "1" {
		t.Skip("set FUGA_REAL_CLI_SMOKE=1 to run live CLI probes")
	}
	tmp := t.TempDir()
	for _, cli := range []string{"claude", "agy", "pi", "dsh"} {
		t.Run(cli, func(t *testing.T) {
			p, err := NewFromConfig(RoleReview, config.ProviderConfig{CLI: cli})
			if err != nil {
				t.Fatalf("NewFromConfig(%s): %v", cli, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			id, err := p.Probe(ctx, ProbeRequest{
				WorkDir:    tmp,
				AttemptDir: filepath.Join(tmp, cli),
				AttemptID:  "smoke-" + cli,
			})
			if err != nil {
				t.Fatalf("Probe(%s): %v", cli, err)
			}
			if id.ActualModel == "" || id.MetadataSource == "" {
				t.Fatalf("Probe(%s) returned unknown identity: %+v", cli, id)
			}
			t.Logf("PASS %-6s version=%q raw=%q actual=%q source=%s",
				cli, id.Version, id.RawModel, id.ActualModel, id.MetadataSource)
		})
	}
}
