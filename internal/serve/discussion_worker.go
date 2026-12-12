package serve

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/gitops"
	"fuga/internal/provider"
	"fuga/internal/state"
)

type discussionAnalyze func(context.Context, config.DiscussionProviderConfig, provider.RunRequest,
	engine.DiscussionInput, bool,
) (engine.RequirementAnalysis, provider.RunResult, bool, error)

func (s *DiscussionService) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		s.schedule(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

func (s *DiscussionService) schedule(ctx context.Context) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		slog.Warn("discussion read failed")
		return
	}
	for _, entry := range entries {
		key := entry.Name()
		if !entry.IsDir() || len(key) != 64 {
			continue
		}
		dir := filepath.Join(s.root, key)
		s.mu.Lock()
		if s.busy[key].cancel != nil {
			s.mu.Unlock()
			continue
		}
		snap, err := readDiscussion(dir)
		if err != nil || snap.Owner.Chat == "" {
			s.mu.Unlock()
			continue
		}
		if snap.Design != nil && s.now().Sub(snap.Design.Updated) >= designChatTTL {
			snap.Design = nil
			snap.clearDetachedQA()
			if err := writeDiscussion(dir, snap); err != nil {
				slog.Warn("cannot expire design notes")
			}
		}
		item := s.next(&snap)
		if item == nil {
			s.mu.Unlock()
			continue
		}
		workCtx, cancel := context.WithCancel(ctx)
		s.busy[key] = discussionJob{id: item.ID, cancel: cancel}
		s.mu.Unlock()
		if !s.actions.Jobs().Go(func(bg context.Context) {
			stop := context.AfterFunc(bg, cancel)
			defer stop()
			defer cancel()
			defer func() { s.mu.Lock(); delete(s.busy, key); s.mu.Unlock() }()
			s.work(workCtx, snap, item)
		}) {
			cancel()
			s.mu.Lock()
			delete(s.busy, key)
			s.mu.Unlock()
		}
	}
}

func (s *DiscussionService) next(snap *discussionSnapshot) *Discussion {
	if q := snap.DesignQA; q != nil && (q.Attempt != "" && q.Status != "进程状态待核对" ||
		snap.Design != nil && snap.Design.Session == q.ID && s.Allows(snap.Owner) && (q.NeedsAnalysis || q.Deliver && !q.SendAt.After(s.now()))) {
		return q
	}
	for _, d := range snap.Drafts {
		if d.Attempt != "" && d.Status != "进程状态待核对" {
			return d
		}
		if d.Phase == discussionCreating && d.Launch != "UNCERTAIN" {
			return d
		}
		if (s.expired(d) || d.Phase == discussionDiscarded) && d.Attempt == "" && d.Phase != discussionCreating {
			return d
		}
		if s.Allows(snap.Owner) && s.repoAllowed(d) && (d.Deliver && !d.SendAt.After(s.now()) ||
			d.ID == snap.Active && d.Attempt == "" && (d.BasisDirty || d.NeedsAnalysis)) {
			return d
		}
	}
	return nil
}

func (s *DiscussionService) work(ctx context.Context, snap discussionSnapshot, d *Discussion) {
	update := func(f func(*discussionSnapshot, *Discussion) error) error {
		return s.change(snap.Owner, func(cur *discussionSnapshot) error {
			item := cur.Drafts[d.ID]
			if d.Phase == designQuestion && cur.DesignQA != nil && cur.DesignQA.ID == d.ID {
				item = cur.DesignQA
			}
			if item == nil {
				return errDiscussionStale
			}
			return f(cur, item)
		})
	}
	switch {
	case d.Attempt != "" && d.Status != "进程状态待核对":
		s.recoverAnalysis(snap.Owner, d, update)
	case d.Phase == designQuestion:
		s.workDesignQuestion(ctx, snap, d, update)
	case d.Phase == discussionCreating && d.Launch != "UNCERTAIN":
		s.handoff(ctx, snap.Owner, d, update)
	case (s.expired(d) || d.Phase == discussionDiscarded) && d.Attempt == "" && d.Phase != discussionCreating:
		_ = update(func(cur *discussionSnapshot, live *Discussion) error {
			if live.Attempt != "" || live.Phase == discussionCreating || live.Phase != discussionDiscarded && !s.expired(live) {
				return errDiscussionStale
			}
			if cur.Active == d.ID {
				cur.Active = ""
			}
			delete(cur.Drafts, d.ID)
			return nil
		})
	// Resolve and analyze before delivery. Neither an intermediate baseline
	// nor the previous answer with new input attached is a user-facing turn.
	case d.ID == snap.Active && d.Attempt == "" && d.BasisDirty:
		s.resolveBasis(ctx, d, update)
	case d.ID == snap.Active && d.Attempt == "" && d.NeedsAnalysis:
		s.analyzeTurn(ctx, snap.Owner, d, update)
	case d.Deliver && !d.SendAt.After(s.now()):
		s.deliver(ctx, snap, d, update)
	}
}

type discussionUpdate func(func(*discussionSnapshot, *Discussion) error) error

func (s *DiscussionService) deliver(ctx context.Context, snap discussionSnapshot, d *Discussion, update discussionUpdate) {
	if !s.Allows(snap.Owner) || !s.repoAllowed(d) {
		return
	}
	view := s.view(&snap, d, d.Panel, "")
	view.PatchID = d.PatchID
	s.deliverView(ctx, snap, d, view, update)
}

func (s *DiscussionService) deliverView(ctx context.Context, snap discussionSnapshot, d *Discussion, view DiscussionView, update discussionUpdate) {
	eventKey := state.SHA256String(d.ID + "\n" + strconv.Itoa(d.Revision) + "\n" + d.Status)[:48]
	receipt, err := s.send(ctx, snap.Owner, view, eventKey)
	if ctx.Err() != nil {
		return
	}
	_ = update(func(cur *discussionSnapshot, live *Discussion) error {
		if live.Revision != d.Revision || live.Status != d.Status {
			return errDiscussionStale
		}
		if err != nil || receipt.Message == "" || receipt.Chat != snap.Owner.Chat {
			live.SendAttempts++
			live.SendAt = s.now().Add(time.Duration(live.SendAttempts) * 5 * time.Second)
			if live.SendAttempts >= 3 {
				live.Deliver = false
			}
			slog.Warn("discussion delivery failed", "discussion_id", d.ID, "attempt", live.SendAttempts)
			return nil
		}
		live.PatchID = ""
		if d.Phase == designQuestion {
			if cur.Design == nil || cur.Design.Session != d.ID {
				return staleDesign
			}
			cur.Design.ReplyID = receipt.Message
		} else if view.IsText() {
			live.ReplyID = receipt.Message
		} else {
			live.CardID = receipt.Message
		}
		live.Deliver = false
		live.SendAt = time.Time{}
		live.SendAttempts = 0
		return nil
	})
}

func (s *DiscussionService) repoBasis(ctx context.Context, alias string, b DiscussionBaseline) (DiscussionBaseline, string, error) {
	raw := s.cfg.Remote.AllowedRepos[alias]
	if raw == "" {
		return b, "", errors.New("仓库授权已撤销")
	}
	repo, err := canonicalDiscussionRepo(raw)
	if err != nil {
		return b, "", errors.New("仓库路径不可用")
	}
	b.SHA, err = gitops.DiscussionCommit(ctx, repo, b.Ref)
	if err != nil {
		return b, "", errors.New("无法解析基线提交")
	}
	cfg, err := config.Load(repo)
	if err != nil {
		return b, "", errors.New("仓库配置不可用")
	}
	cfg.RunsRoot = s.actions.runsRoot
	b.RepoHash = state.SHA256String(repo)
	b.ConfigHash = configDigest(cfg)
	if b.Command == "" {
		b.Command = strings.TrimSpace(cfg.DefaultTestCmd)
	}
	return b, repo, nil
}

func (s *DiscussionService) resolveBasis(ctx context.Context, d *Discussion, update discussionUpdate) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	b, _, err := s.repoBasis(ctx, d.Alias, d.Baseline)
	_ = update(func(_ *discussionSnapshot, live *Discussion) error {
		if live.Revision != d.Revision {
			return errDiscussionStale
		}
		live.BasisDirty = false
		// The callback already invited the user into chat. Only follow up
		// on error, new input or an explicit request to view the draft.
		quiet := !live.Deliver && !live.NeedsAnalysis
		panel := live.Panel
		live.invalidate(s.now())
		live.Panel = panel
		if err != nil {
			live.Baseline.SHA = ""
			live.Status = err.Error()
			live.NeedsAnalysis = false
			return nil
		}
		if d.Baseline.RepoHash != "" && d.Baseline.RepoHash != b.RepoHash {
			return errDiscussionStale
		}
		live.BasisChanged = false
		live.Baseline = b
		if quiet {
			live.Deliver = false
			live.ReplyID = d.ReplyID
		}
		if d.Current != nil && !live.NeedsAnalysis && d.Current.Number > 0 {
			if d.Current.Baseline.SHA != "" && d.Current.Baseline.SHA != b.SHA && len(live.Inputs) > 0 {
				live.NeedsAnalysis = true
				live.Status = "基线已变更，正在重新分析"
			} else {
				live.saveVersion(d.Current.Draft)
			}
		}
		return nil
	})
}

func (s *DiscussionService) recoverAnalysis(o DiscussionOwner, d *Discussion, update discussionUpdate) {
	boot, err := s.bootID()
	cleared := err == nil && boot != d.Boot
	if !cleared && d.PGID > 0 {
		st, _ := provider.ProbeProcessGroup(d.PGID)
		cleared = st == provider.GroupExited
	}
	if cleared {
		s.cleanupAttempt(o, d.Attempt)
	}
	_ = update(func(_ *discussionSnapshot, live *Discussion) error {
		if live.Attempt != d.Attempt {
			return errDiscussionStale
		}
		live.NeedsAnalysis = false
		live.Status = "进程状态待核对"
		if cleared {
			live.Attempt = ""
			live.PGID = 0
			live.Status = "分析已中断，可重试或修改需求"
			live.AnalysisFailed = true
		}
		live.invalidate(s.now())
		return nil
	})
}

func (s *DiscussionService) cleanupAttempt(o DiscussionOwner, attempt string) {
	if validDiscussionID(attempt) {
		if err := os.RemoveAll(filepath.Join(s.root, discussionKey(o), "attempt-"+attempt)); err != nil {
			slog.Warn("discussion attempt cleanup failed")
		}
	}
}

func (s *DiscussionService) analyzeTurn(ctx context.Context, o DiscussionOwner, d *Discussion, update discussionUpdate) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.policy.TimeoutSec)*time.Second)
	defer cancel()
	if !s.Allows(o) || !s.repoAllowed(d) {
		return
	}
	if d.Baseline.SHA == "" {
		s.analysisStatus(d, update, "基线不可用，请检查执行设置")
		return
	}
	if len(d.Versions) >= 20 {
		s.analysisStatus(d, update, "草稿版本已达上限，请另开讨论")
		return
	}
	_, repo, err := s.repoBasis(ctx, d.Alias, d.Baseline)
	if err != nil || state.SHA256String(repo) != d.Baseline.RepoHash {
		s.analysisStatus(d, update, "仓库或基线不可用，请检查执行设置")
		return
	}
	docs, err := gitops.DiscussionDocuments(ctx, repo, d.Baseline.SHA, s.policy.ContextPaths[d.Alias],
		strings.Join(d.Inputs, " "))
	if err != nil {
		s.analysisStatus(d, update, "项目资料读取失败，可重试或手动编辑")
		return
	}
	in := engine.DiscussionInput{Commit: d.Baseline.SHA, Previous: d.Analysis, Messages: d.Inputs, Documents: docs}
	in.DraftRequested = slices.ContainsFunc(d.Inputs[min(max(0, d.Processed), len(d.Inputs)):], requestsDraft)
	if d.Current != nil && (in.Previous == nil || in.Previous.Draft == nil) {
		if in.Previous == nil {
			in.Previous = &engine.RequirementAnalysis{}
		}
		in.Previous.Draft = &d.Current.Draft
	}
	s.runAnalysis(ctx, o, d, in, update)
}

func (s *DiscussionService) runAnalysis(ctx context.Context, o DiscussionOwner, d *Discussion, in engine.DiscussionInput, update discussionUpdate) {
	agent := s.cfg.ChatProvider(in.Design != nil)
	if d.Identity.ActualModel == "" || d.AnalysisProvider != agent {
		result, ok := s.call(ctx, o, d, agent, in, true, update)
		if !ok {
			return
		}
		d.Identity = result.Identity
	}
	s.call(ctx, o, d, agent, in, false, update)
}

// Accept the result in the same snapshot that clears its in-flight attempt.
// A restart must never see a completed call as unprocessed input.
func (d *Discussion) acceptAnalysis(a engine.RequirementAnalysis, in engine.DiscussionInput, now time.Time) {
	d.AnalysisFailed = false
	d.Analysis = &a
	d.Processed = len(d.Inputs)
	if d.Replies == nil {
		d.Replies = make(map[int]string)
	}
	lines := []string{a.Reply}
	for _, q := range a.Questions {
		lines = append(lines, q.Text)
		if len(q.Options) > 0 {
			lines = append(lines, strings.Join(q.Options, " / "))
		}
		if q.Recommendation != "" {
			lines = append(lines, "建议："+q.Recommendation)
		}
	}
	lines = append(lines, a.Blockers...)
	d.Replies[d.Processed] = strings.Join(lines, "\n")
	d.NeedsAnalysis = false
	d.Status = ""
	if len(in.Documents) == 0 {
		d.Status = "本轮未核对仓库资料"
	}
	if a.Draft != nil {
		if len(d.Versions) == 0 && !d.ManualMode {
			d.Baseline.Mode = a.Draft.Mode
		}
		d.saveVersion(*a.Draft)
	}
	showCard := d.Panel == "page" || in.DraftRequested
	d.invalidate(now)
	if !showCard && d.HasOpenQuestions() {
		d.Panel = "chat"
	}
}

func (s *DiscussionService) analysisStatus(d *Discussion, update discussionUpdate, status string) {
	_ = update(func(_ *discussionSnapshot, live *Discussion) error {
		if live.Revision != d.Revision {
			return errDiscussionStale
		}
		live.Status = status
		live.AnalysisFailed = true
		live.NeedsAnalysis = false
		live.invalidate(s.now())
		return nil
	})
}

func (s *DiscussionService) call(ctx context.Context, o DiscussionOwner, d *Discussion, agent config.DiscussionProviderConfig, in engine.DiscussionInput,
	probe bool, update discussionUpdate,
) (provider.RunResult, bool) {
	var out provider.RunResult
	if ctx.Err() != nil {
		return out, false
	}
	boot, err := s.bootID()
	if err != nil {
		s.analysisStatus(d, update, "无法登记分析进程")
		return out, false
	}
	id := newDiscussionID()
	dir := filepath.Join(s.root, discussionKey(o), "attempt-"+id)
	if err := privateDiscussionDir(dir); err != nil {
		s.analysisStatus(d, update, "无法准备分析目录，可重试或手动编辑")
		return out, false
	}
	prepared := false
	err = update(func(_ *discussionSnapshot, live *Discussion) error {
		if live.Revision != d.Revision || live.Attempt != "" || !live.NeedsAnalysis {
			return errDiscussionStale
		}
		if live.Calls >= s.policy.MaxCalls {
			return errors.New("analysis budget exhausted")
		}
		live.Calls++
		live.Attempt = id
		live.Boot = boot
		live.PGID = 0
		prepared = true
		return nil
	})
	if err != nil || !prepared {
		s.cleanupAttempt(o, id)
		if !errors.Is(err, errDiscussionStale) {
			s.analysisStatus(d, update, "分析额度用尽或状态无法写入")
		}
		return out, false
	}
	req := provider.RunRequest{AttemptDir: dir, AttemptID: id, OnStart: func(_, pgid int) error {
		return update(func(_ *discussionSnapshot, live *Discussion) error {
			if live.Attempt != id {
				return errDiscussionStale
			}
			live.PGID = pgid
			return nil
		})
	}}
	a, out, cleared, err := s.analyze(ctx, agent, req, in, probe)
	if cleared {
		s.cleanupAttempt(o, id)
	}
	ident := out.Identity
	valid := err == nil && cleared && ident.ActualModel != "" &&
		(probe || ident == d.Identity)
	persistErr := update(func(_ *discussionSnapshot, live *Discussion) error {
		if live.Attempt != id {
			return errDiscussionStale
		}
		if cleared {
			live.Attempt = ""
			live.PGID = 0
			if live.Phase == discussing && live.confirmable() {
				live.Phase = discussionReady
				live.invalidate(s.now())
			}
		}
		live.Usage = out.Usage
		if !cleared {
			live.NeedsAnalysis = false
			live.Status = "进程状态待核对"
			live.invalidate(s.now())
		} else if live.Revision == d.Revision {
			if !valid {
				live.NeedsAnalysis = false
				live.AnalysisFailed = true
				live.Status = "分析失败，请检查讨论 Agent 的鉴权、模型设置或输出，也可手动编辑"
				live.invalidate(s.now())
			} else if probe {
				live.Identity = ident
				live.AnalysisProvider = agent
			} else if live.Phase == designQuestion {
				if live.Replies == nil {
					live.Replies = map[int]string{}
				}
				live.Processed = len(live.Inputs)
				live.Replies[live.Processed] = a.Reply
				live.NeedsAnalysis = false
				live.invalidate(s.now())
			} else if live.Phase == discussing {
				live.acceptAnalysis(a, in, s.now())
			}
		}
		return nil
	})
	return out, valid && persistErr == nil
}

func canonicalDiscussionRepo(raw string) (string, error) {
	path, err := config.ExpandPath(raw)
	if err != nil {
		return "", err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	return filepath.Abs(path)
}
