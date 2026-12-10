package engine

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"fuga/internal/config"
	"fuga/internal/presentation"
	"fuga/internal/provider"
	"fuga/internal/state"
)

type fakeProvider struct {
	mu       sync.Mutex
	name     string
	caps     provider.RoleCapabilities
	probeFn  func(ctx context.Context, req provider.ProbeRequest) (provider.ModelIdentity, error)
	runFn    func(ctx context.Context, req provider.RunRequest, call int) (provider.RunResult, error)
	runCalls int
}

func (f *fakeProvider) Name() string { return f.name }
func (f *fakeProvider) Capabilities() provider.RoleCapabilities {
	return f.caps
}
func (f *fakeProvider) Probe(ctx context.Context, req provider.ProbeRequest) (provider.ModelIdentity, error) {
	if f.probeFn != nil {
		return f.probeFn(ctx, req)
	}
	return provider.ModelIdentity{
		CLI:            f.name,
		Version:        "1.0.0",
		ActualModel:    f.name + "-model",
		RawModel:       f.name + "-model",
		MetadataSource: "fake_meta",
	}, nil
}
func (f *fakeProvider) Run(ctx context.Context, req provider.RunRequest) (provider.RunResult, error) {
	f.mu.Lock()
	f.runCalls++
	n := f.runCalls
	f.mu.Unlock()
	if f.runFn != nil {
		return f.runFn(ctx, req, n)
	}
	return provider.RunResult{
		Identity: provider.ModelIdentity{
			CLI:            f.name,
			Version:        "1.0.0",
			ActualModel:    f.name + "-model",
			RawModel:       f.name + "-model",
			MetadataSource: "fake_meta",
		},
		OutputText: "ok",
	}, nil
}

var suiteWorkRoot string

func TestMain(m *testing.M) {
	// Preserve warm Go build cache before redirecting HOME for isolated test runs.
	if os.Getenv("GOCACHE") == "" {
		if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
			_ = os.Setenv("GOCACHE", filepath.Join(cacheDir, "go-build"))
		}
	}
	root, err := os.MkdirTemp("", "fuga-engine-suite-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create engine test suite root: %v\n", err)
		os.Exit(1)
	}
	homeDir := filepath.Join(root, "home")
	sysTmp := filepath.Join(root, "systmp")
	suiteWorkRoot = filepath.Join(root, "cases")
	for _, d := range []string{homeDir, sysTmp, suiteWorkRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "mkdir %s: %v\n", d, err)
			_ = os.RemoveAll(root)
			os.Exit(1)
		}
	}
	_ = os.Setenv("HOME", homeDir)
	_ = os.Setenv("TMPDIR", sysTmp)
	code := m.Run()
	_ = os.RemoveAll(root)
	os.Exit(code)
}

func setupEngineEnv(t *testing.T) (origRepo, baseSHA string, cfg config.Config) {
	t.Helper()
	base, err := os.MkdirTemp(suiteWorkRoot, "case-")
	if err != nil {
		t.Fatalf("mkdirtemp case: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	homeDir := filepath.Join(base, "home")
	origRepo = filepath.Join(base, "orig-repo")
	for _, d := range []string{homeDir, origRepo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = origRepo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@local")

	if err := os.WriteFile(filepath.Join(origRepo, "go.mod"), []byte("module sample\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origRepo, "calc.go"), []byte("package sample\n\nfunc Div(a, b int) int {\n\treturn a / b\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origRepo, "calc_test.go"), []byte("package sample\n\nimport \"testing\"\n\nfunc TestDiv(t *testing.T) {\n\tif Div(6, 2) != 3 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(origRepo, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origRepo, "dist", "tracked.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runGit("add", "-A")
	runGit("commit", "-m", "init")
	baseSHA = runGit("rev-parse", "HEAD")

	cfg = config.Default()
	cfg.RunsRoot = filepath.Join(homeDir, ".fuga", "runs")
	cfg.StageTimeoutSec = 30
	return origRepo, baseSHA, cfg
}

const (
	fastPlainTestCmd   = `printf 'ok  \tsample\t0.001s\n'`
	fastVerboseTestCmd = `printf '=== RUN   TestDiv\n--- PASS: TestDiv (0.00s)\nPASS\nok  \tsample\t0.001s\n'`
)

func extractCheckpointFromPrompt(t *testing.T, p string) string {
	t.Helper()
	m := regexp.MustCompile("`([0-9a-f]{40})`").FindAllStringSubmatch(p, -1)
	if len(m) == 0 {
		t.Fatalf("checkpoint SHA not found in prompt:\n%s", p)
	}
	return m[len(m)-1][1]
}

func extractDesignHashFromPrompt(t *testing.T, p string) string {
	t.Helper()
	m := regexp.MustCompile("`([0-9a-f]{64})`").FindStringSubmatch(p)
	if len(m) != 2 {
		t.Fatalf("design hash not found in prompt:\n%s", p)
	}
	return m[1]
}

func makeCodeReviewJSON(model, sha string, blocking bool) string {
	findings := "[]"
	if blocking {
		findings = `[
    {
      "id": "F-001",
      "severity": "HIGH",
      "location": {"file": "calc.go", "line": 4},
      "claim": "Div does not handle zero divisor",
      "evidence": "return a / b panics when b == 0",
      "suggestion": "Guard b == 0",
      "status": "OPEN"
    }
  ]`
	}
	return fmt.Sprintf(`{"reviewer_model":%q,"checkpoint_sha":%q,"summary":"review","findings":%s}`, model, sha, findings)
}

func makeDesignReviewJSON(model, designHash, designPath string, blocking bool) string {
	findings := "[]"
	if blocking {
		findings = fmt.Sprintf(`[
    {
      "id": "D-001",
      "severity": "HIGH",
      "location": {"file": %q, "section": "## 接口契约", "paragraph": "1"},
      "claim": "Missing error contract",
      "evidence": "Design omits zero divisor error handling",
      "suggestion": "Specify error return",
      "status": "OPEN"
    }
  ]`, designPath)
	}
	return fmt.Sprintf(`{"reviewer_model":%q,"design_hash":%q,"summary":"design review","findings":%s}`, model, designHash, findings)
}

func standardDevProvider(onRun func(req provider.RunRequest, call int) (string, error)) *fakeProvider {
	return &fakeProvider{
		name: "codex",
		caps: provider.RoleCapabilities{CanWriteWorkspace: true, CanReadOnlyReview: true},
		probeFn: func(ctx context.Context, req provider.ProbeRequest) (provider.ModelIdentity, error) {
			return provider.ModelIdentity{CLI: "codex", Version: "0.174.0", RawModel: "gpt-6.2-sol", ActualModel: "gpt-6.2-sol", MetadataSource: "codex_header"}, nil
		},
		runFn: func(ctx context.Context, req provider.RunRequest, call int) (provider.RunResult, error) {
			out, err := onRun(req, call)
			tok := int64(500)
			return provider.RunResult{
				Identity:   provider.ModelIdentity{CLI: "codex", Version: "0.174.0", RawModel: "gpt-6.2-sol", ActualModel: "gpt-6.2-sol", MetadataSource: "codex_header"},
				SessionID:  fmt.Sprintf("dev-sess-%d", call),
				OutputText: out,
				Usage:      provider.Usage{TokensUsed: &tok, CostUSD: nil},
			}, err
		},
	}
}

func standardRevProvider(onRun func(req provider.RunRequest, call int) (string, error)) *fakeProvider {
	return &fakeProvider{
		name: "claude",
		caps: provider.RoleCapabilities{CanWriteWorkspace: false, CanReadOnlyReview: true},
		probeFn: func(ctx context.Context, req provider.ProbeRequest) (provider.ModelIdentity, error) {
			return provider.ModelIdentity{CLI: "claude", Version: "2.1.336", RawModel: "workbuddy/deepseek-v4.1-flash[1m]", ActualModel: "deepseek-v4.1-flash", MetadataSource: "claude_json_modelUsage"}, nil
		},
		runFn: func(ctx context.Context, req provider.RunRequest, call int) (provider.RunResult, error) {
			out, err := onRun(req, call)
			tok := int64(300)
			cost := 0.015
			return provider.RunResult{
				Identity:   provider.ModelIdentity{CLI: "claude", Version: "2.1.336", RawModel: "workbuddy/deepseek-v4.1-flash[1m]", ActualModel: "deepseek-v4.1-flash", MetadataSource: "claude_json_modelUsage"},
				SessionID:  fmt.Sprintf("rev-sess-%d", call),
				OutputText: out,
				Usage:      provider.Usage{TokensUsed: &tok, CostUSD: &cost},
			}, err
		},
	}
}

func newTestEngine(cfg config.Config, dev, rev provider.Provider, extra ...func(*Options)) *Engine {
	opts := []func(*Options){
		func(o *Options) {
			o.SkipConfigReload = true
			o.BootID = func() (string, error) { return "boot-fixed-1", nil }
		},
	}
	opts = append(opts, extra...)
	return New(cfg, dev, rev, opts...)
}

func TestBugTemplateNormalLoopOneFixAndPass(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA, cfg := setupEngineEnv(t)
	const decision = "# Decision\nKeep integer division.\n"

	dev := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		if !strings.Contains(req.Prompt, strings.TrimSpace(decision)) {
			t.Error("dev prompt missing initial decision")
		}
		var code string
		if call == 1 {
			code = "package sample\n\nfunc Div(a, b int) int {\n\t// round 1\n\treturn a / b\n}\n"
		} else {
			code = "package sample\n\nfunc Div(a, b int) int {\n\tif b == 0 {\n\t\treturn 0\n\t}\n\treturn a / b\n}\n"
		}
		if err := os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte(code), 0o644); err != nil {
			return "", err
		}
		return fmt.Sprintf("## 1. 实现目标及对应验收项\nfix %d", call), nil
	})

	rev := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		sha := extractCheckpointFromPrompt(t, req.Prompt)
		return makeCodeReviewJSON("deepseek-v4.1-flash", sha, call == 1), nil
	})

	eng := newTestEngine(cfg, dev, rev)
	initialized, err := eng.Init(InitRequest{
		TaskID:          "T-BUG-1",
		OrigRepo:        origRepo,
		BaseSHA:         baseSHA,
		Template:        "bug",
		Goal:            "Fix division by zero",
		DecisionContent: decision,
		TestCmd:         fastVerboseTestCmd,
	})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if want := state.SHA256String(decision); initialized.Hashes.DecisionMD != want {
		t.Fatalf("initial decision hash = %q, want %q", initialized.Hashes.DecisionMD, want)
	}

	st, err := eng.Run(context.Background(), "T-BUG-1")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if st.TaskStatus != state.TaskCompleted || st.QualityStatus != state.QualityPassed {
		t.Fatalf("unexpected final status: task=%s quality=%s", st.TaskStatus, st.QualityStatus)
	}
	if ExitCode(st, err) != 0 {
		t.Fatalf("ExitCode = %d, want 0", ExitCode(st, err))
	}
	if st.CodeRevisionCount != 1 || st.Version != 2 {
		t.Fatalf("expected 1 code revision (version=2), got rev=%d version=%d", st.CodeRevisionCount, st.Version)
	}
	// 2 probes + 2 dev/fix + 2 reviews = 6 agent calls (local go test does not consume budget).
	if st.AgentCallsUsed != 6 {
		t.Fatalf("AgentCallsUsed = %d, want 6", st.AgentCallsUsed)
	}
	if st.Evidence.Patch == nil || !st.Evidence.Patch.Verified {
		t.Fatalf("expected verified patch evidence, got %+v", st.Evidence.Patch)
	}
	events, err := state.LoadEvents(eng.TaskDir("T-BUG-1"))
	if err != nil || len(events) == 0 {
		t.Fatalf("expected non-empty events.jsonl, err=%v len=%d", err, len(events))
	}
	for i, ev := range events {
		if ev.TaskStatus == "" {
			t.Errorf("events[%d] (%s seq=%d) missing required task_status", i, ev.Event, ev.TransitionSeq)
		}
	}
}

func TestFeatureDesignLoopAndPauseAfterDesign(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA, cfg := setupEngineEnv(t)
	cfg.Hooks.PreContext = []config.HookSpec{{Name: "design-context", Cmd: "echo design-context-marker"}}

	dev := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		if !strings.Contains(req.Prompt, "design-context-marker") {
			t.Errorf("design hook output missing on call %d", call)
		}
		switch call {
		case 1:
			return "# Design v1\n## 接口契约\ninitial draft\n", nil
		case 2:
			return "# Design v2\n## 接口契约\nadded zero guard\n", nil
		default:
			code := "package sample\n\nfunc Div(a, b int) int {\n\tif b == 0 { return 0 }\n\treturn a / b\n}\n"
			if err := os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte(code), 0o644); err != nil {
				return "", err
			}
			return "## 1. 实现目标及对应验收项\nimplemented per v2/design.md", nil
		}
	})

	rev := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		switch call {
		case 1:
			h := extractDesignHashFromPrompt(t, req.Prompt)
			return makeDesignReviewJSON("deepseek-v4.1-flash", h, "v1/design.md", true), nil
		case 2:
			h := extractDesignHashFromPrompt(t, req.Prompt)
			return makeDesignReviewJSON("deepseek-v4.1-flash", h, "v2/design.md", false), nil
		default:
			sha := extractCheckpointFromPrompt(t, req.Prompt)
			return makeCodeReviewJSON("deepseek-v4.1-flash", sha, false), nil
		}
	})

	eng := newTestEngine(cfg, dev, rev)
	// Default feature+design (PauseAfterDesign=false) proceeds automatically to dev and completes (Q-002).
	if _, err := eng.Init(InitRequest{
		TaskID:            "T-FEAT-AUTO",
		OrigRepo:          origRepo,
		BaseSHA:           baseSHA,
		Template:          "feature",
		EnableDesignStage: true,
		Goal:              "Add safe division design and implementation",
		TestCmd:           "go test ./...", // Tests Q-003 plain go test package confirmation!
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	st, err := eng.Run(context.Background(), "T-FEAT-AUTO")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if st.TaskStatus != state.TaskCompleted || st.QualityStatus != state.QualityPassed {
		t.Fatalf("unexpected final status: task=%s quality=%s", st.TaskStatus, st.QualityStatus)
	}
	if st.DesignRevisionCount != 1 || st.ActiveDesignPath != "v2/design.md" {
		t.Fatalf("unexpected design state: rev=%d path=%q", st.DesignRevisionCount, st.ActiveDesignPath)
	}
	if st.Evidence.Test == nil || !st.Evidence.Test.ExecutedConfirmed || st.Evidence.Test.ExecutedCount != nil || st.Evidence.Test.RuleUsed != "builtin:go-test-pkg" {
		t.Fatalf("expected Q-003 plain go test confirmation (count=nil), got %+v", st.Evidence.Test)
	}

	// PauseAfterDesign=true pauses after design-review passes with 0 blocking (Q-002).
	dev2 := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		return "# Design v1\n## 接口契约\ncomplete\n", nil
	})
	rev2 := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		h := extractDesignHashFromPrompt(t, req.Prompt)
		return makeDesignReviewJSON("deepseek-v4.1-flash", h, "v1/design.md", false), nil
	})
	eng2 := newTestEngine(cfg, dev2, rev2)
	if _, err := eng2.Init(InitRequest{
		TaskID:            "T-FEAT-PAUSE",
		OrigRepo:          origRepo,
		BaseSHA:           baseSHA,
		Template:          "feature",
		EnableDesignStage: true,
		PauseAfterDesign:  true,
		Goal:              "Feature requiring human design sign-off",
		TestCmd:           fastPlainTestCmd,
	}); err != nil {
		t.Fatalf("Init pause: %v", err)
	}
	st2, err := eng2.Run(context.Background(), "T-FEAT-PAUSE")
	if err != nil {
		t.Fatalf("Run pause returned err: %v", err)
	}
	assertReason(t, eng2, st2, "awaiting_design_confirmation", state.ReasonDesignConfirmationRequired,
		"design review passed; paused per --pause-after-design", false)
	if st2.TaskStatus != state.TaskWaitingUser || !st2.CompletedStages[state.StageDesignReview] || st2.CompletedStages[state.StageDev] {
		t.Fatalf("expected WAITING_USER after design-review before dev, got status=%s completed=%v", st2.TaskStatus, st2.CompletedStages)
	}
}

func TestBoundedRevisionsZeroAndTwoAndBudgetExhaustion(t *testing.T) {
	t.Parallel()
	// 1. max_revisions = 2: reviewer keeps reporting HIGH -> must stop at code_revision_count == 2, never run round 3.
	origRepo, baseSHA, cfg := setupEngineEnv(t)
	cfg.MaxRevisions = 2
	dev := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		code := fmt.Sprintf("package sample\n\nfunc Div(a, b int) int {\n\t// attempt %d\n\treturn a / b\n}\n", call)
		_ = os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte(code), 0o644)
		return "handoff", nil
	})
	rev := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		sha := extractCheckpointFromPrompt(t, req.Prompt)
		return makeCodeReviewJSON("deepseek-v4.1-flash", sha, true), nil
	})
	eng := newTestEngine(cfg, dev, rev)
	if _, err := eng.Init(InitRequest{TaskID: "T-CAP-2", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "cap2", TestCmd: fastPlainTestCmd}); err != nil {
		t.Fatal(err)
	}
	st, err := eng.Run(context.Background(), "T-CAP-2")
	if err == nil || ExitCode(st, err) != 1 {
		t.Fatalf("expected exit 1 on revision cap, got err=%v exit=%d", err, ExitCode(st, err))
	}
	if st.TaskStatus != state.TaskWaitingUser || st.CodeRevisionCount != 2 || dev.runCalls != 3 || rev.runCalls != 3 {
		t.Fatalf("expected stop at rev=2 (3 dev, 3 review), got status=%s rev=%d devCalls=%d revCalls=%d",
			st.TaskStatus, st.CodeRevisionCount, dev.runCalls, rev.runCalls)
	}

	// 2. max_revisions = 0: pauses immediately on first blocking review without running fix.
	cfg0 := cfg
	cfg0.MaxRevisions = 0
	dev0 := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		_ = os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("package sample\n\nfunc Div(a, b int) int {\n\t// v1\n\treturn a / b\n}\n"), 0o644)
		return "handoff", nil
	})
	rev0 := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), true), nil
	})
	eng0 := newTestEngine(cfg0, dev0, rev0)
	if _, err := eng0.Init(InitRequest{TaskID: "T-CAP-0", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "cap0", TestCmd: fastPlainTestCmd}); err != nil {
		t.Fatal(err)
	}
	st0, err0 := eng0.Run(context.Background(), "T-CAP-0")
	if err0 == nil || st0.TaskStatus != state.TaskWaitingUser || st0.CodeRevisionCount != 0 || dev0.runCalls != 1 {
		t.Fatalf("max_revisions=0 expected immediate pause, got err=%v status=%s rev=%d devCalls=%d", err0, st0.TaskStatus, st0.CodeRevisionCount, dev0.runCalls)
	}

	// 3. max_agent_calls = 4 (2 probes + 1 dev + 1 review = 4): budget exhausted before fix 1.
	cfgB := cfg
	cfgB.MaxRevisions = 2
	cfgB.MaxAgentCalls = 4
	devB := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		_ = os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("package sample\n\nfunc Div(a, b int) int {\n\t// v1\n\treturn a / b\n}\n"), 0o644)
		return "handoff", nil
	})
	revB := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), true), nil
	})
	engB := newTestEngine(cfgB, devB, revB)
	if _, err := engB.Init(InitRequest{TaskID: "T-BUDGET", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "budget", TestCmd: fastPlainTestCmd}); err != nil {
		t.Fatal(err)
	}
	stB, errB := engB.Run(context.Background(), "T-BUDGET")
	var ee *EngineError
	if !errors.As(errB, &ee) || ee.Code != CodeBudgetExhausted {
		t.Fatalf("expected CodeBudgetExhausted, got %v", errB)
	}
	if stB.AgentCallsUsed != 4 || stB.TaskStatus != state.TaskWaitingUser {
		t.Fatalf("expected 4/4 calls used and WAITING_USER, got used=%d status=%s", stB.AgentCallsUsed, stB.TaskStatus)
	}
}

func TestBudgetRetainedAfterProbeAndRetryExhaustion(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA, cfg := setupEngineEnv(t)
	for _, budget := range []int{1, 5} {
		t.Run(fmt.Sprint(budget), func(t *testing.T) {
			cfg.MaxAgentCalls = budget
			dev := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
				if call == 2 {
					return "", errors.New("failed first fix attempt")
				}
				return "candidate", os.WriteFile(filepath.Join(req.WorkDir, "new.txt"), []byte("candidate\n"), 0o644)
			})
			rev := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
				return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), true), nil
			})
			e := newTestEngine(cfg, dev, rev)
			id := fmt.Sprintf("T-BUDGET-RESTART-%d", budget)
			_, err := e.Init(InitRequest{
				TaskID: id, OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "Exercise shared budget",
			})
			if err != nil {
				t.Fatal(err)
			}
			before, err := e.Run(context.Background(), id)
			if err == nil || before.AgentCallsUsed != budget {
				t.Fatalf("task did not pause at the persisted budget limit: calls=%d, err=%v", before.AgentCallsUsed, err)
			}
			devCalls, reviewCalls := dev.runCalls, rev.runCalls
			resumed, err := newTestEngine(cfg, dev, rev).Resume(context.Background(), id, "")
			assertEngineCode(t, err, CodeBudgetExhausted)
			if resumed.AgentCallsUsed != budget || resumed.PendingCodeRevision != before.PendingCodeRevision ||
				dev.runCalls != devCalls || rev.runCalls != reviewCalls {
				t.Fatal("resume consumed an exhausted call budget or restarted a revision")
			}
		})
	}
}

func TestDesignRevisionLimitNeverStartsImplementation(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA, cfg := setupEngineEnv(t)
	for _, limit := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			cfg.MaxRevisions = limit
			dev := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
				return fmt.Sprintf("# Design %d\n## 接口契约\nDraft\n", call), nil
			})
			rev := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
				hash := extractDesignHashFromPrompt(t, req.Prompt)
				path := fmt.Sprintf("v%d/design.md", call)
				return makeDesignReviewJSON("deepseek-v4.1-flash", hash, path, true), nil
			})
			eng := newTestEngine(cfg, dev, rev)
			id := fmt.Sprintf("T-CAP-DESIGN-%d", limit)
			_, err := eng.Init(InitRequest{
				TaskID: id, OrigRepo: origRepo, BaseSHA: baseSHA,
				Template: "feature", EnableDesignStage: true, Goal: "Exercise design revision limit",
			})
			if err != nil {
				t.Fatal(err)
			}
			st, err := eng.Run(context.Background(), id)
			assertEngineCode(t, err, CodeRevisionExhausted)
			if st.TaskStatus != state.TaskWaitingUser || st.DesignRevisionCount != limit ||
				st.CompletedStages[state.StageDev] || st.CheckpointSHA != "" {
				t.Fatalf("design limit was not enforced: task=%s revisions=%d checkpoint=%s",
					st.TaskStatus, st.DesignRevisionCount, st.CheckpointSHA)
			}
			if dev.runCalls != 1+limit || rev.runCalls != 1+limit || st.AgentCallsUsed != 4+2*limit {
				t.Fatalf("unexpected attempts after design bound: dev=%d review=%d budget=%d",
					dev.runCalls, rev.runCalls, st.AgentCallsUsed)
			}
		})
	}
}

func TestBidirectionalTamperDetectionAndRestore(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA, cfg := setupEngineEnv(t)

	// 1. Code reviewer tampers with repo/ -> invalidated, tamper.diff saved, repo restored clean.
	dev := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		_ = os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("package sample\n\nfunc Div(a, b int) int {\n\tif b == 0 { return 0 }\n\treturn a / b\n}\n"), 0o644)
		return "handoff", nil
	})
	rev := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		_ = os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("// TAMPERED BY REVIEWER\n"), 0o644)
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), false), nil
	})
	eng := newTestEngine(cfg, dev, rev)
	if _, err := eng.Init(InitRequest{TaskID: "T-TAMPER-CODE", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "code tamper", TestCmd: fastPlainTestCmd}); err != nil {
		t.Fatal(err)
	}
	st, err := eng.Run(context.Background(), "T-TAMPER-CODE")
	var ee *EngineError
	if !errors.As(err, &ee) || ee.Code != CodeTamperDetected {
		t.Fatalf("expected CodeTamperDetected, got %v", err)
	}
	assertReason(t, eng, st, "tamper_detected", state.ReasonReviewWorkspaceChanged, "", true)
	if st.Evidence.CodeReview != nil {
		t.Fatalf("tampered code review must NOT be recorded as valid evidence")
	}
	restored, _ := os.ReadFile(filepath.Join(eng.TaskDir("T-TAMPER-CODE"), "repo", "calc.go"))
	if strings.Contains(string(restored), "TAMPERED") {
		t.Fatalf("tampered repo file was not restored clean: %s", string(restored))
	}
	if _, statErr := os.Stat(filepath.Join(eng.TaskDir("T-TAMPER-CODE"), "v1", "tamper.diff")); statErr != nil {
		t.Fatalf("expected v1/tamper.diff to be saved: %v", statErr)
	}

	// 2. Design reviewer tampers with design.md -> invalidated and restored to original content.
	origDesign := "# Original Design\n## 接口契约\nclean spec\n"
	devD := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		return origDesign, nil
	})
	revD := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		designFile := filepath.Join(filepath.Dir(req.WorkDir), "v1", "design.md")
		_ = os.WriteFile(designFile, []byte("# TAMPERED DESIGN\n"), 0o644)
		return makeDesignReviewJSON("deepseek-v4.1-flash", extractDesignHashFromPrompt(t, req.Prompt), "v1/design.md", false), nil
	})
	engD := newTestEngine(cfg, devD, revD)
	if _, err := engD.Init(InitRequest{TaskID: "T-TAMPER-DES", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "feature", EnableDesignStage: true, Goal: "design tamper", TestCmd: fastPlainTestCmd}); err != nil {
		t.Fatal(err)
	}
	stD, errD := engD.Run(context.Background(), "T-TAMPER-DES")
	if !errors.As(errD, &ee) || ee.Code != CodeTamperDetected {
		t.Fatalf("expected CodeTamperDetected on design tamper, got %v", errD)
	}
	if stD.Evidence.DesignReview != nil {
		t.Fatalf("tampered design review must NOT be recorded as valid evidence")
	}
	restoredDesign, _ := os.ReadFile(filepath.Join(engD.TaskDir("T-TAMPER-DES"), "v1", "design.md"))
	if string(restoredDesign) != origDesign {
		t.Fatalf("design.md not restored: got %q, want %q", string(restoredDesign), origDesign)
	}
}

func TestModelAdmissionAndRuntimeDriftIsolation(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA, cfg := setupEngineEnv(t)

	// 1. Read-only provider assigned as Dev rejected at Init with exit code 2.
	roProv := &fakeProvider{name: "ro-only", caps: provider.RoleCapabilities{CanWriteWorkspace: false, CanReadOnlyReview: true}}
	engRO := newTestEngine(cfg, roProv, standardRevProvider(nil))
	if st, err := engRO.Init(InitRequest{TaskID: "T-RO-DEV", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "ro dev"}); ExitCode(st, err) != 2 {
		t.Fatalf("expected exit 2 rejecting read-only dev, got err=%v exit=%d", err, ExitCode(st, err))
	}

	// 2. Same underlying model behind different providers rejected at admission with exit code 2.
	sameDev := &fakeProvider{
		name: "codex",
		caps: provider.RoleCapabilities{CanWriteWorkspace: true, CanReadOnlyReview: true},
		probeFn: func(ctx context.Context, req provider.ProbeRequest) (provider.ModelIdentity, error) {
			return provider.ModelIdentity{CLI: "codex", Version: "0.174.0", RawModel: "deepseek-v4.1-flash", ActualModel: "deepseek-v4.1-flash", MetadataSource: "codex_header"}, nil
		},
	}
	engSame := newTestEngine(cfg, sameDev, standardRevProvider(nil))
	if _, err := engSame.Init(InitRequest{TaskID: "T-SAME", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "same"}); err != nil {
		t.Fatal(err)
	}
	if st, err := engSame.Run(context.Background(), "T-SAME"); ExitCode(st, err) != 2 {
		t.Fatalf("expected exit 2 on same model admission, got err=%v exit=%d", err, ExitCode(st, err))
	}

	// Without trusted runtime metadata no business-stage call may start.
	unknownDev := standardDevProvider(nil)
	unknownDev.probeFn = func(context.Context, provider.ProbeRequest) (provider.ModelIdentity, error) {
		return provider.ModelIdentity{CLI: "codex", Version: "0.174.0"}, nil
	}
	unknownReview := standardRevProvider(nil)
	engUnknown := newTestEngine(cfg, unknownDev, unknownReview)
	if _, err := engUnknown.Init(InitRequest{TaskID: "T-UNKNOWN", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "unknown"}); err != nil {
		t.Fatal(err)
	}
	unknown, err := engUnknown.Run(context.Background(), "T-UNKNOWN")
	assertEngineCode(t, err, CodeModelUnknown)
	if unknown.Models.Dev != nil || unknownDev.runCalls != 0 || unknownReview.runCalls != 0 {
		t.Fatal("a provider with unknown actual identity reached a business stage")
	}

	// 3. Runtime drift during writable Dev call: mutations isolated and restored, no checkpoint recorded.
	driftDev := &fakeProvider{
		name: "codex",
		caps: provider.RoleCapabilities{CanWriteWorkspace: true, CanReadOnlyReview: true},
		probeFn: func(ctx context.Context, req provider.ProbeRequest) (provider.ModelIdentity, error) {
			return provider.ModelIdentity{CLI: "codex", Version: "0.174.0", RawModel: "gpt-6.2-sol", ActualModel: "gpt-6.2-sol", MetadataSource: "codex_header"}, nil
		},
		runFn: func(ctx context.Context, req provider.RunRequest, call int) (provider.RunResult, error) {
			_ = os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("// DRIFTED WRITE\n"), 0o644)
			return provider.RunResult{
				Identity:   provider.ModelIdentity{CLI: "codex", Version: "0.174.0", RawModel: "gpt-drifted-9", ActualModel: "gpt-drifted-9", MetadataSource: "codex_header"},
				OutputText: "drifted handoff",
			}, nil
		},
	}
	engDrift := newTestEngine(cfg, driftDev, standardRevProvider(nil))
	if _, err := engDrift.Init(InitRequest{TaskID: "T-DRIFT", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "drift", TestCmd: fastPlainTestCmd}); err != nil {
		t.Fatal(err)
	}
	stDrift, errDrift := engDrift.Run(context.Background(), "T-DRIFT")
	var ee *EngineError
	if !errors.As(errDrift, &ee) || ee.Code != CodeModelDrifted {
		t.Fatalf("expected CodeModelDrifted, got %v", errDrift)
	}
	if stDrift.CheckpointSHA != "" || stDrift.CandidateAvailable {
		t.Fatalf("drifted dev output must not produce a checkpoint: sha=%q", stDrift.CheckpointSHA)
	}
	calcContent, _ := os.ReadFile(filepath.Join(engDrift.TaskDir("T-DRIFT"), "repo", "calc.go"))
	if strings.Contains(string(calcContent), "DRIFTED WRITE") {
		t.Fatalf("drifted write was not restored to base snapshot")
	}
}

func TestVerificationTrackedDistTamperAndZeroTests(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA, cfg := setupEngineEnv(t)

	// 1. Verification command modifies tracked file under dist/* (in ignore_build_globs!) and exits 0 -> MUST FAIL and preserve diff.
	dev := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		_ = os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("package sample\n\nfunc Div(a, b int) int {\n\tif b == 0 { return 0 }\n\treturn a / b\n}\n"), 0o644)
		return "handoff", nil
	})
	rev := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), false), nil
	})
	eng := newTestEngine(cfg, dev, rev)
	if _, err := eng.Init(InitRequest{
		TaskID:   "T-TEST-DIST",
		OrigRepo: origRepo,
		BaseSHA:  baseSHA,
		Template: "bug",
		Goal:     "tracked dist mutation during test",
		TestCmd:  "echo mutated >> dist/tracked.txt && go test -v ./...",
	}); err != nil {
		t.Fatal(err)
	}
	st, err := eng.Run(context.Background(), "T-TEST-DIST")
	var ee *EngineError
	if !errors.As(err, &ee) || ee.Code != CodeTamperDetected {
		t.Fatalf("expected CodeTamperDetected for tracked dist/* mutation, got %v", err)
	}
	if st.QualityStatus != state.QualityFailed || st.Evidence.Test == nil || st.Evidence.Test.Consistent {
		t.Fatalf("expected QualityFailed and Consistent=false, got quality=%s test=%+v", st.QualityStatus, st.Evidence.Test)
	}
	// Workspace must preserve the mutation (NOT auto-reset on test tamper).
	distAfter, _ := os.ReadFile(filepath.Join(eng.TaskDir("T-TEST-DIST"), "repo", "dist", "tracked.txt"))
	if !strings.Contains(string(distAfter), "mutated") {
		t.Fatalf("expected test tamper diff preserved in workspace, got %q", string(distAfter))
	}

	// 2. Verification command exits 0 with zero matched tests -> QualityFailed, ExecutedConfirmed=false.
	engZ := newTestEngine(cfg, dev, rev)
	if _, err := engZ.Init(InitRequest{
		TaskID:   "T-TEST-ZERO",
		OrigRepo: origRepo,
		BaseSHA:  baseSHA,
		Template: "bug",
		Goal:     "zero tests matched",
		TestCmd:  "go test -run '^NoSuchTest$' ./...",
	}); err != nil {
		t.Fatal(err)
	}
	stZ, errZ := engZ.Run(context.Background(), "T-TEST-ZERO")
	if !errors.As(errZ, &ee) || ee.Code != CodeTestsFailed {
		t.Fatalf("expected CodeTestsFailed on zero matched tests, got %v", errZ)
	}
	assertReason(t, engZ, stZ, "verification_failed", state.ReasonVerificationExecutionUnconfirmed,
		"verification exited 0 but failed non-zero execution confirmation", true)
	if stZ.QualityStatus != state.QualityFailed || stZ.Evidence.Test == nil || stZ.Evidence.Test.IsExecutedConfirmed() {
		t.Fatalf("expected QualityFailed with ExecutedConfirmed=false, got quality=%s test=%+v", stZ.QualityStatus, stZ.Evidence.Test)
	}
}

func assertReason(t *testing.T, eng *Engine, st state.TaskState, event, code, summary string, hasAttempt bool) {
	t.Helper()
	taskDir := eng.TaskDir(st.TaskID)
	events, err := state.ReadEventsSince(taskDir, st.TransitionSeq-1)
	if err != nil || len(events) != 1 {
		t.Fatalf("read last event: %v, %v", events, err)
	}
	ev := events[0]
	if ev.Event != event || ev.ReasonCode != code || ev.TransitionSeq != st.TransitionSeq ||
		!strings.HasPrefix(ev.Summary, summary) || ev.TaskStatus != st.TaskStatus || presentation.ReasonText(code) == "" {
		t.Fatalf("unexpected event: %+v", ev)
	}
	persisted, err := state.Load(taskDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, attempt := range persisted.StageHistory {
		if attempt.TransitionSeq == ev.TransitionSeq && attempt.ReasonCode == code {
			if !hasAttempt || !strings.HasPrefix(attempt.Summary, summary) {
				t.Fatalf("unexpected attempt: %+v", attempt)
			}
			return
		}
	}
	if hasAttempt {
		t.Fatal("diagnostic missing from persisted attempt")
	}
}

func TestDesignFailureReasonDistinguishesEmptyAndExecutionError(t *testing.T) {
	origRepo, baseSHA, cfg := setupEngineEnv(t)
	tests := []struct {
		name    string
		runErr  error
		code    string
		summary string
	}{
		{name: "empty", code: state.ReasonDesignOutputEmpty, summary: "design output is empty"},
		{name: "external", runErr: errors.New("backend <failure>"), code: state.ReasonStageExecutionFailed, summary: "backend <failure>"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dev := standardDevProvider(func(provider.RunRequest, int) (string, error) { return "", tc.runErr })
			eng := newTestEngine(cfg, dev, standardRevProvider(nil))
			_, err := eng.Init(InitRequest{
				TaskID: tc.name, OrigRepo: origRepo, BaseSHA: baseSHA, Goal: "Test design diagnosis",
				Template: "feature", EnableDesignStage: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			st, err := eng.Run(context.Background(), tc.name)
			if err == nil || st.TaskStatus != state.TaskWaitingUser {
				t.Fatalf("expected blocked design, got %s, %v", st.TaskStatus, err)
			}
			assertReason(t, eng, st, "stage_failed", tc.code, tc.summary, true)
		})
	}
}

func TestTaskLockContentionFailClosedLeavesStateUntouched(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA, cfg := setupEngineEnv(t)
	eng := newTestEngine(cfg, standardDevProvider(nil), standardRevProvider(nil))
	if _, err := eng.Init(InitRequest{
		TaskID:   "T-LOCK",
		OrigRepo: origRepo,
		BaseSHA:  baseSHA,
		Template: "bug",
		Goal:     "lock test",
		TestCmd:  fastPlainTestCmd,
	}); err != nil {
		t.Fatal(err)
	}

	taskDir := eng.TaskDir("T-LOCK")
	stateBefore, _ := os.ReadFile(state.StatePath(taskDir))
	eventsBefore, _ := os.ReadFile(state.EventsPath(taskDir))

	// Hold exclusive flock externally (simulating another active CLI command).
	lock, err := AcquireTaskLock(taskDir, "run", "boot-1", time.Now())
	if err != nil {
		t.Fatalf("AcquireTaskLock: %v", err)
	}
	defer func() { _ = lock.Release() }()

	st, runErr := eng.Run(context.Background(), "T-LOCK")
	var ee *EngineError
	if !errors.As(runErr, &ee) || ee.Code != CodeTaskLocked || ExitCode(st, runErr) != 2 {
		t.Fatalf("expected TASK_LOCKED with exit 2, got err=%v exit=%d", runErr, ExitCode(st, runErr))
	}

	// Verify state.json and events.jsonl are byte-for-byte untouched on lock conflict (Q-001).
	stateAfter, _ := os.ReadFile(state.StatePath(taskDir))
	eventsAfter, _ := os.ReadFile(state.EventsPath(taskDir))
	if string(stateAfter) != string(stateBefore) || string(eventsAfter) != string(eventsBefore) {
		t.Fatalf("lock contention must never modify state.json or events.jsonl")
	}

	// Verify Release does NOT unlink task.lock and lock metadata JSON preserves boot_id.
	if err := lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if lockRaw, err := os.ReadFile(LockPath(taskDir)); err != nil || !strings.Contains(string(lockRaw), `"boot_id"`) {
		t.Fatalf("task.lock must remain with boot_id metadata after Release: %q, err=%v", string(lockRaw), err)
	}
}

func TestParseTestEvidenceParsers(t *testing.T) {
	cases := []struct {
		name      string
		log       string
		regex     string
		wantOK    bool
		wantCount *int
	}{
		{
			name:      "go test json pass",
			log:       `{"Action":"run","Package":"p","Test":"TestA"}` + "\n" + `{"Action":"pass","Package":"p","Test":"TestA"}` + "\n",
			wantOK:    true,
			wantCount: intPtr(1),
		},
		{
			name:      "go test json zero tests",
			log:       `{"Action":"pass","Package":"p"}` + "\n",
			wantOK:    false,
			wantCount: intPtr(0),
		},
		{
			name:      "go test verbose pass",
			log:       "=== RUN   TestOne\n--- PASS: TestOne (0.00s)\nPASS\nok  sample 0.01s\n",
			wantOK:    true,
			wantCount: intPtr(1),
		},
		{
			name:      "go test plain ok pkg (Q-003)",
			log:       "?   \tsample/empty\t[no test files]\nok  \tsample/core\t0.123s\n",
			wantOK:    true,
			wantCount: nil,
		},
		{
			name:      "go test plain no tests to run",
			log:       "testing: warning: no tests to run\nPASS\nok  \tsample/core\t0.010s [no tests to run]\n",
			wantOK:    false,
			wantCount: intPtr(0),
		},
		{
			name:      "pytest pass",
			log:       "collected 4 items\n==== 4 passed in 0.15s ====\n",
			wantOK:    true,
			wantCount: intPtr(4),
		},
		{
			name:      "pytest zero",
			log:       "collected 0 items\n==== no tests ran in 0.01s ====\n",
			wantOK:    false,
			wantCount: intPtr(0),
		},
		{
			name:      "jest vitest pass with ANSI",
			log:       "\x1b[32mTests:       3 passed, 3 total\x1b[0m\n",
			wantOK:    true,
			wantCount: intPtr(3),
		},
		{
			name:      "custom regex match",
			log:       "ALL 12 CHECKS GREEN\n",
			regex:     `ALL \d+ CHECKS GREEN`,
			wantOK:    true,
			wantCount: nil,
		},
		{
			name:      "unrecognized output fails closed",
			log:       "done.\n",
			wantOK:    false,
			wantCount: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ParseTestEvidence(tc.log, tc.regex)
			if err != nil {
				t.Fatalf("ParseTestEvidence: %v", err)
			}
			if res.ExecutedConfirmed != tc.wantOK {
				t.Errorf("ExecutedConfirmed = %v, want %v (rule=%s detail=%s)", res.ExecutedConfirmed, tc.wantOK, res.RuleUsed, res.Detail)
			}
			if (res.ExecutedCount == nil) != (tc.wantCount == nil) {
				t.Errorf("ExecutedCount = %v, want %v", res.ExecutedCount, tc.wantCount)
			} else if res.ExecutedCount != nil && *res.ExecutedCount != *tc.wantCount {
				t.Errorf("*ExecutedCount = %d, want %d", *res.ExecutedCount, *tc.wantCount)
			}
		})
	}
}

func intPtr(v int) *int { return &v }

func TestReReviewReceivesPriorBlockingFindingsAndDesignAdvisories(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA, cfg := setupEngineEnv(t)
	cfg.StageTimeouts = map[string]int{
		state.StageDesignReview: 12,
		state.StageDev:          25,
	}
	cfg.StageEfforts = map[string]string{
		state.StageDesignReview: "low",
		state.StageReview:       "medium",
	}
	cfg.DevProvider.Effort = "high"
	cfg.ReviewProvider.MaxBudgetUSD = 1.25

	var (
		mu                   sync.Mutex
		designV2Prompt       string
		designReviewV2Prompt string
		designReviewV2Budget provider.AttemptBudget
		designReviewDeadline time.Duration
		devV2Prompt          string
		devV2Budget          provider.AttemptBudget
		codeReviewV3Prompt   string
		codeReviewV3Budget   provider.AttemptBudget
	)

	devProv := &fakeProvider{
		name: "codex",
		caps: provider.RoleCapabilities{CanWriteWorkspace: true, CanReadOnlyReview: true, SupportsEffort: true},
		runFn: func(ctx context.Context, req provider.RunRequest, call int) (provider.RunResult, error) {
			id := provider.ModelIdentity{CLI: "codex", Version: "1.0.0", ActualModel: "codex-model", RawModel: "codex-model", MetadataSource: "fake_meta"}
			switch call {
			case 1:
				return provider.RunResult{Identity: id, OutputText: "# Design v1\n"}, nil
			case 2:
				mu.Lock()
				designV2Prompt = req.Prompt
				mu.Unlock()
				return provider.RunResult{Identity: id, OutputText: "# Design v2\nFixed D-001.\n"}, nil
			case 3:
				mu.Lock()
				devV2Prompt = req.Prompt
				devV2Budget = req.Budget
				mu.Unlock()
				if err := os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("package sample\n\nfunc Div(a, b int) int {\n\tif b == 0 {\n\t\treturn 0\n\t}\n\treturn a / b\n}\n"), 0o644); err != nil {
					return provider.RunResult{}, err
				}
				return provider.RunResult{Identity: id, OutputText: "## 1. 实现目标及对应验收项\nv1\n## 2. 变更文件清单与修改意图\ncalc.go\n## 3. 关键实现假设及适用约束\nnone\n## 4. 待核查的边界条件\nb==0\n## 5. 已知问题及未解决风险\nnone\n"}, nil
			default:
				if err := os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("package sample\n\n// Div divides a by b safely.\nfunc Div(a, b int) int {\n\tif b == 0 {\n\t\treturn 0\n\t}\n\treturn a / b\n}\n"), 0o644); err != nil {
					return provider.RunResult{}, err
				}
				return provider.RunResult{Identity: id, OutputText: "## 1. 实现目标及对应验收项\nv2\n## 2. 变更文件清单与修改意图\ncalc.go\n## 3. 关键实现假设及适用约束\nnone\n## 4. 待核查的边界条件\nb==0\n## 5. 已知问题及未解决风险\nnone\n"}, nil
			}
		},
	}

	revProv := &fakeProvider{
		name: "claude",
		caps: provider.RoleCapabilities{CanReadOnlyReview: true, SupportsMaxBudgetUSD: true, SupportsEffort: true},
		runFn: func(ctx context.Context, req provider.RunRequest, call int) (provider.RunResult, error) {
			id := provider.ModelIdentity{CLI: "claude", Version: "1.0.0", ActualModel: "claude-model", RawModel: "claude-model", MetadataSource: "fake_meta"}
			switch call {
			case 1:
				// Design review v1: 1 HIGH + 1 MEDIUM
				hash := extractDesignHashFromPrompt(t, req.Prompt)
				out := fmt.Sprintf(`{"reviewer_model":"claude-model","design_hash":%q,"summary":"needs fix","findings":[`+
					`{"id":"D-001","severity":"HIGH","location":{"file":"v1/design.md","section":"## 接口契约与状态变更","paragraph":"1"},"claim":"design-v1-blocking-claim","evidence":"missing contract","suggestion":"add contract","status":"OPEN"},`+
					`{"id":"D-002","severity":"MEDIUM","location":{"file":"v1/design.md","section":"## 总体架构与数据流","paragraph":"1"},"claim":"design-v1-medium-advisory","evidence":"boundary test","suggestion":"update boundary test","status":"OPEN"}`+
					`]}`, hash)
				return provider.RunResult{Identity: id, OutputText: out}, nil
			case 2:
				// Design review v2: must see D-001 prior context; pass with 1 MEDIUM for dev stage
				dl, _ := ctx.Deadline()
				mu.Lock()
				designReviewV2Prompt = req.Prompt
				designReviewV2Budget = req.Budget
				designReviewDeadline = time.Until(dl)
				mu.Unlock()
				hash := extractDesignHashFromPrompt(t, req.Prompt)
				out := fmt.Sprintf(`{"reviewer_model":"claude-model","design_hash":%q,"summary":"passed with advisory","findings":[`+
					`{"id":"D-003","severity":"MEDIUM","location":{"file":"v2/design.md","section":"## 验收映射与测试策略","paragraph":"1"},"claim":"dev-stage-medium-advisory","evidence":"note for dev","suggestion":"remember test","status":"OPEN"}`+
					`]}`, hash)
				return provider.RunResult{Identity: id, OutputText: out}, nil
			case 3:
				// Code review v2: 1 HIGH
				sha := extractCheckpointFromPrompt(t, req.Prompt)
				out := fmt.Sprintf(`{"reviewer_model":"claude-model","checkpoint_sha":%q,"summary":"code needs fix","findings":[`+
					`{"id":"F-001","severity":"HIGH","location":{"file":"calc.go","line":3},"claim":"code-v2-blocking-claim","evidence":"missing doc","suggestion":"add comment","status":"OPEN"}`+
					`]}`, sha)
				return provider.RunResult{Identity: id, OutputText: out}, nil
			default:
				// Code review v3: must see F-001 prior context
				mu.Lock()
				codeReviewV3Prompt = req.Prompt
				codeReviewV3Budget = req.Budget
				mu.Unlock()
				sha := extractCheckpointFromPrompt(t, req.Prompt)
				out := fmt.Sprintf(`{"reviewer_model":"claude-model","checkpoint_sha":%q,"summary":"passed","findings":[]}`, sha)
				return provider.RunResult{Identity: id, OutputText: out}, nil
			}
		},
	}

	eng := New(cfg, devProv, revProv, func(o *Options) { o.SkipConfigReload = true })
	st, err := eng.Init(InitRequest{
		TaskID:            "task-delta-rereview",
		OrigRepo:          origRepo,
		BaseSHA:           baseSHA,
		Template:          "feature",
		EnableDesignStage: true,
		Goal:              "Add safe division",
		TestCmd:           fastVerboseTestCmd,
	})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	st, err = eng.Run(context.Background(), st.TaskID)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if st.TaskStatus != state.TaskCompleted || st.QualityStatus != state.QualityPassed {
		t.Fatalf("unexpected final status: task=%s quality=%s", st.TaskStatus, st.QualityStatus)
	}

	if !strings.Contains(designV2Prompt, "design-v1-blocking-claim") || !strings.Contains(designV2Prompt, "design-v1-medium-advisory") {
		t.Fatalf("design v2 prompt should include prior HIGH and MEDIUM findings:\n%s", designV2Prompt)
	}
	if !strings.Contains(designReviewV2Prompt, "design-v1-blocking-claim") || !strings.Contains(designReviewV2Prompt, "收敛复审纪律") {
		t.Fatalf("design-review v2 prompt lost prior blocking findings after version bump:\n%s", designReviewV2Prompt)
	}
	if designReviewV2Budget.Effort != "low" || designReviewV2Budget.MaxBudgetUSD != 1.25 {
		t.Fatalf("design-review v2 budget mismatch: %+v", designReviewV2Budget)
	}
	if designReviewDeadline <= 0 || designReviewDeadline > 13*time.Second {
		t.Fatalf("design-review stage timeout not applied, remaining=%v", designReviewDeadline)
	}
	if !strings.Contains(devV2Prompt, "dev-stage-medium-advisory") {
		t.Fatalf("dev prompt should carry design review MEDIUM advisories:\n%s", devV2Prompt)
	}
	if devV2Budget.Effort != "high" {
		t.Fatalf("dev budget effort = %q, want high", devV2Budget.Effort)
	}
	if !strings.Contains(codeReviewV3Prompt, "code-v2-blocking-claim") || !strings.Contains(codeReviewV3Prompt, "收敛复审纪律") {
		t.Fatalf("code-review v3 prompt lost prior blocking findings after version bump:\n%s", codeReviewV3Prompt)
	}
	if codeReviewV3Budget.Effort != "medium" || codeReviewV3Budget.MaxBudgetUSD != 1.25 {
		t.Fatalf("code-review v3 budget mismatch: %+v", codeReviewV3Budget)
	}
}

func TestTaskTokenAndCostBudgetExhaustion(t *testing.T) {
	t.Parallel()
	t.Run("token budget exhausted", func(t *testing.T) {
		origRepo, baseSHA, cfg := setupEngineEnv(t)
		cfg.MaxTaskTokens = 1000

		tok := int64(1200)
		devProv := &fakeProvider{
			name: "codex",
			caps: provider.RoleCapabilities{CanWriteWorkspace: true, CanReadOnlyReview: true},
			runFn: func(ctx context.Context, req provider.RunRequest, call int) (provider.RunResult, error) {
				id := provider.ModelIdentity{CLI: "codex", Version: "1.0.0", ActualModel: "codex-model", RawModel: "codex-model", MetadataSource: "fake_meta"}
				return provider.RunResult{
					Identity:   id,
					OutputText: "# Design v1\n",
					Usage:      provider.Usage{TokensUsed: &tok},
				}, nil
			},
		}
		revProv := &fakeProvider{
			name: "claude",
			caps: provider.RoleCapabilities{CanReadOnlyReview: true},
			runFn: func(ctx context.Context, req provider.RunRequest, call int) (provider.RunResult, error) {
				t.Fatalf("reviewer must not be invoked after token budget is exhausted")
				return provider.RunResult{}, nil
			},
		}

		eng := New(cfg, devProv, revProv, func(o *Options) { o.SkipConfigReload = true })
		st, err := eng.Init(InitRequest{
			TaskID:            "task-token-cap",
			OrigRepo:          origRepo,
			BaseSHA:           baseSHA,
			Template:          "feature",
			EnableDesignStage: true,
			Goal:              "Check token cap",
			TestCmd:           fastVerboseTestCmd,
		})
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
		st, err = eng.Run(context.Background(), st.TaskID)
		var ee *EngineError
		if !errors.As(err, &ee) || ee.Code != CodeBudgetExhausted {
			t.Fatalf("expected CodeBudgetExhausted on token budget exhaustion, got %v", err)
		}
		if st.TaskStatus != state.TaskWaitingUser {
			t.Fatalf("TaskStatus = %s, want WAITING_USER", st.TaskStatus)
		}
		// 2 probes + 1 design = 3 calls; design-review must be blocked before consuming call #4.
		if st.AgentCallsUsed != 3 {
			t.Fatalf("AgentCallsUsed = %d, want 3 (no call consumed on budget block)", st.AgentCallsUsed)
		}
	})

	t.Run("cost budget exhausted before revision", func(t *testing.T) {
		origRepo, baseSHA, cfg := setupEngineEnv(t)
		cfg.MaxTaskCostUSD = 1.0

		cost := 1.25
		devProv := &fakeProvider{
			name: "codex",
			caps: provider.RoleCapabilities{CanWriteWorkspace: true, CanReadOnlyReview: true},
			runFn: func(ctx context.Context, req provider.RunRequest, call int) (provider.RunResult, error) {
				if call > 1 {
					t.Fatalf("design revision must not run after cost budget is exhausted")
				}
				id := provider.ModelIdentity{CLI: "codex", Version: "1.0.0", ActualModel: "codex-model", RawModel: "codex-model", MetadataSource: "fake_meta"}
				return provider.RunResult{Identity: id, OutputText: "# Design v1\n"}, nil
			},
		}
		revProv := &fakeProvider{
			name: "claude",
			caps: provider.RoleCapabilities{CanReadOnlyReview: true},
			runFn: func(ctx context.Context, req provider.RunRequest, call int) (provider.RunResult, error) {
				id := provider.ModelIdentity{CLI: "claude", Version: "1.0.0", ActualModel: "claude-model", RawModel: "claude-model", MetadataSource: "fake_meta"}
				hash := extractDesignHashFromPrompt(t, req.Prompt)
				out := fmt.Sprintf(`{"reviewer_model":"claude-model","design_hash":%q,"summary":"needs fix","findings":[{"id":"D-001","severity":"HIGH","location":{"file":"v1/design.md","section":"## 目标与非目标","paragraph":"1"},"claim":"gap","evidence":"e","suggestion":"s","status":"OPEN"}]}`, hash)
				return provider.RunResult{
					Identity:   id,
					OutputText: out,
					Usage:      provider.Usage{CostUSD: &cost},
				}, nil
			},
		}

		eng := New(cfg, devProv, revProv, func(o *Options) { o.SkipConfigReload = true })
		st, err := eng.Init(InitRequest{
			TaskID:            "task-cost-cap",
			OrigRepo:          origRepo,
			BaseSHA:           baseSHA,
			Template:          "feature",
			EnableDesignStage: true,
			Goal:              "Check cost cap",
			TestCmd:           fastVerboseTestCmd,
		})
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
		st, err = eng.Run(context.Background(), st.TaskID)
		var ee *EngineError
		if !errors.As(err, &ee) || ee.Code != CodeBudgetExhausted {
			t.Fatalf("expected CodeBudgetExhausted on cost budget exhaustion, got %v", err)
		}
		if st.TaskStatus != state.TaskWaitingUser || st.DesignRevisionCount != 0 {
			t.Fatalf("unexpected state after cost block: status=%s design_revisions=%d", st.TaskStatus, st.DesignRevisionCount)
		}
	})
}
func TestTransitionCallsSpecifyReason(t *testing.T) {
	files := []string{"workflow.go", "engine.go", "resume.go", "hooks.go", "delivery.go"}
	fset := token.NewFileSet()
	for _, file := range files {
		src, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(src, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			method, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || method.Sel.Name != "commitState" {
				return true
			}
			if len(call.Args) != 6 {
				t.Errorf("%s: transition call must include a reason code", fset.Position(call.Pos()))
				return true
			}
			if literal, ok := call.Args[3].(*ast.BasicLit); ok && literal.Value == `""` {
				t.Errorf("%s: transition reason code is empty", fset.Position(call.Pos()))
			}
			return true
		})
	}
}
