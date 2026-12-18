package serve

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/gitops"
	"fuga/internal/provider"
	"fuga/internal/state"
)

const (
	discussing          = "DISCUSSING"
	discussionReady     = "READY"
	discussionPaused    = "PAUSED"
	discussionCreating  = "CREATING"
	discussionCreated   = "CREATED"
	discussionDiscarded = "CANCELLED"

	studioStateLimit = 12 << 20
	maxFullDesignCap = 24000
)

type discussionAnalyze func(context.Context, config.DiscussionProviderConfig, provider.RunRequest,
	engine.DiscussionInput, bool,
) (engine.RequirementAnalysis, provider.RunResult, bool, error)

// DiscussionProgress summarizes a pre-engine requirement draft for task list views and CLI status.
type DiscussionProgress struct {
	Phase   string `json:"phase"`
	Repo    string `json:"repo_alias"`
	Inputs  int    `json:"inputs"`
	Version int    `json:"version"`
}

type DiscussionBaseline struct {
	Ref        string `json:"ref"`
	SHA        string `json:"sha"`
	RepoHash   string `json:"repo_hash,omitempty"`
	ConfigHash string `json:"config_hash,omitempty"`
	Command    string `json:"command"`
	Targets    string `json:"targets,omitempty"`
	Mode       string `json:"mode"`
	Pinned     bool   `json:"pinned,omitempty"`
}

type DiscussionVersion struct {
	Number   int                     `json:"number"`
	Draft    engine.RequirementDraft `json:"draft"`
	Baseline DiscussionBaseline      `json:"baseline"`
	DigestV  string                  `json:"digest,omitempty"`
}

func (v DiscussionVersion) Digest() string {
	copyV := DiscussionVersion{Number: v.Number, Draft: v.Draft, Baseline: v.Baseline}
	raw, _ := json.Marshal(copyV)
	return state.SHA256String(string(raw))
}

type StudioQuestion struct {
	Text           string   `json:"text"`
	Options        []string `json:"options,omitempty"`
	Recommendation string   `json:"recommendation,omitempty"`
	Reason         string   `json:"reason,omitempty"`
}

type StudioEvidence struct {
	Path  string `json:"path"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

type StudioTurn struct {
	Role         string           `json:"role"` // "user" | "assistant"
	Text         string           `json:"text"`
	Questions    []StudioQuestion `json:"questions,omitempty"`
	Blockers     []string         `json:"blockers,omitempty"`
	Evidence     []StudioEvidence `json:"evidence,omitempty"`
	DraftVersion int              `json:"draft_version,omitempty"`
	CreatedAt    string           `json:"created_at"`
}

type StudioDraft struct {
	ID             string                      `json:"id"`
	LifecycleTask  string                      `json:"lifecycle_task_id"`
	Alias          string                      `json:"repo_alias"`
	Phase          string                      `json:"phase"`
	DisplayPhase   string                      `json:"display_phase"`
	Revision       int                         `json:"revision"`
	Updated        time.Time                   `json:"updated_at"`
	SourceTask     string                      `json:"source_task,omitempty"`
	Status         string                      `json:"status,omitempty"`
	Calls          int                         `json:"calls"`
	MaxCalls       int                         `json:"max_calls"`
	Baseline       DiscussionBaseline          `json:"baseline"`
	Current        *DiscussionVersion          `json:"current,omitempty"`
	Versions       []DiscussionVersion         `json:"versions,omitempty"`
	Analysis       *engine.RequirementAnalysis `json:"analysis,omitempty"`
	Inputs         []string                    `json:"inputs,omitempty"`
	Turns          []StudioTurn                `json:"turns,omitempty"`
	Processed      int                         `json:"processed"`
	DraftRequested bool                        `json:"draft_requested,omitempty"`
	BasisDirty     bool                        `json:"basis_dirty,omitempty"`
	BasisChanged   bool                        `json:"basis_changed,omitempty"`
	ManualMode     bool                        `json:"manual_mode,omitempty"`
	NeedsAnalysis  bool                        `json:"needs_analysis,omitempty"`
	AnalysisFailed bool                        `json:"analysis_failed,omitempty"`
	Confirmable    bool                        `json:"confirmable"`
	TaskID         string                      `json:"task_id,omitempty"`
	Launch         string                      `json:"launch,omitempty"`
	ConfirmDigest  string                      `json:"confirm_digest,omitempty"`

	Attempt          string                          `json:"attempt,omitempty"`
	Boot             string                          `json:"boot,omitempty"`
	PGID             int                             `json:"pgid,omitempty"`
	Identity         provider.ModelIdentity          `json:"identity,omitempty"`
	AnalysisProvider config.DiscussionProviderConfig `json:"analysis_provider,omitempty"`
	Usage            provider.Usage                  `json:"usage,omitempty"`
}

func (d *StudioDraft) LifecycleID() string { return "disc-" + d.ID }

func (d *StudioDraft) HasOpenQuestions() bool {
	a := d.Analysis
	return a != nil && (a.Kind != "draft" || len(a.Questions) > 0 || len(a.Blockers) > 0)
}

func (d *StudioDraft) confirmable() bool {
	return d.Current != nil && d.Current.Draft.Valid() && d.Current.Number > 0 &&
		d.Current.Baseline == d.Baseline && d.Baseline.SHA != "" && d.Baseline.Command != "" &&
		!d.BasisDirty && !d.BasisChanged && !d.NeedsAnalysis && d.Attempt == "" &&
		d.Processed == len(d.Inputs) && !d.HasOpenQuestions()
}

func (d *StudioDraft) PhaseForDisplay() string {
	switch {
	case d.Launch == "UNCERTAIN" || (d.Attempt != "" && d.Status == "进程状态待核对"):
		return "UNCERTAIN"
	case d.Phase != discussing:
		return d.Phase
	case d.NeedsAnalysis || d.BasisDirty || d.Attempt != "":
		return "ANALYZING"
	case d.AnalysisFailed || d.BasisChanged || d.Baseline.SHA == "":
		return "BLOCKED"
	case !d.HasOpenQuestions() && d.Current != nil && d.Current.Number > 0 && d.Baseline.Command == "":
		return "SETTINGS"
	}
	return d.Phase
}

func (d *StudioDraft) hydrateView(maxCalls int) *StudioDraft {
	if d == nil {
		return nil
	}
	cp := *d
	cp.LifecycleTask = d.LifecycleID()
	cp.MaxCalls = maxCalls
	cp.DisplayPhase = d.PhaseForDisplay()
	cp.Confirmable = d.confirmable()
	if d.Current != nil {
		cur := *d.Current
		cur.DigestV = cur.Digest()
		cp.Current = &cur
	}
	return &cp
}

func (d *StudioDraft) saveVersion(draft engine.RequirementDraft) {
	draft.Mode = d.Baseline.Mode
	next := DiscussionVersion{Number: len(d.Versions) + 1, Draft: draft, Baseline: d.Baseline}
	next.DigestV = next.Digest()
	if d.Current == nil || d.Current.Digest() != (DiscussionVersion{
		Number: d.Current.Number, Draft: draft, Baseline: d.Baseline,
	}).Digest() {
		d.Versions = append(d.Versions, next)
		d.Current = &next
	}
	if d.confirmable() {
		d.Phase = discussionReady
	}
}

type DesignCopilotTurn struct {
	Question      string `json:"question"`
	Reply         string `json:"reply"`
	SuggestedNote string `json:"suggested_note,omitempty"`
	CreatedAt     string `json:"created_at"`
}

type DesignCopilotSession struct {
	TaskID           string              `json:"task_id"`
	Target           engine.DesignTarget `json:"target"`
	Turns            []DesignCopilotTurn `json:"turns,omitempty"`
	Notes            []string            `json:"notes,omitempty"`
	PendingQuestion  string              `json:"pending_question,omitempty"`
	AutoStagePending bool                `json:"auto_stage_pending,omitempty"`
	Status           string              `json:"status,omitempty"`
	Calls            int                 `json:"calls"`
	MaxCalls         int                 `json:"max_calls"`
	Analyzing        bool                `json:"analyzing"`
	Updated          time.Time           `json:"updated_at"`

	Attempt          string                          `json:"attempt,omitempty"`
	Boot             string                          `json:"boot,omitempty"`
	PGID             int                             `json:"pgid,omitempty"`
	Identity         provider.ModelIdentity          `json:"identity,omitempty"`
	AnalysisProvider config.DiscussionProviderConfig `json:"analysis_provider,omitempty"`
}

type studioSnapshot struct {
	Version        int                              `json:"version"`
	Drafts         map[string]*StudioDraft          `json:"drafts"`
	DesignSessions map[string]*DesignCopilotSession `json:"design_sessions,omitempty"`
}

type StudioDraftPatch struct {
	Draft    *engine.RequirementDraft `json:"draft,omitempty"`
	Mode     *string                  `json:"mode,omitempty"`
	Ref      *string                  `json:"ref,omitempty"`
	Command  *string                  `json:"command,omitempty"`
	Targets  *string                  `json:"targets,omitempty"`
	PinSHA   bool                     `json:"pin_sha,omitempty"`
	RetryLLM bool                     `json:"retry_analysis,omitempty"`
}

// StudioError represents a safe user-facing validation or state error from the Web Studio.
type StudioError struct {
	Status int
	Code   string
	Msg    string
}

func (e *StudioError) Error() string { return e.Msg }

func badStudioReq(msg string) error {
	return &StudioError{Status: 400, Code: "INVALID_INPUT", Msg: msg}
}

func conflictStudioErr(msg string) error {
	return &StudioError{Status: 409, Code: "CONFLICT", Msg: msg}
}

type studioJob struct {
	key    string
	cancel context.CancelFunc
}

// DiscussionService powers the Web-native Requirement Studio and Design Co-pilot.
type DiscussionService struct {
	root    string
	cfg     config.Config
	policy  config.DiscussionConfig
	actions *ActionService
	hub     *TaskEventHub
	lock    *engine.TaskLock

	mu      sync.Mutex
	busy    map[string]context.CancelFunc
	wake    chan struct{}
	now     func() time.Time
	analyze discussionAnalyze
	bootID  func() (string, error)
}

func NewDiscussionService(root string, cfg config.Config, actions *ActionService, hub *TaskEventHub) (*DiscussionService, error) {
	if err := privateStudioDir(root); err != nil {
		return nil, err
	}
	lock, err := engine.AcquireTaskLock(root, "web-studio", "", time.Now())
	if err != nil {
		return nil, err
	}
	svc := &DiscussionService{
		root:    root,
		cfg:     cfg,
		policy:  cfg.Remote.Discussion.WithDefaults(),
		actions: actions,
		hub:     hub,
		lock:    lock,
		busy:    make(map[string]context.CancelFunc),
		wake:    make(chan struct{}, 1),
		now:     time.Now,
		analyze: engine.AnalyzeDiscussion,
		bootID:  provider.CurrentBootID,
	}
	if err := svc.reconcileOnStart(); err != nil {
		_ = lock.Release()
		return nil, err
	}
	return svc, nil
}

func (s *DiscussionService) Close() {
	if s != nil && s.lock != nil {
		_ = s.lock.Release()
	}
}

func (s *DiscussionService) Enabled() bool {
	return s != nil && s.cfg.Remote.Discussion.Enabled
}

func (s *DiscussionService) reconcileOnStart() error {
	return s.change(func(snap *studioSnapshot) error {
		for _, d := range snap.Drafts {
			if d.Phase == discussionCreating && d.Status == "建单结果待核对" {
				d.Launch = "UNCERTAIN"
			}
		}
		return nil
	})
}

func (s *DiscussionService) stateFile() string {
	return filepath.Join(s.root, "studio.json")
}

func (s *DiscussionService) loadLocked() (studioSnapshot, error) {
	snap := studioSnapshot{
		Version:        2,
		Drafts:         map[string]*StudioDraft{},
		DesignSessions: map[string]*DesignCopilotSession{},
	}
	f, err := os.OpenFile(s.stateFile(), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snap, nil
		}
		return snap, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() > studioStateLimit {
		return snap, errors.New("unsafe studio state file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, studioStateLimit+1))
	if err != nil {
		return snap, err
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		return snap, err
	}
	if snap.Drafts == nil {
		snap.Drafts = map[string]*StudioDraft{}
	}
	if snap.DesignSessions == nil {
		snap.DesignSessions = map[string]*DesignCopilotSession{}
	}
	return snap, nil
}

func (s *DiscussionService) saveLocked(snap studioSnapshot) error {
	snap.Version = 2
	body, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	if len(body) > studioStateLimit {
		return errors.New("studio storage limit reached")
	}
	tmp, err := os.CreateTemp(s.root, ".studio-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, s.stateFile())
}

func (s *DiscussionService) change(fn func(*studioSnapshot) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, err := s.loadLocked()
	if err != nil {
		return err
	}
	if err := fn(&snap); err != nil {
		return err
	}
	return s.saveLocked(snap)
}

func (s *DiscussionService) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *DiscussionService) notifyDraft(id string) {
	if s.hub != nil {
		s.hub.PublishGlobal(GlobalEvent{
			Kind:         "studio_updated",
			DiscussionID: id,
			TaskID:       "disc-" + id,
			TS:           s.now().Format(time.RFC3339),
		})
	}
}

func (s *DiscussionService) notifyCopilot(taskID string) {
	if s.hub != nil {
		s.hub.PublishGlobal(GlobalEvent{
			Kind:   "copilot_updated",
			TaskID: taskID,
			TS:     s.now().Format(time.RFC3339),
		})
	}
}

func normalizeDraftID(raw string) string {
	id := strings.TrimSpace(raw)
	id = strings.TrimPrefix(id, "disc-")
	return id
}

func validDiscussionID(id string) bool {
	_, err := hex.DecodeString(id)
	return len(id) == 32 && err == nil
}

func newDiscussionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func privateStudioDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("unsafe studio directory")
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func validStudioText(v string, maxRunes int) bool {
	if strings.TrimSpace(v) == "" || len([]rune(v)) > maxRunes {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}

func canonicalStudioRepo(raw string) (string, error) {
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

func (s *DiscussionService) repoAllowed(d *StudioDraft) bool {
	path, ok := s.cfg.Remote.AllowedRepos[d.Alias]
	if !ok || path == "" {
		return false
	}
	if d.Baseline.RepoHash == "" {
		return true
	}
	resolved, err := canonicalStudioRepo(path)
	return err == nil && state.SHA256String(resolved) == d.Baseline.RepoHash
}

func (s *DiscussionService) expired(d *StudioDraft) bool {
	return s.now().Sub(d.Updated) > time.Duration(s.policy.RetentionDays)*24*time.Hour
}

// CreateDraft opens a new requirement discussion draft (optionally seeded with an initial message or source task).
func (s *DiscussionService) CreateDraft(alias, initialText, sourceTask string) (*StudioDraft, error) {
	if !s.Enabled() {
		return nil, badStudioReq("需求讨论功能已在全局配置中关闭，请使用极速建单")
	}
	alias = strings.TrimSpace(alias)
	rawPath := s.cfg.Remote.AllowedRepos[alias]
	if alias == "" || rawPath == "" {
		return nil, badStudioReq("请选择已授权的目标仓库")
	}
	repo, err := canonicalStudioRepo(rawPath)
	if err != nil {
		return nil, badStudioReq("目标仓库路径不可用")
	}
	initialText = strings.TrimSpace(strings.ReplaceAll(initialText, "\r\n", "\n"))
	if initialText != "" && !validStudioText(initialText, 4000) {
		return nil, badStudioReq("需求内容需在 4000 字以内且不含非法控制字符")
	}

	var defaultCmd string
	if rcfg, cerr := config.Load(repo); cerr == nil {
		defaultCmd = strings.TrimSpace(rcfg.DefaultTestCmd)
	}
	if defaultCmd == "" {
		detCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defaultCmd = gitops.DetectDefaultTestCmd(detCtx, repo, "HEAD")
		cancel()
	}

	var out *StudioDraft
	now := s.now()
	err = s.change(func(snap *studioSnapshot) error {
		activeCount := 0
		for _, item := range snap.Drafts {
			if item.Phase != discussionCreated && item.Phase != discussionDiscarded && !s.expired(item) {
				activeCount++
			}
		}
		if activeCount >= 20 {
			return conflictStudioErr("未完成草稿数量已达上限（20 个），请先启动或清理旧草稿")
		}
		d := &StudioDraft{
			ID:         newDiscussionID(),
			Alias:      alias,
			Phase:      discussing,
			Revision:   1,
			Updated:    now,
			SourceTask: strings.TrimSpace(sourceTask),
			Baseline: DiscussionBaseline{
				Ref:      "HEAD",
				Mode:     "feature_design_pause",
				RepoHash: state.SHA256String(repo),
				Command:  defaultCmd,
			},
			BasisDirty: true,
		}
		if initialText != "" {
			d.Inputs = append(d.Inputs, initialText)
			d.Turns = append(d.Turns, StudioTurn{
				Role:      "user",
				Text:      initialText,
				CreatedAt: now.Format(time.RFC3339),
			})
			d.NeedsAnalysis = true
		}
		snap.Drafts[d.ID] = d
		out = d.hydrateView(s.policy.MaxCalls)
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.notifyDraft(out.ID)
	s.signal()
	return out, nil
}

func (s *DiscussionService) GetDraft(rawID string) (*StudioDraft, error) {
	id := normalizeDraftID(rawID)
	if !validDiscussionID(id) {
		return nil, errNotFound
	}
	s.mu.Lock()
	snap, err := s.loadLocked()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	d := snap.Drafts[id]
	if d == nil || d.Phase == discussionDiscarded || !s.repoAllowed(d) || (s.expired(d) && d.Phase != discussionCreating && d.Attempt == "") {
		return nil, errNotFound
	}
	return d.hydrateView(s.policy.MaxCalls), nil
}

func (s *DiscussionService) ListDrafts() []*StudioDraft {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	snap, err := s.loadLocked()
	s.mu.Unlock()
	if err != nil {
		return nil
	}
	var list []*StudioDraft
	for _, d := range snap.Drafts {
		if d.Phase == discussionDiscarded || !s.repoAllowed(d) || (s.expired(d) && d.Phase != discussionCreating && d.Attempt == "") {
			continue
		}
		list = append(list, d.hydrateView(s.policy.MaxCalls))
	}
	slices.SortFunc(list, func(a, b *StudioDraft) int { return b.Updated.Compare(a.Updated) })
	return list
}

func (s *DiscussionService) AddDraftMessage(rawID, text string, draftRequested bool) (*StudioDraft, error) {
	if !s.Enabled() {
		return nil, badStudioReq("需求讨论未启用")
	}
	id := normalizeDraftID(rawID)
	if !validDiscussionID(id) {
		return nil, errNotFound
	}
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if text == "" && draftRequested {
		text = "请按当前讨论与推荐建议直接整理完整需求草稿。"
	}
	if !validStudioText(text, 4000) {
		return nil, badStudioReq("请输入有效的需求补充或答复（4000 字以内）")
	}

	var out *StudioDraft
	now := s.now()
	err := s.change(func(snap *studioSnapshot) error {
		d := snap.Drafts[id]
		if d == nil || d.Phase == discussionDiscarded || !s.repoAllowed(d) || s.expired(d) {
			return errNotFound
		}
		if d.Phase == discussionCreating || d.Phase == discussionCreated {
			return conflictStudioErr("该需求草稿已确认移交研发引擎，请打开对应任务页面查看")
		}
		if len(d.Versions) >= 20 || len(d.Inputs) >= 100 {
			return conflictStudioErr("当前讨论轮次已达上限，请直接手动微调草稿并启动")
		}
		if d.Calls >= s.policy.MaxCalls {
			return conflictStudioErr("分析调用次数已达上限，请直接手动微调草稿并启动")
		}
		d.Inputs = append(d.Inputs, text)
		d.Turns = append(d.Turns, StudioTurn{
			Role:      "user",
			Text:      text,
			CreatedAt: now.Format(time.RFC3339),
		})
		d.Phase = discussing
		d.NeedsAnalysis = true
		d.DraftRequested = d.DraftRequested || draftRequested
		d.AnalysisFailed = false
		d.Status = ""
		d.Revision++
		d.Updated = now
		out = d.hydrateView(s.policy.MaxCalls)
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.notifyDraft(id)
	s.signal()
	return out, nil
}

func (s *DiscussionService) PatchDraft(rawID string, p StudioDraftPatch) (*StudioDraft, error) {
	id := normalizeDraftID(rawID)
	if !validDiscussionID(id) {
		return nil, errNotFound
	}
	var out *StudioDraft
	var cancelRunning bool
	now := s.now()
	err := s.change(func(snap *studioSnapshot) error {
		d := snap.Drafts[id]
		if d == nil || d.Phase == discussionDiscarded || !s.repoAllowed(d) || s.expired(d) {
			return errNotFound
		}
		if d.Phase == discussionCreating || d.Phase == discussionCreated {
			return conflictStudioErr("该需求草稿已确认启动，不可再修改")
		}

		if p.Mode != nil {
			m := strings.TrimSpace(*p.Mode)
			switch m {
			case "feature", "feature_design", "feature_design_pause", "bug":
				d.Baseline.Mode = m
				d.ManualMode = true
			default:
				return badStudioReq("无效的流程模板")
			}
		}
		if p.Ref != nil {
			ref := strings.TrimSpace(*p.Ref)
			if ref == "" {
				ref = "HEAD"
			}
			if len(ref) > 256 {
				return badStudioReq("基线引用过长")
			}
			if ref != d.Baseline.Ref {
				d.Baseline.Ref = ref
				d.Baseline.Pinned = false
				d.Baseline.SHA = ""
				d.BasisDirty = true
			}
		}
		if p.PinSHA && d.Baseline.SHA != "" {
			d.Baseline.Ref = d.Baseline.SHA
			d.Baseline.Pinned = true
			d.BasisDirty = true
		}
		if p.Command != nil {
			cmd := strings.TrimSpace(*p.Command)
			if len([]rune(cmd)) > 1000 || strings.ContainsAny(cmd, "\r\n\x00") {
				return badStudioReq("验证命令无效或过长")
			}
			d.Baseline.Command = cmd
			d.BasisDirty = true
		}
		if p.Targets != nil {
			targets := strings.TrimSpace(*p.Targets)
			if len([]rune(targets)) > 1000 {
				return badStudioReq("涉及路径超出长度限制")
			}
			for _, part := range strings.Split(targets, ",") {
				part = strings.TrimSpace(part)
				if part != "" && !config.ValidDiscussionPath(strings.TrimSuffix(part, "/**")) {
					return badStudioReq("涉及路径必须为合法的仓库相对路径")
				}
			}
			d.Baseline.Targets = targets
		}

		if p.Draft != nil {
			draft := *p.Draft
			draft.Title = strings.TrimSpace(draft.Title)
			draft.Goal = strings.TrimSpace(draft.Goal)
			draft.Mode = d.Baseline.Mode
			if !draft.Valid() {
				return badStudioReq("请完整填写标题、目标、至少一项范围与至少一项验收条件")
			}
			if len(d.Versions) >= 20 {
				return conflictStudioErr("草稿版本数已达上限（20 版）")
			}
			d.Analysis = nil
			d.AnalysisFailed = false
			d.NeedsAnalysis = false
			d.Processed = len(d.Inputs)
			d.saveVersion(draft)
			d.Status = "已保存手动修改"
			cancelRunning = true
		} else if p.RetryLLM {
			if d.Calls >= s.policy.MaxCalls {
				return conflictStudioErr("分析调用次数已达上限，请直接手动编辑草稿")
			}
			if len(d.Inputs) == 0 {
				return badStudioReq("请先输入需求描述")
			}
			d.NeedsAnalysis = true
			d.AnalysisFailed = false
			d.Status = ""
			d.Phase = discussing
		} else if d.Current != nil && !d.BasisDirty {
			d.saveVersion(d.Current.Draft)
		}

		if d.confirmable() {
			d.Phase = discussionReady
		} else if d.Phase == discussionReady {
			d.Phase = discussing
		}
		d.Revision++
		d.Updated = now
		out = d.hydrateView(s.policy.MaxCalls)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if cancelRunning {
		s.stopJob("draft:" + id)
	}
	s.notifyDraft(id)
	s.signal()
	return out, nil
}

func (s *DiscussionService) ConfirmDraft(rawID, digest string) (*StudioDraft, error) {
	id := normalizeDraftID(rawID)
	if !validDiscussionID(id) {
		return nil, errNotFound
	}
	digest = strings.TrimSpace(digest)
	var out *StudioDraft
	now := s.now()
	err := s.change(func(snap *studioSnapshot) error {
		d := snap.Drafts[id]
		if d == nil || d.Phase == discussionDiscarded || !s.repoAllowed(d) || s.expired(d) {
			return errNotFound
		}
		if d.Phase == discussionCreated || d.Phase == discussionCreating {
			out = d.hydrateView(s.policy.MaxCalls)
			return nil
		}
		if !d.confirmable() {
			if d.Baseline.Command == "" {
				return badStudioReq("请先填写或确认工程验证命令后再启动")
			}
			return conflictStudioErr("当前草稿仍有未确认事项或正在分析中，请核对最新草稿后再确认")
		}
		if digest != "" && d.Current.Digest() != digest {
			return conflictStudioErr("草稿版本已更新，请核对最新内容后再确认启动")
		}
		d.Phase = discussionCreating
		d.ConfirmDigest = d.Current.Digest()
		d.TaskID = d.LifecycleID()
		d.Launch = "RESERVED"
		d.Revision++
		d.Updated = now
		out = d.hydrateView(s.policy.MaxCalls)
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.notifyDraft(id)
	s.signal()
	return out, nil
}

func (s *DiscussionService) DiscardDraft(rawID string) error {
	id := normalizeDraftID(rawID)
	if !validDiscussionID(id) {
		return errNotFound
	}
	err := s.change(func(snap *studioSnapshot) error {
		d := snap.Drafts[id]
		if d == nil {
			return errNotFound
		}
		if d.Phase == discussionCreating || d.Phase == discussionCreated {
			return conflictStudioErr("已启动研发的任务不能作为草稿丢弃")
		}
		d.Phase = discussionDiscarded
		d.Updated = s.now()
		return nil
	})
	if err == nil {
		s.stopJob("draft:" + id)
		s.notifyDraft(id)
		s.signal()
	}
	return err
}

// ---------- Design Co-pilot (Persistent Web Design Q&A + Staged Notes) ----------

func (s *DiscussionService) currentDesignTarget(taskID string) (state.TaskState, engine.DesignTarget, error) {
	if s.actions == nil || s.actions.Jobs().IsActive(taskID) {
		return state.TaskState{}, engine.DesignTarget{}, conflictStudioErr("任务当前正在运行中，请等待设计暂停后再操作")
	}
	taskDir, err := resolveTaskDir(s.actions.runsRoot, taskID)
	if err != nil {
		return state.TaskState{}, engine.DesignTarget{}, err
	}
	st, err := state.Load(taskDir)
	if err != nil {
		return state.TaskState{}, engine.DesignTarget{}, err
	}
	target := engine.DesignTarget{
		TaskID:  st.TaskID,
		Seq:     st.TransitionSeq,
		Version: st.Version,
		Hash:    st.Hashes.DesignMD,
	}
	if !target.Matches(st, taskDir) {
		return st, target, conflictStudioErr("当前任务不在「等待确认设计」状态，或设计文件已变更")
	}
	return st, target, nil
}

func (s *DiscussionService) GetDesignCopilot(taskID string) (*DesignCopilotSession, error) {
	_, target, err := s.currentDesignTarget(taskID)
	if err != nil {
		return nil, err
	}
	var out *DesignCopilotSession
	err = s.change(func(snap *studioSnapshot) error {
		sess := snap.DesignSessions[taskID]
		if sess == nil || sess.Target != target {
			sess = &DesignCopilotSession{
				TaskID:   taskID,
				Target:   target,
				Notes:    []string{},
				Turns:    []DesignCopilotTurn{},
				MaxCalls: s.policy.MaxCalls,
				Updated:  s.now(),
			}
			snap.DesignSessions[taskID] = sess
		}
		cp := *sess
		cp.MaxCalls = s.policy.MaxCalls
		cp.Analyzing = sess.PendingQuestion != "" || sess.Attempt != ""
		out = &cp
		return nil
	})
	return out, err
}

func (s *DiscussionService) AskDesignCopilot(taskID, question string, autoStage bool) (*DesignCopilotSession, error) {
	if !s.Enabled() {
		return nil, badStudioReq("讨论模型未启用，请直接填写设计修改意见提交")
	}
	_, target, err := s.currentDesignTarget(taskID)
	if err != nil {
		return nil, err
	}
	question = strings.TrimSpace(strings.ReplaceAll(question, "\r\n", "\n"))
	if !validStudioText(question, 2000) {
		return nil, badStudioReq("请输入有效的提问或设计调整想法（2000 字以内）")
	}
	var out *DesignCopilotSession
	now := s.now()
	err = s.change(func(snap *studioSnapshot) error {
		sess := snap.DesignSessions[taskID]
		if sess == nil || sess.Target != target {
			sess = &DesignCopilotSession{TaskID: taskID, Target: target, MaxCalls: s.policy.MaxCalls}
			snap.DesignSessions[taskID] = sess
		}
		if sess.PendingQuestion != "" || sess.Attempt != "" {
			return conflictStudioErr("上一条设计问答仍在思考中，请稍候")
		}
		if sess.Calls >= s.policy.MaxCalls {
			return conflictStudioErr("当前设计问答调用已达上限，可直接编辑下方修改清单并提交")
		}
		sess.PendingQuestion = question
		sess.AutoStagePending = autoStage
		sess.Status = ""
		sess.Updated = now
		cp := *sess
		cp.MaxCalls = s.policy.MaxCalls
		cp.Analyzing = true
		out = &cp
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.notifyCopilot(taskID)
	s.signal()
	return out, nil
}

func (s *DiscussionService) SetDesignNotes(taskID string, notes []string) (*DesignCopilotSession, error) {
	_, target, err := s.currentDesignTarget(taskID)
	if err != nil {
		return nil, err
	}
	cleaned := make([]string, 0, len(notes))
	for _, n := range notes {
		n = strings.TrimSpace(strings.ReplaceAll(n, "\r\n", "\n"))
		if n == "" {
			continue
		}
		if !validStudioText(n, 1500) {
			return nil, badStudioReq("单条设计修改意见需在 1500 字以内")
		}
		cleaned = append(cleaned, n)
	}
	if len(cleaned) > 50 || len([]rune(strings.Join(cleaned, "\n\n"))) > 3000 {
		return nil, badStudioReq("设计修改意见合计上限为 50 条、3000 字")
	}
	var out *DesignCopilotSession
	err = s.change(func(snap *studioSnapshot) error {
		sess := snap.DesignSessions[taskID]
		if sess == nil || sess.Target != target {
			sess = &DesignCopilotSession{TaskID: taskID, Target: target}
			snap.DesignSessions[taskID] = sess
		}
		sess.Notes = cleaned
		sess.Updated = s.now()
		cp := *sess
		cp.MaxCalls = s.policy.MaxCalls
		cp.Analyzing = sess.PendingQuestion != "" || sess.Attempt != ""
		out = &cp
		return nil
	})
	if err == nil {
		s.notifyCopilot(taskID)
	}
	return out, err
}

func (s *DiscussionService) SubmitDesignNotes(taskID string) error {
	_, target, err := s.currentDesignTarget(taskID)
	if err != nil {
		return err
	}
	var notes []string
	err = s.change(func(snap *studioSnapshot) error {
		sess := snap.DesignSessions[taskID]
		if sess == nil || sess.Target != target || len(sess.Notes) == 0 {
			return badStudioReq("待提交的设计修改清单为空，请先添加修改意见")
		}
		if sess.Attempt != "" {
			return conflictStudioErr("设计副驾正在分析中，请等待回复后再提交")
		}
		notes = slices.Clone(sess.Notes)
		return nil
	})
	if err != nil {
		return err
	}
	feedback := strings.Join(notes, "\n\n")
	eng := engine.New(s.actions.baseCfg, nil, nil)
	if _, err := eng.UpdateDesignDecision(target, feedback); err != nil {
		return err
	}
	_ = s.change(func(snap *studioSnapshot) error {
		delete(snap.DesignSessions, taskID)
		return nil
	})
	s.notifyCopilot(taskID)
	return s.actions.StartResume(taskID, "")
}

// ---------- Task List Projection & Background Worker ----------

func (s *DiscussionService) PendingTasks() []TaskSummary {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	snap, err := s.loadLocked()
	s.mu.Unlock()
	if err != nil {
		return nil
	}
	var tasks []TaskSummary
	for _, d := range snap.Drafts {
		if d.Phase == discussionDiscarded || d.Phase == discussionCreated || !s.repoAllowed(d) ||
			(s.expired(d) && d.Phase != discussionCreating && d.Attempt == "") {
			continue
		}
		tasks = append(tasks, s.draftSummary(d))
	}
	return tasks
}

func (s *DiscussionService) draftSummary(d *StudioDraft) TaskSummary {
	phase := d.PhaseForDisplay()
	prog := &DiscussionProgress{Phase: phase, Repo: d.Alias, Inputs: len(d.Inputs)}
	if d.Current != nil {
		prog.Version = d.Current.Number
	}
	title := d.Alias + " · 需求讨论"
	if d.Current != nil && d.Current.Draft.Title != "" {
		title = state.NormalizeTitle(d.Current.Draft.Title, "")
	} else if len(d.Inputs) > 0 {
		title = state.NormalizeTitle("", d.Inputs[0])
	}
	t := TaskSummary{
		TaskID:         d.LifecycleID(),
		Title:          title,
		RepoAlias:      d.Alias,
		CurrentStage:   state.StageDiscussion,
		TaskStatus:     state.TaskWaitingUser,
		QualityStatus:  state.QualityPending,
		ProcessState:   state.ProcessIdle,
		UpdatedAt:      d.Updated.Format(time.RFC3339Nano),
		Discussion:     prog,
		AgentCallsUsed: d.Calls,
		MaxAgentCalls:  s.policy.MaxCalls,
	}
	if phase == "ANALYZING" || phase == discussionCreating {
		t.TaskStatus = state.TaskRunning
	}
	if d.Attempt != "" {
		switch {
		case phase == "UNCERTAIN":
			t.ProcessState = state.ProcessUnknown
		case d.PGID > 0:
			t.ProcessState = state.ProcessRunning
		default:
			t.ProcessState = state.ProcessLaunching
		}
	}
	return t
}

// LocalDiscussionTasks is the CLI's read-only projection of unconfirmed Studio drafts.
func LocalDiscussionTasks(cfg config.Config) []TaskSummary {
	if !cfg.Remote.Discussion.Enabled {
		return nil
	}
	path, err := DefaultServeStatePath()
	if err != nil {
		return nil
	}
	s := DiscussionService{
		root:   filepath.Join(filepath.Dir(path), "discussions"),
		cfg:    cfg,
		policy: cfg.Remote.Discussion.WithDefaults(),
		now:    time.Now,
	}
	return s.PendingTasks()
}

// MergeTaskStages combines initialized engine tasks with pre-engine requirement drafts.
func MergeTaskStages(runs, pending []TaskSummary) []TaskSummary {
	if len(pending) == 0 {
		return runs
	}
	index := make(map[string]int, len(runs))
	for i, t := range runs {
		index[t.TaskID] = i
	}
	for _, t := range pending {
		if i, ok := index[t.TaskID]; ok {
			if t.Discussion != nil && t.Discussion.Phase == "UNCERTAIN" {
				runs[i] = t
			}
			continue
		}
		index[t.TaskID] = len(runs)
		runs = append(runs, t)
	}
	sortTasks(runs)
	return runs
}

func (s *DiscussionService) listTasksWithStudio(runs []TaskSummary) []TaskSummary {
	if s == nil {
		return runs
	}
	return MergeTaskStages(runs, s.PendingTasks())
}

func (s *DiscussionService) stopJob(key string) {
	s.mu.Lock()
	cancel := s.busy[key]
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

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
	if s.actions == nil {
		return
	}
	s.mu.Lock()
	snap, err := s.loadLocked()
	if err != nil {
		s.mu.Unlock()
		return
	}

	type workItem struct {
		key   string
		runFn func(context.Context)
	}
	var items []workItem

	for id, d := range snap.Drafts {
		key := "draft:" + id
		if s.busy[key] != nil {
			continue
		}
		dCopy := *d
		switch {
		case d.Attempt != "" && d.Status != "进程状态待核对":
			items = append(items, workItem{key: key, runFn: func(wctx context.Context) { s.recoverDraftAttempt(dCopy) }})
		case d.Phase == discussionCreating && d.Launch != "UNCERTAIN":
			items = append(items, workItem{key: key, runFn: func(wctx context.Context) { s.handoffDraft(wctx, dCopy) }})
		case (s.expired(d) || d.Phase == discussionDiscarded) && d.Attempt == "" && d.Phase != discussionCreating:
			items = append(items, workItem{key: key, runFn: func(wctx context.Context) { s.pruneDraft(dCopy.ID) }})
		case s.repoAllowed(d) && d.Attempt == "" && d.BasisDirty:
			items = append(items, workItem{key: key, runFn: func(wctx context.Context) { s.resolveDraftBasis(wctx, dCopy) }})
		case s.repoAllowed(d) && d.Attempt == "" && d.NeedsAnalysis:
			items = append(items, workItem{key: key, runFn: func(wctx context.Context) { s.analyzeDraftTurn(wctx, dCopy) }})
		}
	}

	for taskID, sess := range snap.DesignSessions {
		key := "copilot:" + taskID
		if s.busy[key] != nil {
			continue
		}
		sessCopy := *sess
		if sess.Attempt != "" && sess.Status != "进程状态待核对" {
			items = append(items, workItem{key: key, runFn: func(wctx context.Context) { s.recoverCopilotAttempt(sessCopy) }})
		} else if sess.PendingQuestion != "" && sess.Attempt == "" {
			items = append(items, workItem{key: key, runFn: func(wctx context.Context) { s.analyzeDesignCopilot(wctx, sessCopy) }})
		}
	}

	for _, it := range items {
		it := it
		wctx, cancel := context.WithCancel(ctx)
		s.busy[it.key] = cancel
		if !s.actions.Jobs().Go(func(bg context.Context) {
			stop := context.AfterFunc(bg, cancel)
			defer stop()
			defer cancel()
			defer func() {
				s.mu.Lock()
				delete(s.busy, it.key)
				s.mu.Unlock()
				s.signal()
			}()
			it.runFn(wctx)
		}) {
			cancel()
			delete(s.busy, it.key)
		}
	}
	s.mu.Unlock()
}

func (s *DiscussionService) pruneDraft(id string) {
	_ = s.change(func(snap *studioSnapshot) error {
		d := snap.Drafts[id]
		if d != nil && d.Attempt == "" && d.Phase != discussionCreating && (d.Phase == discussionDiscarded || s.expired(d)) {
			delete(snap.Drafts, id)
		}
		return nil
	})
}

func (s *DiscussionService) cleanupAttemptDir(attempt string) {
	if validDiscussionID(attempt) {
		_ = os.RemoveAll(filepath.Join(s.root, "attempt-"+attempt))
	}
}

func (s *DiscussionService) recoverDraftAttempt(d StudioDraft) {
	boot, err := s.bootID()
	cleared := err == nil && boot != d.Boot
	if !cleared && d.PGID > 0 {
		st, _ := provider.ProbeProcessGroup(d.PGID)
		cleared = st == provider.GroupExited
	}
	if cleared {
		s.cleanupAttemptDir(d.Attempt)
	}
	_ = s.change(func(snap *studioSnapshot) error {
		live := snap.Drafts[d.ID]
		if live == nil || live.Attempt != d.Attempt {
			return nil
		}
		live.NeedsAnalysis = false
		live.Status = "进程状态待核对"
		if cleared {
			live.Attempt = ""
			live.PGID = 0
			live.Status = "上次分析中断，可点击重试或直接手动编辑草稿"
			live.AnalysisFailed = true
		}
		live.Revision++
		live.Updated = s.now()
		return nil
	})
	s.notifyDraft(d.ID)
}

func (s *DiscussionService) recoverCopilotAttempt(sess DesignCopilotSession) {
	boot, err := s.bootID()
	cleared := err == nil && boot != sess.Boot
	if !cleared && sess.PGID > 0 {
		st, _ := provider.ProbeProcessGroup(sess.PGID)
		cleared = st == provider.GroupExited
	}
	if cleared {
		s.cleanupAttemptDir(sess.Attempt)
	}
	_ = s.change(func(snap *studioSnapshot) error {
		live := snap.DesignSessions[sess.TaskID]
		if live == nil || live.Attempt != sess.Attempt {
			return nil
		}
		if cleared {
			live.Attempt = ""
			live.PGID = 0
			live.PendingQuestion = ""
			live.Status = "上次问答已中断，可重新提问"
		} else {
			live.Status = "进程状态待核对"
		}
		live.Updated = s.now()
		return nil
	})
	s.notifyCopilot(sess.TaskID)
}

func (s *DiscussionService) repoBasis(ctx context.Context, alias string, b DiscussionBaseline) (DiscussionBaseline, string, error) {
	raw := s.cfg.Remote.AllowedRepos[alias]
	if raw == "" {
		return b, "", errors.New("仓库授权已撤销")
	}
	repo, err := canonicalStudioRepo(raw)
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
	if b.Command == "" {
		b.Command = gitops.DetectDefaultTestCmd(ctx, repo, b.SHA)
	}
	return b, repo, nil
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

func (s *DiscussionService) resolveDraftBasis(ctx context.Context, d StudioDraft) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	b, _, err := s.repoBasis(ctx, d.Alias, d.Baseline)
	_ = s.change(func(snap *studioSnapshot) error {
		live := snap.Drafts[d.ID]
		if live == nil || live.Revision != d.Revision {
			return nil
		}
		live.BasisDirty = false
		if err != nil {
			live.Baseline.SHA = ""
			live.Status = err.Error()
			live.NeedsAnalysis = false
			live.Revision++
			live.Updated = s.now()
			return nil
		}
		if d.Baseline.RepoHash != "" && d.Baseline.RepoHash != b.RepoHash {
			return nil
		}
		live.BasisChanged = false
		live.Baseline = b
		if d.Current != nil && !live.NeedsAnalysis && d.Current.Number > 0 {
			if d.Current.Baseline.SHA != "" && d.Current.Baseline.SHA != b.SHA && len(live.Inputs) > 0 {
				live.NeedsAnalysis = true
				live.Status = "基线提交已更新，正在重新对齐需求草稿"
			} else {
				live.saveVersion(d.Current.Draft)
			}
		}
		if live.confirmable() {
			live.Phase = discussionReady
		}
		live.Revision++
		live.Updated = s.now()
		return nil
	})
	s.notifyDraft(d.ID)
	s.signal()
}

func (s *DiscussionService) analyzeDraftTurn(ctx context.Context, d StudioDraft) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.policy.TimeoutSec)*time.Second)
	defer cancel()

	setErr := func(msg string) {
		_ = s.change(func(snap *studioSnapshot) error {
			live := snap.Drafts[d.ID]
			if live == nil || live.Revision != d.Revision {
				return nil
			}
			live.Status = msg
			live.AnalysisFailed = true
			live.NeedsAnalysis = false
			live.Revision++
			live.Updated = s.now()
			return nil
		})
		s.notifyDraft(d.ID)
	}

	if d.Baseline.SHA == "" {
		setErr("基线提交不可用，请检查执行设置")
		return
	}
	_, repo, err := s.repoBasis(ctx, d.Alias, d.Baseline)
	if err != nil || state.SHA256String(repo) != d.Baseline.RepoHash {
		setErr("仓库或基线不可用，请检查设置")
		return
	}
	docs, err := gitops.DiscussionDocuments(ctx, repo, d.Baseline.SHA, s.policy.ContextPaths[d.Alias], strings.Join(d.Inputs, " "))
	if err != nil {
		setErr("读取仓库参考资料失败，可点击重试或直接手动整理草稿")
		return
	}
	in := engine.DiscussionInput{
		Commit:         d.Baseline.SHA,
		Previous:       d.Analysis,
		Messages:       d.Inputs,
		Documents:      docs,
		DraftRequested: d.DraftRequested,
	}
	if d.Current != nil && (in.Previous == nil || in.Previous.Draft == nil) {
		if in.Previous == nil {
			in.Previous = &engine.RequirementAnalysis{}
		}
		cp := d.Current.Draft
		in.Previous.Draft = &cp
	}

	agent := s.cfg.ChatProvider(false)
	ident := d.Identity
	if ident.ActualModel == "" || d.AnalysisProvider != agent {
		probeRes, ok := s.runDraftLLMCall(ctx, d, agent, in, true)
		if !ok {
			return
		}
		ident = probeRes.Identity
	}
	s.runDraftLLMCallWithIdent(ctx, d, agent, ident, in, false)
}

func (s *DiscussionService) runDraftLLMCall(ctx context.Context, d StudioDraft, agent config.DiscussionProviderConfig, in engine.DiscussionInput, probe bool) (provider.RunResult, bool) {
	return s.runDraftLLMCallWithIdent(ctx, d, agent, d.Identity, in, probe)
}

func (s *DiscussionService) runDraftLLMCallWithIdent(ctx context.Context, d StudioDraft, agent config.DiscussionProviderConfig, expectedIdent provider.ModelIdentity, in engine.DiscussionInput, probe bool) (provider.RunResult, bool) {
	var out provider.RunResult
	if ctx.Err() != nil {
		return out, false
	}
	boot, err := s.bootID()
	if err != nil {
		return out, false
	}
	attemptID := newDiscussionID()
	attemptDir := filepath.Join(s.root, "attempt-"+attemptID)
	if err := privateStudioDir(attemptDir); err != nil {
		return out, false
	}
	prepared := false
	_ = s.change(func(snap *studioSnapshot) error {
		live := snap.Drafts[d.ID]
		if live == nil || live.Revision != d.Revision || live.Attempt != "" || !live.NeedsAnalysis {
			return nil
		}
		if live.Calls >= s.policy.MaxCalls {
			live.NeedsAnalysis = false
			live.AnalysisFailed = true
			live.Status = "分析额度已用完，请直接手动微调草稿并启动"
			live.Revision++
			return nil
		}
		live.Calls++
		live.Attempt = attemptID
		live.Boot = boot
		live.PGID = 0
		prepared = true
		return nil
	})
	if !prepared {
		s.cleanupAttemptDir(attemptID)
		s.notifyDraft(d.ID)
		return out, false
	}
	req := provider.RunRequest{
		AttemptDir: attemptDir,
		AttemptID:  attemptID,
		OnStart: func(_, pgid int) error {
			return s.change(func(snap *studioSnapshot) error {
				if live := snap.Drafts[d.ID]; live != nil && live.Attempt == attemptID {
					live.PGID = pgid
				}
				return nil
			})
		},
	}
	analysis, out, cleared, runErr := s.analyze(ctx, agent, req, in, probe)
	if cleared {
		s.cleanupAttemptDir(attemptID)
	}
	ident := out.Identity
	valid := runErr == nil && cleared && ident.ActualModel != "" && (probe || ident == expectedIdent)

	_ = s.change(func(snap *studioSnapshot) error {
		live := snap.Drafts[d.ID]
		if live == nil || live.Attempt != attemptID {
			return nil
		}
		live.Usage = out.Usage
		if !cleared {
			live.NeedsAnalysis = false
			live.Status = "进程状态待核对"
			live.Revision++
			live.Updated = s.now()
			return nil
		}
		live.Attempt = ""
		live.PGID = 0
		if live.Revision != d.Revision {
			return nil
		}
		if !valid {
			live.NeedsAnalysis = false
			live.AnalysisFailed = true
			live.Status = "模型分析失败，请检查讨论 Agent 配置或直接手动编辑草稿"
			live.Revision++
			live.Updated = s.now()
			return nil
		}
		if probe {
			live.Identity = ident
			live.AnalysisProvider = agent
			return nil
		}
		now := s.now()
		live.AnalysisFailed = false
		live.Analysis = &analysis
		live.Processed = len(live.Inputs)
		live.NeedsAnalysis = false
		live.DraftRequested = false
		live.Status = ""
		if len(in.Documents) == 0 {
			live.Status = "仅基于对话整理（未配置或未命中仓库只读文档）"
		}
		var draftVer int
		if analysis.Draft != nil {
			if len(live.Versions) == 0 && !live.ManualMode {
				live.Baseline.Mode = analysis.Draft.Mode
			}
			live.saveVersion(*analysis.Draft)
			if live.Current != nil {
				draftVer = live.Current.Number
			}
		}
		turn := StudioTurn{
			Role:         "assistant",
			Text:         analysis.Reply,
			Blockers:     slices.Clone(analysis.Blockers),
			DraftVersion: draftVer,
			CreatedAt:    now.Format(time.RFC3339),
		}
		for _, q := range analysis.Questions {
			turn.Questions = append(turn.Questions, StudioQuestion{
				Text:           q.Text,
				Options:        slices.Clone(q.Options),
				Recommendation: q.Recommendation,
				Reason:         q.Reason,
			})
		}
		for _, e := range analysis.Evidence {
			turn.Evidence = append(turn.Evidence, StudioEvidence{Path: e.Path, Start: e.Start, End: e.End})
		}
		live.Turns = append(live.Turns, turn)
		if live.confirmable() {
			live.Phase = discussionReady
		}
		live.Revision++
		live.Updated = now
		return nil
	})
	s.notifyDraft(d.ID)
	return out, valid
}

func (s *DiscussionService) analyzeDesignCopilot(ctx context.Context, sess DesignCopilotSession) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.policy.TimeoutSec)*time.Second)
	defer cancel()

	st, target, err := s.currentDesignTarget(sess.TaskID)
	if err != nil || target != sess.Target {
		_ = s.change(func(snap *studioSnapshot) error {
			if live := snap.DesignSessions[sess.TaskID]; live != nil {
				live.PendingQuestion = ""
				live.Status = "目标设计已变化，请刷新查看最新设计"
			}
			return nil
		})
		s.notifyCopilot(sess.TaskID)
		return
	}
	taskDir := filepath.Join(s.actions.runsRoot, st.TaskID)
	content, err := readDesignFile(taskDir, st)
	if err != nil || content == "" || state.SHA256String(content) != sess.Target.Hash {
		_ = s.change(func(snap *studioSnapshot) error {
			if live := snap.DesignSessions[sess.TaskID]; live != nil {
				live.PendingQuestion = ""
				live.Status = "无法读取当前设计文档或哈希已变化"
			}
			return nil
		})
		s.notifyCopilot(sess.TaskID)
		return
	}

	var msgs []string
	answers := map[int]string{}
	for i, t := range sess.Turns {
		msgs = append(msgs, t.Question)
		answers[i+1] = t.Reply
	}
	msgs = append(msgs, sess.PendingQuestion)
	in := engine.DiscussionInput{
		Messages: msgs,
		Design: &engine.DesignInquiry{
			Content: truncateDesign(content, maxFullDesignCap, "\n（仅截取前段设计稿供分析）"),
			Answers: answers,
			Notes:   slices.Clone(sess.Notes),
		},
	}

	agent := s.cfg.ChatProvider(true)
	ident := sess.Identity
	if ident.ActualModel == "" || sess.AnalysisProvider != agent {
		probeRes, ok := s.runCopilotLLMCall(ctx, sess, agent, sess.Identity, in, true)
		if !ok {
			return
		}
		ident = probeRes.Identity
	}
	s.runCopilotLLMCall(ctx, sess, agent, ident, in, false)
}

func (s *DiscussionService) runCopilotLLMCall(ctx context.Context, sess DesignCopilotSession, agent config.DiscussionProviderConfig, expectedIdent provider.ModelIdentity, in engine.DiscussionInput, probe bool) (provider.RunResult, bool) {
	var out provider.RunResult
	if ctx.Err() != nil {
		return out, false
	}
	boot, err := s.bootID()
	if err != nil {
		return out, false
	}
	attemptID := newDiscussionID()
	attemptDir := filepath.Join(s.root, "attempt-"+attemptID)
	if err := privateStudioDir(attemptDir); err != nil {
		return out, false
	}
	prepared := false
	_ = s.change(func(snap *studioSnapshot) error {
		live := snap.DesignSessions[sess.TaskID]
		if live == nil || live.Target != sess.Target || live.Attempt != "" || live.PendingQuestion == "" {
			return nil
		}
		if live.Calls >= s.policy.MaxCalls {
			live.PendingQuestion = ""
			live.Status = "设计副驾调用已达上限，可直接手动添加修改意见"
			return nil
		}
		live.Calls++
		live.Attempt = attemptID
		live.Boot = boot
		live.PGID = 0
		prepared = true
		return nil
	})
	if !prepared {
		s.cleanupAttemptDir(attemptID)
		s.notifyCopilot(sess.TaskID)
		return out, false
	}

	req := provider.RunRequest{
		AttemptDir: attemptDir,
		AttemptID:  attemptID,
		OnStart: func(_, pgid int) error {
			return s.change(func(snap *studioSnapshot) error {
				if live := snap.DesignSessions[sess.TaskID]; live != nil && live.Attempt == attemptID {
					live.PGID = pgid
				}
				return nil
			})
		},
	}
	analysis, out, cleared, runErr := s.analyze(ctx, agent, req, in, probe)
	if cleared {
		s.cleanupAttemptDir(attemptID)
	}
	ident := out.Identity
	valid := runErr == nil && cleared && ident.ActualModel != "" && (probe || ident == expectedIdent)

	_ = s.change(func(snap *studioSnapshot) error {
		live := snap.DesignSessions[sess.TaskID]
		if live == nil || live.Attempt != attemptID {
			return nil
		}
		if !cleared {
			live.Status = "进程状态待核对"
			live.Updated = s.now()
			return nil
		}
		live.Attempt = ""
		live.PGID = 0
		if !valid {
			live.PendingQuestion = ""
			live.Status = "设计副驾响应失败，请稍后重试或直接在下方输入修改意见"
			live.Updated = s.now()
			return nil
		}
		if probe {
			live.Identity = ident
			live.AnalysisProvider = agent
			return nil
		}
		q := live.PendingQuestion
		autoStage := live.AutoStagePending
		live.PendingQuestion = ""
		live.AutoStagePending = false
		live.Status = ""
		note := strings.TrimSpace(analysis.SuggestedNote)
		live.Turns = append(live.Turns, DesignCopilotTurn{
			Question:      q,
			Reply:         analysis.Reply,
			SuggestedNote: note,
			CreatedAt:     s.now().Format(time.RFC3339),
		})
		if autoStage && note != "" && !slices.Contains(live.Notes, note) {
			cand := append(slices.Clone(live.Notes), note)
			if len(cand) <= 50 && len([]rune(strings.Join(cand, "\n\n"))) <= 3000 {
				live.Notes = cand
			}
		}
		live.Updated = s.now()
		return nil
	})
	s.notifyCopilot(sess.TaskID)
	return out, valid
}

func (s *DiscussionService) handoffDraft(ctx context.Context, d StudioDraft) {
	if ctx.Err() != nil {
		return
	}
	markUncertain := func() {
		slog.Warn("studio draft handoff requires manual reconciliation", "discussion_id", d.ID, "task_id", d.TaskID)
		_ = s.change(func(snap *studioSnapshot) error {
			if live := snap.Drafts[d.ID]; live != nil && live.Phase == discussionCreating && live.TaskID == d.TaskID {
				live.Launch = "UNCERTAIN"
				live.Status = "建单状态待核对，请检查任务列表避免重复启动"
				live.Revision++
				live.Updated = s.now()
			}
			return nil
		})
		s.notifyDraft(d.ID)
	}

	if !s.repoAllowed(&d) || s.expired(&d) || !validDiscussionID(d.ID) || d.TaskID != d.LifecycleID() ||
		!d.confirmable() || d.ConfirmDigest != d.Current.Digest() || d.Current.Draft.Mode != d.Baseline.Mode ||
		(d.Launch != "RESERVED" && d.Launch != "INIT_INTENT") {
		markUncertain()
		return
	}

	expected := state.DiscussionSource{ID: d.ID, Version: d.Current.Number, Digest: d.ConfirmDigest}
	b := d.Baseline
	draft := d.Current.Draft
	goal := "> " + strings.ReplaceAll(strings.TrimSpace(draft.Goal), "\n", "\n> ")
	for _, group := range []struct {
		label string
		lines []string
	}{{"范围", draft.Scope}, {"约束", draft.Constraints}} {
		if len(group.lines) > 0 {
			goal += "\n\n**" + group.label + "**\n- " + strings.Join(group.lines, "\n- ")
		}
	}
	req := CreateTaskRequest{
		RepoAlias: d.Alias,
		BaseRef:   b.SHA,
		Title:     draft.Title,
		Goal:      goal,
		TestCmd:   b.Command,
		Template:  "feature",
	}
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
		repo, err := canonicalStudioRepo(st.OrigRepo)
		if err != nil || state.SHA256String(repo) != b.RepoHash || st.TaskID != d.TaskID ||
			st.DiscussionSource == nil || *st.DiscussionSource != expected || st.BaseSHA != b.SHA ||
			st.Template != req.Template || st.EnableDesignStage != req.EnableDesign || st.PauseAfterDesign != req.PauseAfterDesign ||
			!maps.Equal(st.HookEnv, req.HookEnv) || st.Title != state.NormalizeTitle(req.Title, req.Goal) ||
			st.Hashes.TestCmd != state.SHA256String(b.Command) {
			return false
		}
		path := filepath.Join(dir, "task.md")
		raw, err := os.ReadFile(path)
		if err != nil || string(raw) != engine.RenderInitialTaskMD(d.TaskID, goal, draft.NonGoals, draft.Acceptance, b.Command) {
			return false
		}
		hash, err := state.HashTaskSpec(path)
		return err == nil && hash == st.Hashes.TaskSpec
	}

	completeFn := func(snap *studioSnapshot) error {
		if live := snap.Drafts[d.ID]; live != nil && live.Phase == discussionCreating && live.TaskID == d.TaskID {
			live.Phase = discussionCreated
			live.Launch = "INITIALIZED"
			live.Status = "已移交研发引擎 · " + d.TaskID
			live.Revision++
			live.Updated = s.now()
		}
		return nil
	}

	_, statErr := os.Lstat(dir)
	if d.Launch != "RESERVED" || !errors.Is(statErr, os.ErrNotExist) {
		if st, err := state.Load(dir); err == nil && (st.ProcessState == state.ProcessIdle || s.actions.Jobs().IsActive(d.TaskID)) && matches(st) {
			_ = s.change(completeFn)
			s.notifyDraft(d.ID)
			return
		}
		markUncertain()
		return
	}

	reopen := func(moved bool) {
		_ = s.change(func(snap *studioSnapshot) error {
			live := snap.Drafts[d.ID]
			if live == nil || live.Phase != discussionCreating || live.Launch != "RESERVED" {
				return nil
			}
			live.Phase = discussing
			live.Launch, live.TaskID, live.ConfirmDigest = "", "", ""
			live.BasisDirty = !moved
			live.BasisChanged = moved
			live.Status = "启动前校验未通过，请核对基线与验证命令后重试"
			if moved {
				live.Status = "仓库基线分支已前进，请固定原提交或更新至最新提交后再确认"
			}
			live.Revision++
			live.Updated = s.now()
			return nil
		})
		s.notifyDraft(d.ID)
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
		id:         d.TaskID,
		source:     expected,
		nonGoals:   draft.NonGoals,
		acceptance: draft.Acceptance,
		beforeInit: func(cfg config.Config, path string) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			repo, err := canonicalStudioRepo(path)
			if err != nil || state.SHA256String(repo) != b.RepoHash || configDigest(cfg) != b.ConfigHash {
				return errors.New("confirmed repository configuration changed")
			}
			err = s.change(func(snap *studioSnapshot) error {
				live := snap.Drafts[d.ID]
				if live == nil || live.Launch != "RESERVED" || live.Phase != discussionCreating {
					return errors.New("stale handoff")
				}
				live.Launch = "INIT_INTENT"
				return nil
			})
			intent = err == nil
			return err
		},
		afterInit: func(st state.TaskState) error {
			if !matches(st) {
				return errors.New("initialized task differs from confirmed draft")
			}
			return s.change(completeFn)
		},
	}

	st, err := s.actions.createAndStart(req, reserved)
	if err == nil || st.TaskID != "" || errors.Is(err, ErrShuttingDown) {
		s.notifyDraft(d.ID)
		return
	}
	if ctx.Err() != nil {
		return
	}
	if !intent {
		reopen(false)
		return
	}
	markUncertain()
}
