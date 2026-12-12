package serve

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/state"
)

const (
	discussing          = "DISCUSSING"
	discussionReady     = "READY"
	discussionPaused    = "PAUSED"
	discussionCreating  = "CREATING"
	discussionCreated   = "CREATED"
	discussionDiscarded = "CANCELLED"
)

// DiscussionFeedback contains only text safe to return through a Feishu callback.
type DiscussionFeedback string

func (e DiscussionFeedback) Error() string { return string(e) }

const errDiscussionStale = DiscussionFeedback("卡片已过期，请从需求讨论入口重新打开")

type DiscussionView struct {
	Discussion    *Discussion
	Drafts        []DiscussionSummary
	Aliases       []string
	Paths         map[string][]string
	RetentionDays int
	Provider      config.DiscussionProviderConfig
	Page, Panel   string
}
type DiscussionSummary struct {
	ID, Title, Alias, Phase string
	Revision                int
	Updated                 time.Time
}

type DiscussionAction struct {
	Owner                              DiscussionOwner
	Event, Message, Action, ID, Digest string
	Revision                           int
	Form                               map[string]string
}

type DiscussionReceipt struct {
	Message, Chat string
}

type DiscussionSend func(context.Context, DiscussionOwner, DiscussionView, string) (DiscussionReceipt, error)

type discussionJob struct {
	id     string
	cancel context.CancelFunc
}

type DiscussionService struct {
	root    string
	cfg     config.Config
	policy  config.DiscussionConfig
	actions *ActionService
	watcher *Watcher
	send    DiscussionSend
	lock    *engine.TaskLock

	mu      sync.Mutex
	busy    map[string]discussionJob
	wake    chan struct{}
	now     func() time.Time
	analyze discussionAnalyze
}

func NewDiscussionService(root string, cfg config.Config, actions *ActionService,
	watcher *Watcher, send DiscussionSend,
) (*DiscussionService, error) {
	if err := privateDiscussionDir(root); err != nil {
		return nil, err
	}
	lock, err := engine.AcquireTaskLock(root, "feishu discussion", "", time.Now())
	if err != nil {
		return nil, err
	}
	svc := &DiscussionService{
		root: root, cfg: cfg, policy: cfg.Remote.Feishu.Discussion.WithDefaults(),
		actions: actions, watcher: watcher, send: send, lock: lock, busy: make(map[string]discussionJob),
		wake: make(chan struct{}, 1), now: time.Now, analyze: engine.AnalyzeDiscussion,
	}
	if err := svc.invalidateStoredCards(); err != nil {
		_ = lock.Release()
		return nil, err
	}
	return svc, nil
}

func (s *DiscussionService) Close() { _ = s.lock.Release() }

func (s *DiscussionService) invalidateStoredCards() error {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || len(entry.Name()) != 64 {
			continue
		}
		snap, err := readDiscussion(filepath.Join(s.root, entry.Name()))
		if err != nil {
			slog.Warn("discussion snapshot isolated at startup", "owner_hash", entry.Name())
			continue
		}
		err = s.change(snap.Owner, func(live *discussionSnapshot) error {
			live.EntryMessage = ""
			live.EntryAt = time.Time{}
			live.LastHint = time.Time{}
			live.Quick = false
			live.Activated = s.now().Truncate(time.Millisecond)
			for _, draft := range live.Drafts {
				if draft.Phase == discussionCreating && draft.Status == "建单结果待核对" {
					draft.Launch = "UNCERTAIN"
				}
				draft.CardID = ""
				if draft.ID == live.Active {
					draft.Deliver = true
					draft.SendAttempts = 0
					draft.SendAt = time.Time{}
				}
				draft.Revision++
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *DiscussionService) Allows(o DiscussionOwner) bool {
	f := s.cfg.Remote.Feishu
	allowed := func(ids []string, id string) bool {
		return slices.ContainsFunc(ids, func(v string) bool { return strings.TrimSpace(v) == id })
	}
	return f.Discussion.Enabled && o.App != "" && o.App == strings.TrimSpace(f.AppID) && strings.TrimSpace(o.Tenant) != "" && strings.TrimSpace(o.Tenant) == o.Tenant &&
		strings.TrimSpace(o.User) != "" && o.Chat == strings.TrimSpace(o.Chat) &&
		allowed(f.AllowedOpenIDs, o.User) &&
		(o.Chat != "" && (len(f.AllowedChatIDs) == 0 || allowed(f.AllowedChatIDs, o.Chat)) ||
			o.Chat == "" && len(f.AllowedChatIDs) == 0)
}

func (s *DiscussionService) change(o DiscussionOwner, f func(*discussionSnapshot) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := filepath.Join(s.root, discussionKey(o))
	if err := privateDiscussionDir(dir); err != nil {
		return err
	}
	snap, err := readDiscussion(dir)
	if errors.Is(err, os.ErrNotExist) {
		snap = discussionSnapshot{Version: 1, Owner: o, Seen: map[string]time.Time{}, Drafts: map[string]*Discussion{}}
	} else if err != nil {
		return err
	}
	if snap.Owner != o {
		return errors.New("invalid discussion owner")
	}
	if err := f(&snap); err != nil {
		return err
	}
	for key, when := range snap.Seen {
		if s.now().Sub(when) >= processedEventTTL {
			delete(snap.Seen, key)
		}
	}
	if len(snap.Seen) > 8192 {
		return DiscussionFeedback("讨论操作达到保留上限，请稍后重试")
	}
	return writeDiscussion(dir, snap)
}

func (s *DiscussionService) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Entry sends a short-lived card whose returned message ID is the authority for bootstrap.
func (s *DiscussionService) Entry(ctx context.Context, o DiscussionOwner) error {
	if !s.Allows(o) {
		return nil
	}
	// Explicit menu actions can always reopen a consumed entry. Only unsolicited
	// prompts for a direct message are throttled.
	now := s.now()
	if o.Chat != "" {
		err := s.change(o, func(current *discussionSnapshot) error {
			if now.Sub(current.LastHint) < time.Minute {
				return errDiscussionStale
			}
			current.LastHint = now
			return nil
		})
		if errors.Is(err, errDiscussionStale) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	receipt, err := s.send(ctx, o, s.view(&discussionSnapshot{}, nil, "", ""), newDiscussionID())
	if err != nil {
		return err
	}
	if receipt.Message == "" || receipt.Chat == "" || o.Chat != "" && receipt.Chat != o.Chat {
		return errors.New("invalid discussion entry receipt")
	}
	o.Chat = receipt.Chat
	if !s.Allows(o) {
		return errDiscussionStale
	}
	return s.change(o, func(current *discussionSnapshot) error {
		if !current.EntryAt.After(now) {
			current.EntryMessage = receipt.Message
			current.EntryAt = now
			current.Quick = false
		}
		return nil
	})
}

func (s *DiscussionService) ReceiveText(ctx context.Context, o DiscussionOwner, event, message, parent, text string,
	sent time.Time,
) error {
	now := s.now()
	if !s.Allows(o) || o.Chat == "" || strings.TrimSpace(event) == "" || strings.TrimSpace(message) == "" ||
		now.Sub(sent) > processedEventTTL || sent.After(now.Add(time.Minute)) {
		return nil
	}
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if !validDiscussionText(text, 4000) {
		return nil
	}
	needEntry := false
	err := s.change(o, func(snap *discussionSnapshot) error {
		d := snap.Drafts[snap.Active]
		if d == nil || d.Phase != discussing && d.Phase != discussionReady || s.expired(d) || !s.repoAllowed(d) {
			needEntry = true
			return errDiscussionStale
		}
		if !snap.Seen["e:"+event].IsZero() || !snap.Seen["m:"+message].IsZero() ||
			!sent.After(snap.Activated) || parent != "" && parent != d.CardID {
			return errDiscussionStale
		}
		switch text {
		case "确认", "开始吧", "启动", "确认并启动":
			d.Deliver = true
			d.SendAttempts = 0
			d.SendAt = time.Time{}
			d.Status = "请在最新版需求卡上确认并启动"
		default:
			if !d.addInput(text, now) {
				d.Status = "草稿输入已达上限，请手动整理或另开讨论"
				d.Deliver = true
			}
		}
		snap.Seen["e:"+event], snap.Seen["m:"+message] = now, now
		return nil
	})
	if needEntry {
		s.actions.Jobs().Go(func(bg context.Context) {
			if err := s.Entry(bg, o); err != nil {
				slog.Warn("discussion entry delivery failed")
			}
		})
	}
	if err == nil {
		s.signal()
	}
	if errors.Is(err, errDiscussionStale) {
		return nil
	}
	return err
}

func validDiscussionText(v string, max int) bool {
	if strings.TrimSpace(v) == "" || len([]rune(v)) > max {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}

func (d *Discussion) invalidate(now time.Time) {
	d.Revision++
	d.Updated = now
	d.CardID = ""
	d.Deliver = true
	d.SendAt = time.Time{}
	d.SendAttempts = 0
}

func (d *Discussion) addInput(text string, now time.Time) bool {
	if len(d.Versions) >= 20 || len(d.Inputs) >= 100 || !validDiscussionText(text, 4000) {
		return false
	}
	total := len(text)
	for _, prior := range d.Inputs {
		total += len(prior)
	}
	if total > 128<<10 {
		return false
	}
	d.Inputs = append(d.Inputs, text)
	d.Phase = discussing
	d.NeedsAnalysis = true
	d.Status = ""
	d.invalidate(now)
	return true
}

func (s *DiscussionService) repoAllowed(d *Discussion) bool {
	path, ok := s.cfg.Remote.AllowedRepos[d.Alias]
	if !ok || path == "" {
		return false
	}
	if d.Baseline.RepoHash == "" {
		return true
	}
	resolved, err := canonicalDiscussionRepo(path)
	return err == nil && state.SHA256String(resolved) == d.Baseline.RepoHash
}

func (s *DiscussionService) expired(d *Discussion) bool {
	return s.now().Sub(d.Updated) > time.Duration(s.policy.RetentionDays)*24*time.Hour
}

func (s *DiscussionService) view(snap *discussionSnapshot, d *Discussion, panel, page string) DiscussionView {
	v := DiscussionView{Discussion: d, Aliases: s.actions.AllowedRepoAliases(),
		Paths: s.policy.ContextPaths, RetentionDays: s.policy.RetentionDays, Provider: s.policy.Provider, Panel: panel, Page: page}
	for _, item := range snap.Drafts {
		if item.Phase == discussionDiscarded || s.expired(item) || !s.repoAllowed(item) {
			continue
		}
		title := item.Alias + " · 需求讨论"
		if item.Current != nil {
			title = item.Current.Draft.Title
		}
		v.Drafts = append(v.Drafts, DiscussionSummary{
			ID: item.ID, Title: title, Alias: item.Alias, Phase: item.Phase, Revision: item.Revision, Updated: item.Updated,
		})
	}
	slices.SortFunc(v.Drafts, func(a, b DiscussionSummary) int { return b.Updated.Compare(a.Updated) })
	if len(v.Drafts) > 20 {
		v.Drafts = v.Drafts[:20]
	}
	return v
}
