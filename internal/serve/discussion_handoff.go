package serve

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/state"
)

func (s *DiscussionService) handoff(ctx context.Context, o DiscussionOwner, d *Discussion, update discussionUpdate) {
	if ctx.Err() != nil {
		return
	}
	if !s.Allows(o) || o.Chat == "" || !s.repoAllowed(d) || s.expired(d) ||
		!validDiscussionID(d.ID) || d.TaskID != d.LifecycleID() || !d.confirmable() ||
		d.ConfirmDigest != d.Current.Digest() || d.Current.Draft.Mode != d.Baseline.Mode ||
		(d.Launch != "RESERVED" && d.Launch != "INIT_INTENT") {
		s.handoffUnknown(d, update)
		return
	}
	expected := state.DiscussionSource{ID: d.ID, Version: d.Current.Number, Digest: d.ConfirmDigest,
		RouteHash: discussionRouteHash(o.Channel, o.App, o.User, o.Chat)}
	completed := func(_ *discussionSnapshot, live *Discussion) error {
		if live.Phase != discussionCreating || live.TaskID != d.TaskID || live.ConfirmDigest != expected.Digest ||
			(live.Launch != "INIT_INTENT" && live.Launch != "RESERVED") {
			return errDiscussionStale
		}
		live.Phase = discussionCreated
		live.Launch = "INITIALIZED"
		live.Status = "需求已确认 · " + d.TaskID
		live.invalidate(s.now())
		return nil
	}
	b := d.Baseline
	draft := d.Current.Draft
	// Quoting each supplied line keeps user text out of the task.md section grammar.
	goal := "> " + strings.ReplaceAll(strings.TrimSpace(draft.Goal), "\n", "\n> ")
	for _, group := range []struct {
		label string
		lines []string
	}{{"范围", draft.Scope}, {"约束", draft.Constraints}} {
		if len(group.lines) > 0 {
			goal += "\n\n**" + group.label + "**\n- " + strings.Join(group.lines, "\n- ")
		}
	}
	req := CreateTaskRequest{RepoAlias: d.Alias, BaseRef: b.SHA, Title: draft.Title, Goal: goal, TestCmd: b.Command, Template: "feature"}
	switch b.Mode {
	case "bug":
		req.Template = "bug"
	case "feature_design":
		req.EnableDesign = true
	case "feature_design_pause":
		req.EnableDesign = true
		req.PauseAfterDesign = true
	}
	if b.Targets != "" {
		req.HookEnv = map[string]string{"FUGA_TARGET_FILES": b.Targets}
	}
	dir := filepath.Join(s.actions.runsRoot, d.TaskID)
	matches := func(st state.TaskState) bool {
		repo, err := canonicalDiscussionRepo(st.OrigRepo)
		if err != nil || state.SHA256String(repo) != b.RepoHash || st.TaskID != d.TaskID ||
			st.DiscussionSource == nil || *st.DiscussionSource != expected || st.BaseSHA != b.SHA ||
			st.Template != req.Template || st.EnableDesignStage != req.EnableDesign || st.PauseAfterDesign != req.PauseAfterDesign ||
			!maps.Equal(st.HookEnv, req.HookEnv) || st.Title != state.NormalizeTitle(req.Title, req.Goal) ||
			st.Hashes.TestCmd != state.SHA256String(b.Command) {
			return false
		}
		path := filepath.Join(dir, "task.md")
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return false
		}
		raw, err := os.ReadFile(path)
		if err != nil || string(raw) != engine.RenderInitialTaskMD(d.TaskID, goal, draft.NonGoals, draft.Acceptance, b.Command) {
			return false
		}
		hash, err := state.HashTaskSpec(path)
		return err == nil && hash == st.Hashes.TaskSpec
	}
	// An existing path or an initialization intent permits reconciliation only.
	_, statErr := os.Lstat(dir)
	if d.Launch != "RESERVED" || !errors.Is(statErr, os.ErrNotExist) {
		st, err := s.loadDiscussionTask(d.TaskID)
		if err == nil && matches(st) && s.watcher.registerTaskRoute(d.TaskID, o.Channel, o.Chat, "", "", true) == nil {
			_ = update(completed)
			return
		}
		s.handoffUnknown(d, update)
		return
	}
	reopen := func(moved bool) {
		_ = update(func(snap *discussionSnapshot, live *Discussion) error {
			if live.Phase != discussionCreating || live.Launch != "RESERVED" || live.TaskID != d.TaskID {
				return errDiscussionStale
			}
			live.Phase = discussionPaused
			if snap.Active == "" || snap.Active == live.ID {
				snap.Active = live.ID
				snap.Activated = s.now().Truncate(time.Millisecond)
				live.Phase = discussing
			}
			live.Launch, live.TaskID, live.ConfirmDigest, live.ConfirmCard = "", "", "", ""
			live.BasisDirty = !moved
			live.BasisChanged = moved
			live.Status = "启动前校验失败，请检查基线与执行设置后重新确认"
			if moved {
				live.Status = "基线已移动，请在调整配置中固定原提交，或保存设置以使用新提交"
			}
			live.invalidate(s.now())
			return nil
		})
	}
	actual, _, err := s.repoBasis(ctx, d.Alias, b)
	if ctx.Err() != nil {
		return
	}
	if err != nil || actual != b {
		reopen(err == nil && actual.SHA != b.SHA)
		return
	}
	intent := false
	reserved := &reservedCreation{
		id: d.TaskID, source: expected, nonGoals: draft.NonGoals, acceptance: draft.Acceptance,
		beforeInit: func(cfg config.Config, path string) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			repo, err := filepath.EvalSymlinks(path)
			if err != nil {
				return err
			}
			repo, err = filepath.Abs(repo)
			if err != nil {
				return err
			}
			if state.SHA256String(repo) != b.RepoHash || configDigest(cfg) != b.ConfigHash {
				return errors.New("confirmed repository configuration changed")
			}
			if err := s.watcher.registerTaskRoute(d.TaskID, o.Channel, o.Chat, "", "", true); err != nil {
				return err
			}
			err = update(func(_ *discussionSnapshot, live *Discussion) error {
				if live.Launch != "RESERVED" || live.Phase != discussionCreating || live.ConfirmDigest != d.ConfirmDigest || live.TaskID != d.TaskID {
					return errDiscussionStale
				}
				live.Launch = "INIT_INTENT"
				return nil
			})
			intent = err == nil
			return err
		},
		afterInit: func(st state.TaskState) error {
			if !matches(st) {
				return errors.New("initialized discussion task differs")
			}
			return update(completed)
		},
	}
	st, err := s.actions.createAndStart(req, reserved)
	if err == nil || st.TaskID != "" || errors.Is(err, ErrShuttingDown) {
		return
	}
	if ctx.Err() != nil {
		return
	}
	if !intent {
		reopen(false)
		return
	}
	s.handoffUnknown(d, update)
}

func (s *DiscussionService) loadDiscussionTask(id string) (state.TaskState, error) {
	dir, err := resolveTaskDir(s.actions.runsRoot, id)
	if err != nil {
		return state.TaskState{}, err
	}
	info, err := os.Lstat(state.StatePath(dir))
	if err != nil || !info.Mode().IsRegular() {
		return state.TaskState{}, errors.New("invalid discussion task state file")
	}
	st, err := state.Load(dir)
	if err != nil {
		return state.TaskState{}, err
	}
	if st.ProcessState != state.ProcessIdle && !s.actions.Jobs().IsActive(id) {
		return state.TaskState{}, errors.New("unverified discussion task process")
	}
	return st, nil
}

func configDigest(cfg config.Config) string {
	cfg.Remote = config.RemoteConfig{}
	data, _ := json.Marshal(cfg)
	if len(cfg.StageAgents) > 0 {
		stages, _ := json.Marshal(cfg.StageAgents)
		data = append(data, stages...)
	}
	return state.SHA256String(string(data))
}

func discussionRouteHash(channel, app, user, chat string) string {
	route, _ := json.Marshal([]string{channel, app, user, chat})
	return state.SHA256String(string(route))
}

func (s *DiscussionService) handoffUnknown(d *Discussion, update discussionUpdate) {
	slog.Warn("discussion handoff requires reconciliation", "discussion_id", d.ID, "task_id", d.TaskID)
	_ = update(func(_ *discussionSnapshot, live *Discussion) error {
		if live.Phase != discussionCreating || live.TaskID != d.TaskID {
			return errDiscussionStale
		}
		live.Launch = "UNCERTAIN"
		live.Status = "建单结果待核对"
		live.Deliver = true
		live.SendAt = s.now()
		live.SendAttempts = 0
		return nil
	})
}
