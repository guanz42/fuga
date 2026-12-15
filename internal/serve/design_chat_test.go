package serve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/provider"
	"fuga/internal/state"
)

func TestDesignChatBindsReviewAndConsumesOnce(t *testing.T) {
	root := setupRunsRoot(t)
	base := filepath.Dir(root)
	t.Setenv("HOME", base)
	cfg := config.Default()
	cfg.RunsRoot = root
	cfg.Remote.Discussion = config.DiscussionConfig{Enabled: true}
	cfg.Remote.Channels = []config.ChannelConfig{{
		ID: "feishu", Type: config.ChannelTypeFeishu, Enabled: true,
		Allowlist: config.ChannelAllowlist{Users: []string{"user", "other"}},
		Feishu:    &config.FeishuChannelConfig{AppID: "app"},
	}}
	owner := DiscussionOwner{Channel: "feishu", Platform: config.ChannelTypeFeishu, App: "app", Tenant: "tenant", User: "user", Chat: "chat"}
	st := mkState("design-task", "2026-12-01T10:00:00Z")
	st.TaskStatus, st.Version, st.ActiveDesignPath = state.TaskWaitingUser, 2, "design.md"
	st.OrigRepo = filepath.Join(base, "repo")
	if err := os.Mkdir(st.OrigRepo, 0700); err != nil {
		t.Fatal(err)
	}
	st.PauseAfterDesign, st.EnableDesignStage = true, true
	st.CompletedStages = map[string]bool{state.StageDesignReview: true}
	st.Hashes.DesignMD = state.SHA256String("original")
	dir := writeTask(t, root, st)
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("design.md", "original")
	calls := 0
	actions := NewActionService(cfg, root, func(config.Config) (*engine.Engine, error) { calls++; return nil, errors.New("resume unavailable") }, nil)
	svc, err := NewDiscussionService(filepath.Join(base, "discussions"), cfg, actions, nil, func(_ context.Context, o DiscussionOwner, v DiscussionView, _ string) (DiscussionReceipt, error) {
		if !v.IsText() {
			t.Error("design input produced a card")
		}
		return DiscussionReceipt{Message: "reply", Chat: o.Chat}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	defer actions.Jobs().CancelAllAndWait(time.Second)
	now := time.Now().Truncate(time.Millisecond)
	svc.now = func() time.Time { return now }
	act := DiscussionAction{Owner: owner, ID: st.TaskID, Message: "card", Event: "start", Action: "start"}
	d, err := svc.ApplyDesignChat(act, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	send := func(message, text string) {
		t.Helper()
		if err := svc.ReceiveText(context.Background(), owner, "ev"+message, message, "", text, now.Add(time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	send("old", "这条属于另一场讨论")
	other := st
	other.TaskID = "another-task"
	otherDir := writeTask(t, root, other)
	if err := os.WriteFile(filepath.Join(otherDir, "design.md"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	switchTask := DiscussionAction{Owner: owner, ID: other.TaskID, Message: "another", Action: "start", Event: "switch"}
	if next, err := svc.ApplyDesignChat(switchTask, 1, ""); err != nil || len(next.Notes) != 0 {
		t.Fatal("notes leaked across tasks")
	}
	act.Action, act.Event = "review", "old-review"
	if _, err := svc.ApplyDesignChat(act, 1, d.Session); err == nil {
		t.Fatal("old task still bound")
	}
	act.Action, act.Event = "start", "return"
	d, err = svc.ApplyDesignChat(act, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	send("1", "保留旧接口")
	send("1", "不能重复记录")
	send("2", "确认")
	act.Action, act.Event = "review", "review"
	preview, err := svc.ApplyDesignChat(act, 1, d.Session)
	if err != nil || preview.Feedback() != "保留旧接口" || preview.Review == "" {
		t.Fatalf("review: %+v %v", preview, err)
	}
	act.Action, act.Event, act.Digest = "submit", "submit", preview.Review
	wrong := act
	wrong.Owner.User = "other"
	if _, err := svc.ApplyDesignChat(wrong, 1, d.Session); err == nil {
		t.Fatal("cross-owner submission")
	}
	send("3", "兼容历史记录")
	if _, err := svc.ApplyDesignChat(act, 1, d.Session); err == nil {
		t.Fatal("stale review accepted")
	}
	decision := filepath.Join(dir, "decision.md")
	if _, err := os.Stat(decision); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("wrote before confirmation")
	}
	act.Action, act.Event = "review", "review2"
	preview, err = svc.ApplyDesignChat(act, 1, d.Session)
	if err != nil {
		t.Fatal(err)
	}
	write("design.md", "edited")
	if _, err := engine.New(cfg, nil, nil).UpdateDesignDecision(d.Target, "stale"); err == nil {
		t.Fatal("engine accepted changed design")
	}
	write("design.md", "original")
	lock, err := engine.AcquireTaskLock(dir, "test", "", now)
	if err != nil {
		t.Fatal(err)
	}
	act.Action, act.Event, act.Digest = "submit", "locked", preview.Review
	_, err = svc.ApplyDesignChat(act, 1, d.Session)
	_ = lock.Release()
	if err == nil || calls != 0 {
		t.Fatal("lock contention should not launch resume")
	}
	act.Action, act.Event = "review", "retry"
	preview, err = svc.ApplyDesignChat(act, 1, d.Session)
	if err != nil || len(preview.Notes) != 2 {
		t.Fatal("transient failure lost notes")
	}
	act.Action, act.Event, act.Digest = "submit", "final", preview.Review
	if _, err := svc.ApplyDesignChat(act, 1, d.Session); err == nil || calls != 1 {
		t.Fatalf("expected resume failure after guarded write: %v calls=%d", err, calls)
	}
	if _, err := svc.ApplyDesignChat(act, 1, d.Session); err == nil {
		t.Fatal("replay succeeded")
	}
	if _, err := engine.New(cfg, nil, nil).UpdateDesignDecision(d.Target, "duplicate"); err == nil {
		t.Fatal("wrote twice after resume failure")
	}
	body, err := os.ReadFile(decision)
	if err != nil || strings.Count(string(body), "保留旧接口") != 1 || !strings.Contains(string(body), "兼容历史记录") {
		t.Fatalf("decision = %s %v", body, err)
	}
}

func TestDesignQuestionsAndNativeReview(t *testing.T) {
	root := setupRunsRoot(t)
	cfg := config.Default()
	cfg.RunsRoot = root
	cfg.DesignQAProvider = &config.DiscussionProviderConfig{CLI: "claude", Model: "qa-model"}
	cfg.Remote.Discussion = config.DiscussionConfig{Enabled: true}
	cfg.Remote.Channels = []config.ChannelConfig{{
		ID: "feishu", Type: config.ChannelTypeFeishu, Enabled: true,
		Allowlist: config.ChannelAllowlist{Users: []string{"user"}},
		Feishu:    &config.FeishuChannelConfig{AppID: "app"},
	}}
	o := DiscussionOwner{Channel: "feishu", Platform: config.ChannelTypeFeishu, App: "app", Tenant: "tenant", User: "user", Chat: "chat"}
	st := mkState("design", "2026-12-01T10:00:00Z")
	st.TaskStatus, st.Version, st.ActiveDesignPath = state.TaskWaitingUser, 1, "design.md"
	st.PauseAfterDesign, st.EnableDesignStage = true, true
	st.CompletedStages = map[string]bool{state.StageDesignReview: true}
	st.Hashes.DesignMD = state.SHA256String("design body")
	dir := writeTask(t, root, st)
	if err := os.WriteFile(filepath.Join(dir, st.ActiveDesignPath), []byte("design body"), 0600); err != nil {
		t.Fatal(err)
	}
	actions := NewActionService(cfg, root, nil, nil)
	views := make(chan DiscussionView, 10)
	svc, err := NewDiscussionService(filepath.Join(filepath.Dir(root), "chat"), cfg, actions, nil, func(_ context.Context, o DiscussionOwner, v DiscussionView, _ string) (DiscussionReceipt, error) {
		views <- v
		return DiscussionReceipt{Message: "new-card", Chat: o.Chat}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	defer actions.Jobs().CancelAllAndWait(5 * time.Second)
	a := DiscussionAction{Owner: o, Message: "original", ID: st.TaskID, Action: "start", Event: "start"}
	d, err := svc.ApplyDesignChat(a, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	snapshot := func() discussionSnapshot {
		t.Helper()
		snap, err := readDiscussion(filepath.Join(svc.root, discussionKey(o)))
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}
	send := func(text string) {
		t.Helper()
		if err := svc.ReceiveText(context.Background(), o, text, text, "", text, time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	advance := func() {
		t.Helper()
		snap := snapshot()
		item := svc.next(&snap)
		if item == nil {
			t.Fatal("expected work")
		}
		svc.work(context.Background(), snap, item)
	}
	actual := 0
	svc.bootID = func() (string, error) { return "mock-provider-boot", nil }
	svc.analyze = func(_ context.Context, agent config.DiscussionProviderConfig, _ provider.RunRequest, in engine.DiscussionInput, probe bool) (engine.RequirementAnalysis, provider.RunResult, bool, error) {
		if agent != *cfg.DesignQAProvider {
			t.Fatal("wrong design QA agent")
		}
		if in.Design == nil || in.Design.Content != "design body" {
			t.Fatal("wrong design")
		}
		if !probe {
			actual++
			if actual == 2 && in.Design.Answers[1] != "仅供讨论" {
				t.Fatal("previous answer missing")
			}
		}
		return engine.RequirementAnalysis{Kind: "answer", Reply: "仅供讨论"}, provider.RunResult{Identity: provider.ModelIdentity{ActualModel: "model"}}, true, nil
	}
	for _, q := range []string{"为什么选这个方案？", "问：再解释下取舍"} {
		send(q)
		advance()
		advance()
		if v := <-views; v.Text != "仅供讨论" || v.Design != nil {
			t.Fatalf("unexpected answer %+v", v)
		}
	}
	if snap := snapshot(); actual != 2 || len(snap.Drafts) != 0 || snap.DesignQA.Calls != 3 || len(snap.Design.Notes) != 0 {
		t.Fatal("questions affected decisions or budget")
	}
	send("意见：保留兼容性")
	send("核对意见")
	if err := actions.Jobs().CancelAllAndWait(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	close(views)
	var card *DesignChat
	for v := range views {
		if v.Design != nil {
			card = v.Design
		}
	}
	if card == nil || card.Review == "" || card.Feedback() != "保留兼容性" || snapshot().Design.Message != "new-card" {
		t.Fatalf("invalid native review %+v", card)
	}
	a.Event, a.Action, a.Digest = "old-submit", "submit", card.Review
	if _, err := svc.ApplyDesignChat(a, 1, d.Session); err == nil {
		t.Fatal("original card still authorized")
	}
	a.Message, a.Action, a.Event = "new-card", "exit", "exit"
	if _, err := svc.ApplyDesignChat(a, 1, d.Session); err != nil || snapshot().DesignQA != nil {
		t.Fatalf("exit: %v", err)
	}
}
