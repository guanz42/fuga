package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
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
	cfg.Remote.Discussion = config.DiscussionConfig{
		Enabled:      true,
		Provider:     config.DiscussionProviderConfig{CLI: "codex", Model: "gpt-6.2-astra", Effort: "medium"},
		ContextPaths: map[string][]string{"demo": {"app.txt"}},
	}
	cfg.Remote.Channels = []config.ChannelConfig{{
		ID: "feishu", Type: config.ChannelTypeFeishu, Enabled: true,
		Allowlist: config.ChannelAllowlist{Users: []string{"user"}, Chats: []string{"chat"}},
		Feishu:    &config.FeishuChannelConfig{AppID: "app"},
	}}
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
	sender := func(_ context.Context, owner DiscussionOwner, view DiscussionView, _ string) (DiscussionReceipt, error) {
		if view.PatchID != "" {
			return DiscussionReceipt{Message: view.PatchID, Chat: owner.Chat}, nil
		}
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
	o := DiscussionOwner{Channel: "feishu", Platform: config.ChannelTypeFeishu, App: "app", Tenant: "tenant", User: "user", Chat: "chat"}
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
	advance(1) // Baseline only. The menu entry is updated in place.
	if messages != 1 {
		t.Fatalf("unexpected startup sends: %d", messages)
	}
	snap := load()
	id := snap.Active
	d := snap.Drafts[id]
	if d.Baseline.SHA != sha {
		t.Fatalf("baseline %q != %q", d.Baseline.SHA, sha)
	}
	now = now.Add(time.Second)
	for _, input := range []struct{ event, message, parent string }{
		{"original", "user-text", d.ReplyID},
		{"retry", "user-text", ""},
		{"original", "same-event", ""},
		{"stale-reply", "stale-message", d.ReplyID},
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
	svc.bootID = func() (string, error) { return "mock-provider-boot", nil }
	svc.analyze = func(ctx context.Context, backend config.DiscussionProviderConfig, _ provider.RunRequest, in engine.DiscussionInput,
		probe bool,
	) (engine.RequirementAnalysis, provider.RunResult, bool, error) {
		if backend != cfg.Remote.Discussion.WithDefaults().Provider {
			t.Fatalf("discussion received wrong backend: %+v", backend)
		}
		if len(in.Documents) != 1 || in.Documents[0].Path != "app.txt" {
			t.Fatal("missing repository evidence")
		}
		if !probe {
			analysisCount++
			switch analysisCount {
			case 1:
				now = now.Add(time.Second)
				if err := svc.ReceiveText(ctx, o, "more", "more", "", "迟到模型结果不能覆盖这条", now); err != nil {
					t.Fatal(err)
				}
			case 2:
				var ask engine.RequirementAnalysis
				if err := json.Unmarshal([]byte(`{"kind":"ask","reply":"确认范围","questions":[{"text":"对齐哪个 CLI？","recommendation":"Codex"}]}`), &ask); err != nil {
					t.Fatal(err)
				}
				return ask, provider.RunResult{Identity: identity}, true, nil
			case 3:
				if !in.DraftRequested || in.Previous == nil || in.Previous.Kind != "ask" {
					t.Fatal("lost draft request or prior proposal")
				}
			}
		}
		draft := &engine.RequirementDraft{Title: "验收", Goal: "目标\n## Verification Command\nother",
			Scope: []string{"范围"}, NonGoals: []string{"保留历史"}, Acceptance: []string{"只建一个任务"}, Mode: "feature_design_pause"}
		return engine.RequirementAnalysis{Kind: "draft", Reply: "已整理", Draft: draft},
			provider.RunResult{Identity: identity}, true, nil
	}
	advance(1) // Analysis superseded by a new message.
	d = load().Drafts[id]
	if d.Current != nil || len(d.Inputs) != 2 {
		t.Fatalf("stale analysis won: %+v", d)
	}
	advance(2) // One text question for both inputs.
	d = load().Drafts[id]
	if messages != 2 || d.CardID != "" || d.ReplyID != "message-2" || d.Phase != discussing {
		t.Fatalf("unexpected question delivery: %+v", d)
	}
	if _, err := svc.Apply(DiscussionAction{Owner: o, Event: "forged", Action: "pause", Message: d.ReplyID, Revision: d.Revision, ID: id}); err == nil {
		t.Fatal("text message authorized a card action")
	}
	if err := svc.ReceiveText(ctx, o, "guide", "guide", d.ReplyID, "确认", now); err != nil {
		t.Fatal(err)
	}
	advance(1)
	d = load().Drafts[id]
	if d.Calls != 3 || d.TaskID != "" || d.ReplyID != "message-3" || len(d.Inputs) != 2 {
		t.Fatal("text confirmation should only guide the user")
	}
	if err := svc.ReceiveText(ctx, o, "draft", "draft", d.ReplyID, "完成这个任务", now); err != nil {
		t.Fatal(err)
	}
	advance(2) // Accepted analysis, one draft card.
	if messages != 4 {
		t.Fatalf("unexpected number of sends: %d", messages)
	}
	d = load().Drafts[id]
	if len(d.Replies) != 2 || d.Replies[1] != "" || !strings.Contains(d.Replies[2], "Codex") {
		t.Fatal("discussion history did not track accepted results")
	}
	if d.AnalysisProvider != cfg.Remote.Discussion.Provider || d.Identity != identity {
		t.Fatalf("restored draft did not bind configured analysis provider: %+v", d.Identity)
	}
	if d.Calls != 4 || d.Processed != 3 || d.CardID == "" || d.Current == nil || d.Phase == discussionReady {
		t.Fatalf("unexpected draft: %+v", d)
	}
	if err := apply("settings", "settings", d, map[string]string{"mode": "feature_design_pause", "command": "echo verified"}); err != nil {
		t.Fatal(err)
	}
	advance(2)
	d = load().Drafts[id]
	if messages != 4 || d.CardID != "message-4" || d.Phase != discussionReady || d.Current.Number != 2 {
		t.Fatalf("updated settings did not create a ready version: %+v", d)
	}
	if err := svc.ReceiveText(ctx, o, "show", "show", "", "查看草稿", now); err != nil {
		t.Fatal(err)
	}
	advance(1)
	if err := apply("old-card", "confirm", d, nil); err == nil {
		t.Fatal("superseded card used to launch")
	}
	d = load().Drafts[id]
	if d.Calls != 4 || d.Phase != discussionReady || d.TaskID != "" {
		t.Fatal("viewing a draft changed execution state")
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
	d = load().Drafts[id]
	if d.CardID != entry || d.Deliver {
		t.Fatal("resume did not reuse the entry")
	}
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
	advance(2) // Basis refresh, new confirmation card.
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
	advance(2)
	d = load().Drafts[id]
	if err := apply("pinned-confirm", "confirm", d, nil); err != nil {
		t.Fatal(err)
	}
	restart()
	advance(1) // reserve -> initialize -> run
	d = load().Drafts[id]
	if d.TaskID != "disc-"+id || len(svc.PendingTasks(&o)) != 0 {
		t.Fatal("handoff changed lifecycle ID or left a pending duplicate")
	}
	if d.Phase != discussionCreated {
		t.Fatalf("handoff did not create a task: %+v", d)
	}
	detail, err := actions.TaskDetail(d.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.State.DiscussionSource == nil || detail.State.DiscussionSource.Digest != d.Current.Digest() ||
		detail.State.BaseSHA != sha || !detail.State.PauseAfterDesign || watcher.taskRoute(d.TaskID).ChatID != o.Chat {
		t.Fatalf("incorrect handoff: %+v", detail.State)
	}
	if timeline := buildStageTimeline(detail.State); timeline[0].Stage != state.StageDiscussion || timeline[0].Status != "done" || !svc.HasRecord(o, *detail.State.DiscussionSource) {
		t.Fatal("initialized task lost its first stage")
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
	watcher.SetRemoteConfig(cfg.Remote)
	if !watcher.discussionRouteAllowed(dirTask) {
		t.Fatal("authorized route unavailable")
	}
	revokedRemote := cfg.Remote
	revokedRemote.Channels = []config.ChannelConfig{{ID: "feishu", Type: config.ChannelTypeFeishu, Enabled: true, Feishu: &config.FeishuChannelConfig{AppID: "app"}}}
	watcher.SetRemoteConfig(revokedRemote)
	if watcher.discussionRouteAllowed(dirTask) {
		t.Fatal("revoked owner can still receive progress")
	}
	watcher.SetRemoteConfig(cfg.Remote)
	if err := watcher.registerTaskRoute(d.TaskID, "feishu", "other", "", "", true); err == nil || watcher.taskRoute(d.TaskID).ChatID != o.Chat {
		t.Fatal("conflicting recovery overwrote the task route")
	}
	recoveredWatcher := NewWatcher(cfg.RunsRoot, filepath.Join(base, "watcher.json"), time.Second, nil, nil)
	recoveredWatcher.SetRemoteConfig(cfg.Remote)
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
				svc.cfg.Remote.Channels = []config.ChannelConfig{{ID: "feishu", Type: config.ChannelTypeFeishu, Enabled: true, Feishu: &config.FeishuChannelConfig{AppID: "app"}}}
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

func TestDiscussionPendingDecisions(t *testing.T) {
	now := time.Now()
	draft := &engine.RequirementDraft{Title: "CLI", Goal: "目标", Scope: []string{"范围"}, Acceptance: []string{"验收"}, Mode: "feature"}
	for _, requested := range []bool{false, true} {
		d := Discussion{Phase: discussing, Baseline: DiscussionBaseline{Command: "verify", SHA: "fixed"}}
		d.acceptAnalysis(engine.RequirementAnalysis{Kind: "draft", Draft: draft, Blockers: []string{"待确定范围"}},
			engine.DiscussionInput{DraftRequested: requested}, now)
		if d.confirmable() || d.Phase == discussionReady || !d.Deliver || (d.Panel == "chat") == requested {
			t.Fatalf("unexpected delivery or confirmation with unresolved blockers: %+v", d)
		}
	}
}

func TestDiscussionEntryRequiresOriginalOwnerAndFreshCard(t *testing.T) {
	cfg := config.Default()
	cfg.Remote.AllowedRepos = map[string]string{"demo": t.TempDir()}
	cfg.Remote.Discussion = config.DiscussionConfig{Enabled: true}
	cfg.Remote.Channels = []config.ChannelConfig{{
		ID: "feishu", Type: config.ChannelTypeFeishu, Enabled: true,
		Allowlist: config.ChannelAllowlist{Users: []string{"user", "other"}},
		Feishu:    &config.FeishuChannelConfig{AppID: "app"},
	}}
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
	menu := DiscussionOwner{Channel: "feishu", Platform: config.ChannelTypeFeishu, App: "app", Tenant: "tenant", User: "user"}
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

func TestDiscussionLifecycleViews(t *testing.T) {
	srv, runs := newTestServer(t)
	cfg := config.Default()
	cfg.Remote.AllowedRepos = map[string]string{"demo": t.TempDir()}
	cfg.Remote.Discussion = config.DiscussionConfig{Enabled: true}
	cfg.Remote.Channels = []config.ChannelConfig{{
		ID: "feishu", Type: config.ChannelTypeFeishu, Enabled: true,
		Allowlist: config.ChannelAllowlist{Users: []string{"alice", "bob"}},
		Feishu:    &config.FeishuChannelConfig{AppID: "app"},
	}}
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".fuga", "discussions")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := NewDiscussionService(root, cfg, NewActionService(cfg, runs, nil, nil), srv.Watcher(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	srv.SetDiscussion(s)
	o := DiscussionOwner{Channel: "feishu", Platform: config.ChannelTypeFeishu, App: "app", Tenant: "t", User: "alice", Chat: "oc_1"}
	d := &Discussion{ID: newDiscussionID(), Alias: "demo", Phase: discussionPaused, Revision: 7, Updated: time.Now(), Inputs: []string{"private idea"}, Replies: map[int]string{1: "private reply"}}
	if err := s.change(o, func(snap *discussionSnapshot) error { snap.Drafts[d.ID] = d; return nil }); err != nil {
		t.Fatal(err)
	}
	id := d.LifecycleID()
	menu := o
	menu.Chat = ""
	own := s.PendingTasks(&menu)
	if len(own) != 1 || own[0].TaskID != id || own[0].Title != "private idea" {
		t.Fatalf("missing discussion: %+v", own)
	}
	for _, wrong := range []DiscussionOwner{
		{Channel: "feishu", Platform: config.ChannelTypeFeishu, App: "app", Tenant: "t", User: "bob", Chat: "oc_1"},
		{Channel: "feishu", Platform: config.ChannelTypeFeishu, App: "app", Tenant: "t", User: "alice", Chat: "oc_2"},
	} {
		if len(s.PendingTasks(&wrong)) != 0 {
			t.Fatal("discussion listed outside owner")
		}
		if _, err := s.Apply(DiscussionAction{Owner: wrong, Action: "inspect", Event: "inspect", ID: d.ID, Message: "list"}); err == nil {
			t.Fatal("foreign record visible")
		}
	}
	if local := LocalDiscussionTasks(cfg); len(local) != 1 || local[0].TaskID != id || strings.Contains(local[0].Title, "private") {
		t.Fatalf("local metadata: %+v", local)
	}
	h := srv.Handler()
	for _, path := range []string{"/", "/tasks/" + id, "/api/tasks", "/api/tasks/" + id} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		body := rec.Body.String()
		if rec.Code != 200 || !strings.Contains(body, id) || strings.Contains(body, "private") || strings.Contains(body, "/resume") || strings.Contains(body, "/export") {
			t.Fatalf("%s: %d %s", path, rec.Code, body)
		}
	}
	act := DiscussionAction{Owner: o, Action: "inspect", Event: "inspect", ID: d.ID, Message: "list"}
	v, err := s.Apply(act)
	if err != nil || v.Discussion.Replies[1] != "private reply" || v.Discussion.Phase != discussionPaused {
		t.Fatalf("inspection changed phase or lost history: %v", err)
	}
	act.Action, act.Event, act.Revision = "open", "resume", v.Discussion.Revision
	if _, err := s.Apply(act); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(act); err == nil {
		t.Fatal("replayed resume")
	}
	if got := s.PendingTasks(&o); len(got) != 1 || got[0].TaskID != id || got[0].Discussion.Phase == discussionPaused {
		t.Fatal("resume created another task or failed to activate")
	}
	if err := s.ReceiveText(context.Background(), o, "pause-chat", "pause-text", "", "暂存", time.Now().Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	snap, err := readDiscussion(filepath.Join(root, discussionKey(o)))
	if err != nil {
		t.Fatal(err)
	}
	paused := snap.Drafts[d.ID]
	if snap.Active != "" || paused.Phase != discussionPaused || len(paused.Inputs) != 1 || paused.Calls != 0 || !s.view(&snap, paused, paused.Panel, "").IsText() {
		t.Fatal("chat pause must preserve the task and acknowledge without calling the agent")
	}
}

func TestFirstMessageChoosesOnlyUnambiguousRepo(t *testing.T) {
	for _, tc := range []struct {
		input, parent string
		repos         int
		start         bool
	}{
		{"完成 agy CLI 接入", "", 1, true}, {"确认", "", 1, false}, {"任务列表", "", 1, false},
		{"完成 agy CLI 接入", "old-card", 1, false}, {"完成 agy CLI 接入", "", 2, false},
	} {
		cfg := config.Default()
		cfg.Remote.AllowedRepos = map[string]string{"demo": t.TempDir()}
		if tc.repos == 2 {
			cfg.Remote.AllowedRepos["other"] = t.TempDir()
		}
		cfg.Remote.Discussion = config.DiscussionConfig{Enabled: true}
		cfg.Remote.Channels = []config.ChannelConfig{{
			ID: "feishu", Type: config.ChannelTypeFeishu, Enabled: true,
			Allowlist: config.ChannelAllowlist{Users: []string{"u"}},
			Feishu:    &config.FeishuChannelConfig{AppID: "app"},
		}}
		o := DiscussionOwner{Channel: "feishu", Platform: config.ChannelTypeFeishu, App: "app", Tenant: "tenant", User: "u", Chat: "chat"}
		actions := NewActionService(cfg, t.TempDir(), nil, nil)
		svc, err := NewDiscussionService(filepath.Join(t.TempDir(), "discussion"), cfg, actions, nil, func(_ context.Context, o DiscussionOwner, v DiscussionView, _ string) (DiscussionReceipt, error) {
			if tc.start || tc.parent != "" || v.Discussion != nil {
				t.Error("unexpected entry")
			}
			return DiscussionReceipt{Chat: o.Chat, Message: "entry"}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		for range 2 {
			if err := svc.ReceiveText(context.Background(), o, "event", "msg", tc.parent, tc.input, now); err != nil {
				t.Fatal(err)
			}
		}
		if err := actions.Jobs().CancelAllAndWait(time.Second); err != nil {
			t.Fatal(err)
		}
		svc.Close()
		snap, err := readDiscussion(filepath.Join(svc.root, discussionKey(o)))
		if tc.parent != "" && os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !tc.start {
			if len(snap.Drafts) != 0 {
				t.Fatalf("unexpected discussion for %+v", tc)
			}
			continue
		}
		d := snap.Drafts[snap.Active]
		if len(snap.Drafts) != 1 || d == nil || d.Alias != "demo" || len(d.Inputs) != 1 || d.Inputs[0] != tc.input || !d.NeedsAnalysis || d.TaskID != "" {
			t.Fatalf("invalid first turn: %+v", d)
		}
	}
}
