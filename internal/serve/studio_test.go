package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/provider"
	"fuga/internal/state"
)

func TestPairingManagerSingleUseLockoutExpiryAndLogin(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	pm := NewPairingManager()
	pm.now = func() time.Time { return now }

	pin, exp, err := pm.Issue(0)
	if err != nil || len(pin) != 6 || !exp.After(now) {
		t.Fatalf("Issue: pin=%q exp=%v err=%v", pin, exp, err)
	}
	// 5 wrong attempts burn the active PIN.
	for i := 0; i < maxPairPINFailures; i++ {
		if pm.Consume("000000") && pin != "000000" {
			t.Fatal("wrong PIN must not validate")
		}
	}
	if pm.Consume(pin) {
		t.Fatal("PIN must be burned after max failed attempts")
	}

	// Expiry check.
	pin2, _, _ := pm.Issue(0)
	now = now.Add(defaultPairPINTTL + time.Second)
	if pm.Consume(pin2) {
		t.Fatal("expired PIN must not validate")
	}

	// Full HTTP /login with valid 6-digit PIN issues 30-day session cookie and burns PIN on first use.
	runsRoot := setupRunsRoot(t)
	auth, err := NewAuthPolicy(false, "0123456789abcdef-secret-token")
	if err != nil {
		t.Fatal(err)
	}
	hm := NewHandoffManager(auth.Token, true)
	srv, err := New(Options{
		RunsRoot:       runsRoot,
		ServeStatePath: filepath.Join(filepath.Dir(runsRoot), "serve-state.json"),
		Auth:           auth,
		Handoff:        hm,
	})
	if err != nil {
		t.Fatal(err)
	}
	pin3, _, err := srv.Pairing().Issue(0)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Public PWA assets (/manifest.webmanifest and /static/icon.svg) are reachable without auth on non-loopback.
	for _, pub := range []string{"/manifest.webmanifest", "/static/icon.svg", "/static/app.css"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, pub, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("public asset %s returned %d, want 200", pub, rec.Code)
		}
	}

	// Root handoff link unlocks "/" directly.
	rootURL := hm.BuildRootURL("https://fuga.tailnet.ts.net", "feishu", "ou_1")
	recRoot := httptest.NewRecorder()
	h.ServeHTTP(recRoot, httptest.NewRequest(http.MethodGet, strings.TrimPrefix(rootURL, "https://fuga.tailnet.ts.net"), nil))
	if recRoot.Code != http.StatusOK || !strings.Contains(recRoot.Body.String(), `"/"`) {
		t.Fatalf("root handoff failed: code=%d body=%s", recRoot.Code, recRoot.Body.String())
	}

	// Login via 6-digit PIN.
	getLogin := httptest.NewRequest(http.MethodGet, "/login", nil)
	getLogin.Host = "box.tailnet.ts.net"
	recGet := httptest.NewRecorder()
	h.ServeHTTP(recGet, getLogin)
	var csrf *http.Cookie
	for _, c := range recGet.Result().Cookies() {
		if c.Name == csrfCookieName {
			csrf = c
		}
	}
	postLogin := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("csrf_token="+auth.CSRFToken+"&token="+pin3+"&next=/new"))
	postLogin.Host = "box.tailnet.ts.net"
	postLogin.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postLogin.Header.Set("Origin", "http://box.tailnet.ts.net")
	postLogin.AddCookie(csrf)
	recPost := httptest.NewRecorder()
	h.ServeHTTP(recPost, postLogin)
	if recPost.Code != http.StatusSeeOther || recPost.Header().Get("Location") != "/new" {
		t.Fatalf("PIN login status=%d loc=%q", recPost.Code, recPost.Header().Get("Location"))
	}
	if srv.Pairing().Consume(pin3) {
		t.Fatal("PIN must be single-use after successful login")
	}
}

func TestWebStudioDraftLifecycleDesignCopilotAndSteerAPI(t *testing.T) {
	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	sysTmp := filepath.Join(base, "systmp")
	runsRoot := filepath.Join(base, "runs")
	studioDir := filepath.Join(base, "discussions")
	for _, d := range []string{homeDir, sysTmp, runsRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("TMPDIR", sysTmp)

	origRepo, _ := initGitRepo(t, base)
	// Add go.mod so DetectDefaultTestCmd automatically populates "go test ./...".
	if err := os.WriteFile(filepath.Join(origRepo, "go.mod"), []byte("module example.com/demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitIn := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = origRepo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	runGitIn("add", "go.mod")
	runGitIn("commit", "-m", "add go.mod")

	cfg := config.Default()
	cfg.RunsRoot = runsRoot
	cfg.Remote.AllowedRepos = map[string]string{"demo": origRepo}
	cfg.Remote.Discussion.Enabled = true

	jobs := NewJobManager()
	defer func() { _ = jobs.CancelAllAndWait(2 * time.Second) }()

	factory := func(c config.Config) (*engine.Engine, error) {
		dev := &blockingFakeProvider{name: "codex", role: provider.RoleDev, model: "dev-m"}
		rev := &blockingFakeProvider{name: "claude", role: provider.RoleReview, model: "rev-m"}
		return engine.New(c, dev, rev), nil
	}
	actions := NewActionService(cfg, runsRoot, factory, jobs)
	hub := NewTaskEventHub()
	studio, err := NewDiscussionService(studioDir, cfg, actions, hub)
	if err != nil {
		t.Fatalf("NewDiscussionService: %v", err)
	}
	defer studio.Close()

	studio.analyze = func(_ context.Context, _ config.DiscussionProviderConfig, _ provider.RunRequest, in engine.DiscussionInput, probe bool) (engine.RequirementAnalysis, provider.RunResult, bool, error) {
		res := provider.RunResult{Identity: provider.ModelIdentity{CLI: "claude", ActualModel: "sonnet-4-6"}}
		if probe {
			return engine.RequirementAnalysis{}, res, true, nil
		}
		if in.Design != nil {
			return engine.RequirementAnalysis{
				Reply:         "建议将接口超时收敛到 5 秒。",
				SuggestedNote: "将 HTTP 客户端默认超时调整为 5s 并补充单测",
			}, res, true, nil
		}
		return engine.RequirementAnalysis{
			Kind:  "draft",
			Reply: "已结合仓库整理需求草稿。",
			Draft: &engine.RequirementDraft{
				Title:      "移动端 PWA 升级",
				Mode:       "feature_design_pause",
				Goal:       "实现独立移动端工作台与静默门铃",
				Scope:      []string{"internal/serve", "cmd/fuga"},
				Acceptance: []string{"支持 6 位配对码免令牌登录"},
			},
		}, res, true, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go studio.Run(ctx)

	srv, err := New(Options{
		RunsRoot:       runsRoot,
		ServeStatePath: filepath.Join(base, "serve-state.json"),
		Actions:        actions,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetDiscussion(studio)
	h := srv.Handler()

	// 1. /api/bootstrap exposes repo with auto-detected default_test_cmd = "go test ./...".
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"go test ./..."`) {
		t.Fatalf("/api/bootstrap status=%d body=%s", rec.Code, rec.Body.String())
	}

	// GET /new renders the standalone Requirement Studio PWA page cleanly.
	recNew := httptest.NewRecorder()
	h.ServeHTTP(recNew, httptest.NewRequest(http.MethodGet, "/new", nil))
	if recNew.Code != http.StatusOK || !strings.Contains(recNew.Body.String(), "对话梳理需求") || !strings.Contains(recNew.Body.String(), "10秒极速直启") {
		t.Fatalf("GET /new status=%d body=%s", recNew.Code, recNew.Body.String())
	}

	// 2. Create conversational draft -> wait for READY -> confirm into disc-<id> task.
	createBody := bytes.NewBufferString(`{"repo_alias":"demo","message":"升级移动端工作台","mode":"design"}`)
	reqCreate := httptest.NewRequest(http.MethodPost, "/api/discussions", createBody)
	reqCreate.Host = "127.0.0.1:7788"
	reqCreate.Header.Set("Content-Type", "application/json")
	recCreate := httptest.NewRecorder()
	h.ServeHTTP(recCreate, reqCreate)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("POST /api/discussions status=%d body=%s", recCreate.Code, recCreate.Body.String())
	}
	var created StudioDraft
	if err := json.Unmarshal(recCreate.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Baseline.Command != "go test ./..." {
		t.Fatalf("expected auto-detected go test ./..., got %q", created.Baseline.Command)
	}

	var ready StudioDraft
	waitFor(t, func() bool {
		d, err := studio.GetDraft(created.ID)
		if err == nil && d != nil && d.Confirmable && d.Current != nil {
			ready = *d
			return true
		}
		return false
	}, 3*time.Second)

	confirmPayload, _ := json.Marshal(map[string]any{
		"version": ready.Current.Number,
		"digest":  ready.Current.DigestV,
	})
	reqConfirm := httptest.NewRequest(http.MethodPost, "/api/discussions/"+created.ID+"/confirm", bytes.NewReader(confirmPayload))
	reqConfirm.Host = "127.0.0.1:7788"
	reqConfirm.Header.Set("Content-Type", "application/json")
	recConfirm := httptest.NewRecorder()
	h.ServeHTTP(recConfirm, reqConfirm)
	if recConfirm.Code != http.StatusAccepted {
		t.Fatalf("POST /confirm status=%d body=%s", recConfirm.Code, recConfirm.Body.String())
	}

	taskID := "disc-" + created.ID
	waitFor(t, func() bool {
		_, err := state.Load(filepath.Join(runsRoot, taskID))
		return err == nil
	}, 3*time.Second)

	// Stop background fake resume cleanly before mutating task state for Design Co-pilot test.
	waitFor(t, func() bool { return jobs.IsActive(taskID) }, 2*time.Second)
	_ = actions.Cancel(taskID)
	waitFor(t, func() bool { return !jobs.IsActive(taskID) }, 3*time.Second)

	// 3. Prepare task in design-pause state and exercise Design Co-pilot + auto_stage suggested_note.
	taskDir := filepath.Join(runsRoot, taskID)
	st, err := state.Load(taskDir)
	if err != nil {
		t.Fatal(err)
	}
	designText := "# Design v1\nInitial plan\n"
	designHash := state.SHA256String(designText)
	if err := os.MkdirAll(filepath.Join(taskDir, "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "v1", "design.md"), []byte(designText), 0o644); err != nil {
		t.Fatal(err)
	}
	st.TaskStatus = state.TaskWaitingUser
	st.ProcessState = state.ProcessIdle
	st.EnableDesignStage = true
	st.PauseAfterDesign = true
	st.CurrentStage = state.StageDesignReview
	st.ActiveDesignPath = "v1/design.md"
	st.Hashes.DesignMD = designHash
	st.CompletedStages = map[string]bool{state.StageDesign: true, state.StageDesignReview: true}
	st.Evidence.DesignReview = &state.ReviewEvidence{AttemptID: "dr-1", Valid: true, TargetHash: designHash}
	if err := state.SaveAtomic(taskDir, st); err != nil {
		t.Fatal(err)
	}

	reqAsk := httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/design-copilot",
		bytes.NewBufferString(`{"question":"超时怎么设？","auto_stage":true}`))
	reqAsk.Host = "127.0.0.1:7788"
	reqAsk.Header.Set("Content-Type", "application/json")
	recAsk := httptest.NewRecorder()
	h.ServeHTTP(recAsk, reqAsk)
	if recAsk.Code != http.StatusAccepted {
		t.Fatalf("POST design-copilot status=%d body=%s", recAsk.Code, recAsk.Body.String())
	}

	waitFor(t, func() bool {
		sess, err := studio.GetDesignCopilot(taskID)
		return err == nil && len(sess.Turns) == 1 && len(sess.Notes) == 1
	}, 3*time.Second)

	// 4. Exercise /api/tasks/{id}/steer writing guidance.md without invalidating design.md.
	st.PauseAfterDesign = false
	st.CurrentStage = state.StageReview
	if err := state.SaveAtomic(taskDir, st); err != nil {
		t.Fatal(err)
	}
	reqSteer := httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/steer",
		bytes.NewBufferString(`{"guidance":"请用 sync.Mutex 保护 map 并发读写","grant_revision":true}`))
	reqSteer.Host = "127.0.0.1:7788"
	reqSteer.Header.Set("Content-Type", "application/json")
	recSteer := httptest.NewRecorder()
	h.ServeHTTP(recSteer, reqSteer)
	if recSteer.Code != http.StatusAccepted {
		t.Fatalf("POST /steer status=%d body=%s", recSteer.Code, recSteer.Body.String())
	}
	guidanceRaw, err := os.ReadFile(filepath.Join(taskDir, "guidance.md"))
	if err != nil || !strings.Contains(string(guidanceRaw), "sync.Mutex") {
		t.Fatalf("expected guidance.md written: err=%v body=%q", err, string(guidanceRaw))
	}
}
