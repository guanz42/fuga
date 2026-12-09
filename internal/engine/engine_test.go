package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"fuga/internal/config"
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

func setupEngineEnv(t *testing.T) (origRepo, baseSHA string, cfg config.Config) {
	t.Helper()
	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	origRepo = filepath.Join(base, "orig-repo")
	tmpDir := filepath.Join(base, "tmpdir")
	for _, d := range []string{homeDir, origRepo, tmpDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("TMPDIR", tmpDir)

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

var (
	promptSHAExtractRe  = regexp.MustCompile("目标 Checkpoint SHA`?：?\\s*`([0-9a-f]{40})`")
	promptHashExtractRe = regexp.MustCompile("目标 Design Hash（SHA-256）\\*\\*：`([0-9a-f]{64})`")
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
		TestCmd:         "go test -v ./...",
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
		TestCmd:           "go test ./...",
	}); err != nil {
		t.Fatalf("Init pause: %v", err)
	}
	st2, err := eng2.Run(context.Background(), "T-FEAT-PAUSE")
	if err != nil {
		t.Fatalf("Run pause returned err: %v", err)
	}
	if st2.TaskStatus != state.TaskWaitingUser || !st2.CompletedStages[state.StageDesignReview] || st2.CompletedStages[state.StageDev] {
		t.Fatalf("expected WAITING_USER after design-review before dev, got status=%s completed=%v", st2.TaskStatus, st2.CompletedStages)
	}
}

func TestBoundedRevisionsZeroAndTwoAndBudgetExhaustion(t *testing.T) {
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
	if _, err := eng.Init(InitRequest{TaskID: "T-CAP-2", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "cap2", TestCmd: "go test ./..."}); err != nil {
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
	if _, err := eng0.Init(InitRequest{TaskID: "T-CAP-0", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "cap0", TestCmd: "go test ./..."}); err != nil {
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
	if _, err := engB.Init(InitRequest{TaskID: "T-BUDGET", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "budget", TestCmd: "go test ./..."}); err != nil {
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
	if _, err := eng.Init(InitRequest{TaskID: "T-TAMPER-CODE", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "code tamper", TestCmd: "go test ./..."}); err != nil {
		t.Fatal(err)
	}
	st, err := eng.Run(context.Background(), "T-TAMPER-CODE")
	var ee *EngineError
	if !errors.As(err, &ee) || ee.Code != CodeTamperDetected {
		t.Fatalf("expected CodeTamperDetected, got %v", err)
	}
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
	if _, err := engD.Init(InitRequest{TaskID: "T-TAMPER-DES", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "feature", EnableDesignStage: true, Goal: "design tamper", TestCmd: "go test ./..."}); err != nil {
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
	if _, err := engDrift.Init(InitRequest{TaskID: "T-DRIFT", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "drift", TestCmd: "go test ./..."}); err != nil {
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
	if stZ.QualityStatus != state.QualityFailed || stZ.Evidence.Test == nil || stZ.Evidence.Test.IsExecutedConfirmed() {
		t.Fatalf("expected QualityFailed with ExecutedConfirmed=false, got quality=%s test=%+v", stZ.QualityStatus, stZ.Evidence.Test)
	}
}

func TestTaskLockContentionFailClosedLeavesStateUntouched(t *testing.T) {
	origRepo, baseSHA, cfg := setupEngineEnv(t)
	eng := newTestEngine(cfg, standardDevProvider(nil), standardRevProvider(nil))
	if _, err := eng.Init(InitRequest{
		TaskID:   "T-LOCK",
		OrigRepo: origRepo,
		BaseSHA:  baseSHA,
		Template: "bug",
		Goal:     "lock test",
		TestCmd:  "go test ./...",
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

	// Verify Release does NOT unlink task.lock.
	if err := lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, err := os.Stat(LockPath(taskDir)); err != nil {
		t.Fatalf("task.lock must never be unlinked on Release: %v", err)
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

// Verify JSON marshaling of LockMetadata stays stable.
func TestLockMetadataJSON(t *testing.T) {
	b, err := json.Marshal(LockMetadata{PID: 42, Command: "run", StartedAt: "2026-12-05T10:00:00+08:00", BootID: "boot-1"})
	if err != nil || !strings.Contains(string(b), `"boot_id":"boot-1"`) {
		t.Fatalf("unexpected LockMetadata JSON: %s err=%v", string(b), err)
	}
}
