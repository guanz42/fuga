package serve

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/provider"
	"fuga/internal/state"
)

func TestDiscussionTextToSingleTask(t *testing.T) {
	base := t.TempDir()
	for _, name := range []string{"home", "systmp", "runs"} {
		if err := os.Mkdir(filepath.Join(base, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("TMPDIR", filepath.Join(base, "systmp"))
	repo, sha := initGitRepo(t, base)
	cfg := config.Default()
	cfg.RunsRoot = filepath.Join(base, "runs")
	cfg.Remote.AllowedRepos = map[string]string{"demo": repo}
	cfg.Remote.Feishu = config.FeishuConfig{
		AppID: "app", AllowedOpenIDs: []string{"user"}, AllowedChatIDs: []string{"chat"},
		Discussion: config.DiscussionConfig{
			Enabled:      true,
			Provider:     config.DiscussionProviderConfig{CLI: "codex", Model: "gpt-6.2-astra", Effort: "medium"},
			ContextPaths: map[string][]string{"demo": {"app.txt"}},
		},
	}
	factoryCalls := 0
	factory := func(cfg config.Config) (*engine.Engine, error) {
		factoryCalls++
		dev := &blockingFakeProvider{name: "codex", role: provider.RoleDev, model: "dev"}
		rev := &blockingFakeProvider{name: "claude", role: provider.RoleReview, model: "review"}
		return engine.New(cfg, dev, rev), nil
	}
	actions := NewActionService(cfg, cfg.RunsRoot, factory, nil)
	watcher := NewWatcher(cfg.RunsRoot, filepath.Join(base, "watcher.json"), time.Second, nil, nil)
	messages := 0
	sender := func(_ context.Context, owner DiscussionOwner, _ DiscussionView, _ string) (DiscussionReceipt, error) {
		messages++
		return DiscussionReceipt{Message: fmt.Sprintf("message-%d", messages), Chat: owner.Chat}, nil
	}
	ctx := context.Background()
	root := filepath.Join(base, "discussions")
	svc, err := NewDiscussionService(root, cfg, actions, watcher, sender)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = actions.Jobs().CancelAllAndWait(10 * time.Second)
		svc.Close()
	})
	now := time.Now().Truncate(time.Millisecond)
	svc.now = func() time.Time { return now }
	o := DiscussionOwner{App: "app", Tenant: "tenant", User: "user", Chat: "chat"}
	dir := filepath.Join(root, discussionKey(o))
	load := func() discussionSnapshot {
		t.Helper()
		s, err := readDiscussion(dir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	advance := func(steps int) {
		t.Helper()
		for range steps {
			snap := load()
			item := svc.next(&snap)
			if item == nil {
				t.Fatal("expected pending discussion work")
			}
			svc.work(ctx, snap, item)
		}
	}
	apply := func(event, action string, d *Discussion, form map[string]string) error {
		t.Helper()
		a := DiscussionAction{Owner: o, Event: event, Message: "message-1", Action: action, Form: form}
		if d != nil {
			a.ID, a.Revision, a.Message = d.ID, d.Revision, d.CardID
			if d.Current != nil {
				a.Digest = d.Current.Digest()
			}
		}
		_, err := svc.Apply(a)
		return err
	}
	if err := svc.Entry(ctx, o); err != nil {
		t.Fatal(err)
	}
	if err := apply("start", "start", nil, map[string]string{"alias": "demo"}); err != nil {
		t.Fatal(err)
	}
	advance(3) // Initial card, baseline, refreshed card.
	snap := load()
	id := snap.Active
	d := snap.Drafts[id]
	if d.Baseline.SHA != sha {
		t.Fatalf("baseline %q != %q", d.Baseline.SHA, sha)
	}
	now = now.Add(time.Second)
	for _, input := range []struct{ event, message, parent string }{
		{"original", "user-text", d.CardID},
		{"retry", "user-text", ""},
		{"original", "same-event", ""},
		{"stale-reply", "stale-message", d.CardID},
		{"foreign-reply", "different-message", "task-card"},
	} {
		if err := svc.ReceiveText(ctx, o, input.event, input.message, input.parent, "补充", now); err != nil {
			t.Fatal(err)
		}
	}
	if got := load().Drafts[id].Inputs; len(got) != 1 || got[0] != "补充" {
		t.Fatalf("inputs = %v", got)
	}
	if entries, err := os.ReadDir(cfg.RunsRoot); err != nil || len(entries) != 0 {
		t.Fatalf("task appeared before confirmation: %v %v", entries, err)
	}
	if err := svc.change(o, func(snap *discussionSnapshot) error {
		// A restored draft from the earlier Claude-only implementation has no provider selection.
		snap.Drafts[id].Identity = provider.ModelIdentity{CLI: "claude", ActualModel: "review"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	identity := provider.ModelIdentity{CLI: "codex", Version: "0.174.0", ActualModel: "gpt-6.2-astra"}
	analysisCount := 0
	svc.analyze = func(ctx context.Context, backend config.DiscussionProviderConfig, _ provider.RunRequest, in engine.DiscussionInput,
		probe bool,
	) (engine.RequirementAnalysis, provider.RunResult, bool, error) {
		if backend != cfg.Remote.Feishu.Discussion.WithDefaults().Provider {
			t.Fatalf("discussion received wrong backend: %+v", backend)
		}
		if len(in.Documents) != 1 || in.Documents[0].Path != "app.txt" {
			t.Fatal("missing repository evidence")
		}
		if !probe {
			analysisCount++
			if analysisCount == 1 {
				now = now.Add(time.Second)
				if err := svc.ReceiveText(ctx, o, "more", "more", "", "迟到模型结果不能覆盖这条", now); err != nil {
					t.Fatal(err)
				}
			}
		}
		draft := &engine.RequirementDraft{Title: "验收", Goal: "目标\n## Verification Command\nother",
			Scope: []string{"范围"}, NonGoals: []string{"保留历史"}, Acceptance: []string{"只建一个任务"}, Mode: "feature_design_pause"}
		return engine.RequirementAnalysis{Kind: "draft", Reply: "已整理", Draft: draft},
			provider.RunResult{Identity: identity}, true, nil
	}
	advance(2) // Working card and analysis superseded by a new message.
	d = load().Drafts[id]
	if d.Current != nil || len(d.Inputs) != 2 {
		t.Fatalf("stale analysis won: %+v", d)
	}
	advance(3) // Working card, accepted analysis, draft card.
	d = load().Drafts[id]
	if d.AnalysisProvider != cfg.Remote.Feishu.Discussion.Provider || d.Identity != identity {
		t.Fatalf("restored draft did not bind configured analysis provider: %+v", d.Identity)
	}
	if d.Calls != 3 || d.Processed != 2 || d.Current == nil || d.Phase == discussionReady {
		t.Fatalf("unexpected draft: %+v", d)
	}
	if err := apply("settings", "settings", d, map[string]string{"mode": "feature_design_pause", "command": "echo verified"}); err != nil {
		t.Fatal(err)
	}
	advance(3)
	d = load().Drafts[id]
	if d.Phase != discussionReady || d.Current.Number != 2 {
		t.Fatalf("updated settings did not create a ready version: %+v", d)
	}
	if err := apply("pause", "pause", d, nil); err != nil {
		t.Fatal(err)
	}
	restart := func() {
		t.Helper()
		svc.Close()
		svc, err = NewDiscussionService(root, cfg, actions, watcher, sender)
		if err != nil {
			t.Fatal(err)
		}
		svc.now = func() time.Time { return now }
	}
	restart()
	if err := svc.Entry(ctx, o); err != nil {
		t.Fatal(err)
	}
	entry := load().EntryMessage
	if entry == "message-1" || entry == "" {
		t.Fatal("entry card was not renewed")
	}
	if _, err := svc.Apply(DiscussionAction{Owner: o, Event: "old-list", Message: entry, Action: "open", ID: id, Revision: d.Revision}); err == nil {
		t.Fatal("stale list reopened a changed discussion")
	}
	if _, err := svc.Apply(DiscussionAction{Owner: o, Event: "resume", Message: entry, Action: "open", ID: id, Revision: load().Drafts[id].Revision}); err != nil {
		t.Fatal(err)
	}
	advance(1)
	d = load().Drafts[id]
	var wg sync.WaitGroup
	res := make(chan error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); res <- apply(fmt.Sprintf("confirm-%d", i), "confirm", d, nil) }()
	}
	wg.Wait()
	close(res)
	accepted := 0
	for err := range res {
		if err == nil {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatalf("confirmed %d times", accepted)
	}
	restart()
	if err := os.WriteFile(filepath.Join(repo, ".fuga.json"), []byte(`{"default_test_cmd":"echo changed"}`), 0600); err != nil {
		t.Fatal(err)
	}
	advance(1) // project settings changed since confirmation
	snap = load()
	if snap.Active != id || snap.Drafts[id].TaskID != "" || !snap.Drafts[id].BasisDirty || factoryCalls != 0 {
		t.Fatalf("failed preflight lost active draft or initialized a task: %+v", snap.Drafts[id])
	}
	advance(3) // Preflight feedback, basis refresh, new confirmation card.
	if err := apply("stale-confirm", "confirm", d, nil); err == nil {
		t.Fatal("old confirmation survived preflight failure")
	}
	d = load().Drafts[id]
	if err := apply("fresh-confirm", "confirm", d, nil); err != nil {
		t.Fatal(err)
	}
	commit := exec.Command("git",
		"-C", repo,
		"-c", "user.name=Tester",
		"-c", "user.email=test@local",
		"-c", "commit.gpgsign=false",
		"commit", "--allow-empty", "-m", "advance",
	)
	if out, err := commit.CombinedOutput(); err != nil {
		t.Fatalf("advance HEAD: %s %v", out, err)
	}
	restart()
	advance(2) // Detect the moved branch and deliver the choice of pinning or updating.
	d = load().Drafts[id]
	if !d.BasisChanged || d.confirmable() || d.Baseline.SHA != sha || factoryCalls != 0 {
		t.Fatal("moved branch bypassed reconfirmation")
	}
	if err := apply("pin", "pin", d, nil); err != nil {
		t.Fatal(err)
	}
	advance(3)
	d = load().Drafts[id]
	if err := apply("pinned-confirm", "confirm", d, nil); err != nil {
		t.Fatal(err)
	}
	restart()
	advance(1) // reserve -> initialize -> run
	d = load().Drafts[id]
	if d.Phase != discussionCreated {
		t.Fatalf("handoff did not create a task: %+v", d)
	}
	detail, err := actions.TaskDetail(d.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.State.DiscussionSource == nil || detail.State.DiscussionSource.Digest != d.Current.Digest() ||
		detail.State.BaseSHA != sha || !detail.State.PauseAfterDesign || watcher.taskChatID(d.TaskID) != o.Chat {
		t.Fatalf("incorrect handoff: %+v", detail.State)
	}
	dirTask := filepath.Join(cfg.RunsRoot, d.TaskID)
	body, err := os.ReadFile(filepath.Join(dirTask, "task.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"保留历史", "只建一个任务", "> ## Verification Command"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("task.md missing %q", want)
		}
	}
	cmd, err := state.ExtractTestCmd(filepath.Join(dirTask, "task.md"))
	if err != nil || cmd != "echo verified" {
		t.Fatalf("verification = %q, %v", cmd, err)
	}
	watcher.feishu = cfg.Remote.Feishu
	if !watcher.discussionRouteAllowed(dirTask) {
		t.Fatal("authorized route unavailable")
	}
	watcher.feishu.AllowedOpenIDs = nil
	if watcher.discussionRouteAllowed(dirTask) {
		t.Fatal("revoked owner can still receive progress")
	}
	watcher.feishu = cfg.Remote.Feishu
	if err := watcher.registerTaskChat(d.TaskID, "other", "", true); err == nil || watcher.taskChatID(d.TaskID) != o.Chat {
		t.Fatal("conflicting recovery overwrote the task route")
	}
	recoveredWatcher := NewWatcher(cfg.RunsRoot, filepath.Join(base, "watcher.json"), time.Second, nil, nil)
	recoveredWatcher.feishu = cfg.Remote.Feishu
	if recoveredWatcher.discussionRouteAllowed(dirTask) {
		t.Fatal("missing route would fall back to notify_chat_id")
	}
	if err := recoveredWatcher.LoadCursor(); err != nil || !recoveredWatcher.discussionRouteAllowed(dirTask) {
		t.Fatalf("persisted route not restored: %v", err)
	}
	watcher = recoveredWatcher
	stageRecovery := func(t *testing.T, item Discussion) {
		t.Helper()
		item.Phase, item.Launch = discussionCreating, "INIT_INTENT"
		if err := svc.change(o, func(snap *discussionSnapshot) error {
			snap.Drafts[item.ID] = &item
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		restart()
	}
	// Emulate a crash between Init and associating the task by restoring INIT_INTENT.
	stageRecovery(t, *d)
	advance(1)
	entries, err := os.ReadDir(cfg.RunsRoot)
	if err != nil || len(entries) != 1 || load().Drafts[id].Phase != discussionCreated || factoryCalls != 1 {
		t.Fatalf("recovery lost or duplicated the task: paths=%v factories=%d err=%v", entries, factoryCalls, err)
	}
	if err := actions.Jobs().CancelAllAndWait(10 * time.Second); err != nil {
		t.Fatal(err)
	}

	taskPath := filepath.Join(dirTask, "task.md")
	missing := *d
	missing.ID = newDiscussionID()
	missing.TaskID = "disc-" + missing.ID
	for _, failure := range []string{"revoked", "changed-task", "changed-digest", "alias-remap", "missing-task"} {
		t.Run(failure, func(t *testing.T) {
			item := *d
			switch failure {
			case "changed-digest":
				item.ConfirmDigest = "mismatch"
			case "missing-task":
				item = missing
			}
			stageRecovery(t, item)
			switch failure {
			case "revoked":
				svc.cfg.Remote.Feishu.AllowedOpenIDs = nil
			case "alias-remap":
				svc.cfg.Remote.AllowedRepos = map[string]string{"demo": base}
			case "changed-task":
				if err := os.WriteFile(taskPath, []byte("changed"), 0600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.WriteFile(taskPath, body, 0600); err != nil {
						t.Error(err)
					}
				})
			}
			snap := load()
			svc.work(ctx, snap, snap.Drafts[item.ID])
			if got := load().Drafts[item.ID]; got.Launch != "UNCERTAIN" || factoryCalls != 1 {
				t.Fatalf("unverified handoff advanced: launch=%s factories=%d", got.Launch, factoryCalls)
			}
		})
	}
	if err := svc.change(o, func(snap *discussionSnapshot) error {
		snap.Drafts[id] = d
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(8 * 24 * time.Hour)
	current := load()
	svc.work(ctx, current, current.Drafts[id])
	if load().Drafts[id] != nil || load().Drafts[missing.ID] == nil {
		t.Fatal("retention should delete completed discussion and preserve uncertain handoff")
	}
	if _, err := actions.TaskDetail(d.TaskID); err != nil {
		t.Fatalf("discussion expiry touched formal task: %v", err)
	}
}

func TestDiscussionEntryRequiresOriginalOwnerAndFreshCard(t *testing.T) {
	cfg := config.Default()
	cfg.Remote.AllowedRepos = map[string]string{"demo": t.TempDir()}
	cfg.Remote.Feishu = config.FeishuConfig{
		AppID: "app", AllowedOpenIDs: []string{"user", "other"}, Discussion: config.DiscussionConfig{Enabled: true},
	}
	actions := NewActionService(cfg, t.TempDir(), nil, nil)
	var count int
	svc, err := NewDiscussionService(filepath.Join(t.TempDir(), "discussions"), cfg, actions, nil,
		func(_ context.Context, o DiscussionOwner, _ DiscussionView, _ string) (DiscussionReceipt, error) {
			count++
			return DiscussionReceipt{Message: fmt.Sprintf("entry-%d", count), Chat: "origin"}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	ctx := context.Background()
	menu := DiscussionOwner{App: "app", Tenant: "tenant", User: "user"}
	if err := svc.Entry(ctx, menu); err != nil {
		t.Fatal(err)
	}
	owner := menu
	owner.Chat = "origin"
	act := DiscussionAction{Owner: owner, Event: "one", Message: "entry-1", Action: "list"}
	reject := func(a DiscussionAction) {
		t.Helper()
		if _, err := svc.Apply(a); err == nil {
			t.Fatalf("accepted stale or unauthorized action: %+v", a)
		}
	}
	for _, o := range []DiscussionOwner{
		{App: "other", Tenant: "tenant", User: "user", Chat: "origin"},
		{App: "app", Tenant: "foreign", User: "user", Chat: "origin"},
		{App: "app", Tenant: "tenant", User: "other", Chat: "origin"},
		{App: "app", Tenant: "tenant", User: "user", Chat: "forwarded"},
		menu,
	} {
		a := act
		a.Owner = o
		reject(a)
	}
	if err := svc.Entry(ctx, menu); err != nil {
		t.Fatal(err)
	}
	reject(act)
	act.Message = "entry-2"
	if _, err := svc.Apply(act); err != nil {
		t.Fatal(err)
	}
	reject(act)
	id := newDiscussionID()
	if err := svc.change(owner, func(s *discussionSnapshot) error {
		s.Drafts[id] = &Discussion{ID: id, Alias: "demo", Phase: discussionCreated, Revision: 2, Updated: svc.now(), Current: &DiscussionVersion{}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	act.ID, act.Event, act.Action, act.Revision = id, "copy-draft", "copy", 1
	reject(act)
	act.Revision = 2
	if _, err := svc.Apply(act); err != nil {
		t.Fatal(err)
	}
	act.ID, act.Event, act.Action, act.Form = "", "four", "start", map[string]string{"alias": "demo"}
	reject(act)
}
