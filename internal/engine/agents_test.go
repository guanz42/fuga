package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"fuga/internal/config"
	"fuga/internal/provider"
	"fuga/internal/state"
)

func TestIndependentDesignAdmissionAndExecution(t *testing.T) {
	t.Parallel()
	repo, sha, cfg := setupEngineEnv(t)
	cfg.StageAgents = map[string]config.ProviderConfig{
		"design":        {CLI: "pi", Provider: "local", Model: "architect", Effort: "high"},
		"design-review": {CLI: "codex", Model: "design-check", Effort: "low", Sandbox: "read-only"},
		"dev":           {CLI: "codex", Model: "gpt-6.2-sol"},
		"review":        {CLI: "claude", Model: "deepseek-v4.1-flash"},
	}
	e, err := NewConfigured(cfg, func(o *Options) { o.BootID = func() (string, error) { return "test", nil } })
	if err != nil {
		t.Fatal(err)
	}
	if e.designProv.Name() != "pi" || e.designRevProv.Name() != "codex" || e.devProv.Name() != "codex" || e.revProv.Name() != "claude" {
		t.Fatal("wrong configured adapters")
	}
	e.devProv = standardDevProvider(func(req provider.RunRequest, _ int) (string, error) {
		if req.RequestedModel != "gpt-6.2-sol" {
			t.Fatal("wrong dev request")
		}
		return "fixed", os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("package sample\nfunc Div(a,b int) int { if b==0{return 0}; return a/b }\n"), 0644)
	})
	e.revProv = standardRevProvider(func(req provider.RunRequest, _ int) (string, error) {
		if req.RequestedModel != "deepseek-v4.1-flash" {
			t.Fatal("wrong review request")
		}
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), false), nil
	})
	design := func(stage string) *fakeProvider {
		p := cfg.StageProvider(stage)
		id := provider.ModelIdentity{CLI: p.CLI, ActualModel: p.Model, MetadataSource: "fake"}
		return &fakeProvider{name: p.CLI, caps: provider.RoleCapabilities{CanWriteWorkspace: stage == "design", CanReadOnlyReview: stage == "design-review"},
			probeFn: func(_ context.Context, r provider.ProbeRequest) (provider.ModelIdentity, error) {
				if r.RequestedModel != p.Model {
					t.Fatal("incorrect probe")
				}
				return id, nil
			},
			runFn: func(_ context.Context, r provider.RunRequest, _ int) (provider.RunResult, error) {
				if r.RequestedModel != p.Model || r.Budget.Effort != p.Effort {
					t.Fatal("crossed stage config")
				}
				text := "# Design\nReturn zero on division by zero."
				if stage == "design-review" {
					text = makeDesignReviewJSON(p.Model, extractDesignHashFromPrompt(t, r.Prompt), "v1/design.md", false)
				}
				return provider.RunResult{Identity: id, OutputText: text}, nil
			}}
	}
	e.designProv, e.designRevProv = design("design"), design("design-review")
	ctx := context.Background()
	const task = "independent"
	if _, err := e.Init(InitRequest{TaskID: task, OrigRepo: repo, BaseSHA: sha, Template: "feature", EnableDesignStage: true, PauseAfterDesign: true, Goal: "safe division", TestCmd: fastVerboseTestCmd}); err != nil {
		t.Fatal(err)
	}
	st, err := e.Run(ctx, task)
	if err != nil || st.TaskStatus != state.TaskWaitingUser || st.AgentCallsUsed != 6 || st.Models.Design.ActualModel != "architect" || st.Models.DesignReview.ActualModel != "design-check" {
		t.Fatalf("admission: %v %s %d %+v", err, st.TaskStatus, st.AgentCallsUsed, st.Models)
	}
	before := cfg.StageAgents["design"]
	for _, change := range []config.ProviderConfig{{CLI: "pi", Model: "architect", Provider: "changed"}, {CLI: "pi", Model: "other", Provider: "local"}} {
		cfg.StageAgents["design"] = change
		if _, err := e.Resume(ctx, task, ""); !errors.Is(err, provider.ErrModelIdentityDrifted) {
			t.Fatalf("undetected design drift: %v", err)
		}
	}
	cfg.StageAgents["design"] = before
	st, err = e.Resume(ctx, task, "")
	if err != nil || st.TaskStatus != state.TaskCompleted || st.AgentCallsUsed != 8 {
		t.Fatalf("resume: %v %s %d", err, st.TaskStatus, st.AgentCallsUsed)
	}
}
