package serve

import (
	"strings"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/state"
)

func (s *DiscussionService) Apply(a DiscussionAction) (*DiscussionView, error) {
	if !s.Allows(a.Owner) || a.Owner.Chat == "" || strings.TrimSpace(a.Event) == "" || strings.TrimSpace(a.Message) == "" {
		return nil, errDiscussionStale
	}
	now := s.now()
	var result *DiscussionView
	var stop bool
	err := s.change(a.Owner, func(snap *discussionSnapshot) error {
		if !snap.Seen["e:"+a.Event].IsZero() {
			return errDiscussionStale
		}
		fromEntry := a.Message == snap.EntryMessage && now.Sub(snap.EntryAt) < 15*time.Minute
		if fromEntry && snap.Quick != (a.Action == "quick_submit") {
			return errDiscussionStale
		}
		d := snap.Drafts[a.ID]
		if a.Action == "inspect" {
			if d == nil || d.Phase == discussionDiscarded || !s.repoAllowed(d) ||
				s.expired(d) && d.Phase != discussionCreating && d.Attempt == "" {
				return errDiscussionStale
			}
			d.InspectID = a.Message
			v := s.view(snap, d, "inspect", a.Form["page"])
			result = &v
			snap.Seen["e:"+a.Event] = now
			return nil
		}
		if a.ID != "" && (d == nil || !s.repoAllowed(d) || s.expired(d)) {
			return errDiscussionStale
		}
		if a.Action == "confirm" && d != nil && !s.expired(d) && d.ConfirmCard == a.Message &&
			d.ConfirmRev == a.Revision && d.Current != nil && d.Current.Digest() == a.Digest {
			if d.Phase == discussionCreated {
				return DiscussionFeedback("已进入研发流程 " + d.TaskID + "，请打开任务详情")
			}
			if d.Phase == discussionCreating {
				if d.Launch == "UNCERTAIN" {
					return DiscussionFeedback("建单结果待核对，任务号 " + d.TaskID)
				}
				return DiscussionFeedback("确认已受理，任务号 " + d.TaskID)
			}
		}
		bound := d != nil && !s.expired(d) && a.Message == d.CardID && a.Revision == d.Revision
		inspected := d != nil && d.InspectID == a.Message && d.Revision == a.Revision &&
			(a.Action == "open" && (d.Phase == discussionPaused || d.Phase == discussing || d.Phase == discussionReady) ||
				a.Action == "copy" && d.Phase == discussionCreated)
		if !fromEntry && !bound && !inspected {
			return errDiscussionStale
		}
		view := func(d *Discussion, panel, page string) { v := s.view(snap, d, panel, page); result = &v }
		switch a.Action {
		case "list", "quick":
			if !fromEntry || a.ID != "" {
				return errDiscussionStale
			}
			snap.Quick = a.Action == "quick"
			view(nil, a.Action, "")
		case "quick_submit":
			if !fromEntry || !snap.Quick || a.ID != "" {
				return errDiscussionStale
			}
			alias := strings.TrimSpace(a.Form["repo_alias"])
			if s.cfg.Remote.AllowedRepos[alias] == "" || strings.TrimSpace(a.Form["goal"]) == "" {
				return DiscussionFeedback("请选择目标仓库并填写任务目标")
			}
			snap.Design = nil
			snap.EntryMessage = ""
			snap.Quick = false
		case "start", "copy":
			alias := a.Form["alias"]
			active := snap.Drafts[snap.Active]
			if active != nil && !s.expired(active) && s.repoAllowed(active) && active.Phase != discussionCreated {
				return DiscussionFeedback("当前讨论仍在进行，直接发消息继续，或发“查看草稿”后暂存")
			}
			if a.Action == "start" && (!fromEntry || a.ID != "") {
				return errDiscussionStale
			}
			if a.Action == "copy" {
				if d == nil || d.Revision != a.Revision || d.Phase != discussionCreated || d.Current == nil {
					return errDiscussionStale
				}
				alias = d.Alias
				d.CardID = ""
				d.Revision++
			}
			item, err := s.beginDiscussion(snap, alias, a.Message, now)
			if err != nil {
				return err
			}
			if a.Action == "copy" {
				item.SourceTask = d.TaskID
				item.Current = &DiscussionVersion{Draft: d.Current.Draft}
				item.Baseline.Mode = d.Baseline.Mode
				item.Status = "已复制需求，请补充本次变更原因"
			}
			if text := strings.TrimSpace(a.Form["idea"]); text != "" && !item.addInput(text, now) {
				return DiscussionFeedback("想法须在 4000 字以内")
			}
			view(item, "started", "")
		case "open":
			if d == nil || d.Revision != a.Revision || d.Phase == discussionDiscarded {
				return errDiscussionStale
			}
			if (d.Phase == discussionPaused || d.Phase == discussing || d.Phase == discussionReady) &&
				snap.Active != "" && snap.Active != d.ID &&
				snap.Drafts[snap.Active] != nil && !s.expired(snap.Drafts[snap.Active]) && s.repoAllowed(snap.Drafts[snap.Active]) {
				return DiscussionFeedback("当前讨论仍在进行，直接发消息继续，或发“查看草稿”后暂存")
			}
			if d.Phase == discussionPaused || d.Phase == discussing || d.Phase == discussionReady {
				d.Phase = discussing
				if d.confirmable() {
					d.Phase = discussionReady
				}
				snap.Design = nil
				snap.Active = d.ID
				snap.Activated = now.Truncate(time.Millisecond)
			}
			d.invalidate(now)
		default:
			if !bound || d.Phase == discussionDiscarded {
				return errDiscussionStale
			}
			if d.Phase == discussionCreated || d.Phase == discussionCreating {
				if a.Action != "page" && a.Action != "diff" {
					return errDiscussionStale
				}
			}
			if d.Phase == discussionPaused && a.Action != "page" && a.Action != "diff" {
				return errDiscussionStale
			}
			switch a.Action {
			case "page", "diff", "edit", "config", "discard_prompt":
				view(d, a.Action, a.Form["page"])
			case "save":
				draft := engine.RequirementDraft{Title: strings.TrimSpace(a.Form["title"]), Goal: strings.TrimSpace(a.Form["goal"]),
					Scope: discussionLines(a.Form["scope"]), Constraints: discussionLines(a.Form["constraints"]),
					NonGoals: discussionLines(a.Form["non_goals"]), Acceptance: discussionLines(a.Form["acceptance"]),
					Mode: d.Baseline.Mode}
				if field := a.Form["page"]; field != "" {
					if d.Current == nil {
						return errDiscussionStale
					}
					draft = d.Current.Draft
					value := strings.TrimSpace(a.Form[field])
					switch field {
					case "title":
						draft.Title = value
					case "goal":
						draft.Goal = value
					case "scope":
						draft.Scope = discussionLines(value)
					case "constraints":
						draft.Constraints = discussionLines(value)
					case "non_goals":
						draft.NonGoals = discussionLines(value)
					case "acceptance":
						draft.Acceptance = discussionLines(value)
					default:
						return errDiscussionStale
					}
				}
				if !draft.Valid() {
					return DiscussionFeedback("请填写标题、目标、范围和可验收条件")
				}
				if (d.HasOpenQuestions() || len(d.Inputs) > d.Processed) &&
					!validDiscussionText(a.Form["resolution"], 400) {
					return DiscussionFeedback("请说明如何处理待确认事项和未分析的补充")
				}
				if len(d.Versions) >= 20 {
					return DiscussionFeedback("草稿版本已达上限，请复制内容后另开讨论")
				}
				d.Analysis = nil
				d.AnalysisFailed = false
				if resolution := strings.TrimSpace(a.Form["resolution"]); validDiscussionText(resolution, 400) {
					if len(d.Inputs) >= 100 {
						return DiscussionFeedback("草稿输入已达上限")
					}
					d.Inputs = append(d.Inputs, "已确认的取舍："+resolution)
				}
				d.Processed = len(d.Inputs)
				d.NeedsAnalysis = false
				d.invalidate(now)
				d.saveVersion(draft)
				d.Status = "已保存手动修改"
				stop = true
			case "settings":
				mode := a.Form["mode"]
				switch mode {
				case "feature", "feature_design", "feature_design_pause", "bug":
				default:
					return DiscussionFeedback("请选择合法的流程模板")
				}
				ref := strings.TrimSpace(a.Form["ref"])
				if ref == "" {
					ref = "HEAD"
				}
				cmd := strings.TrimSpace(a.Form["command"])
				targets := strings.TrimSpace(a.Form["targets"])
				if len(ref) > 256 || len([]rune(cmd)) > 1000 || strings.ContainsAny(cmd, "\r\n\x00") ||
					len([]rune(targets)) > 1000 {
					return DiscussionFeedback("执行设置超出限制")
				}
				for _, p := range strings.Split(targets, ",") {
					p = strings.TrimSpace(p)
					if p != "" && !config.ValidDiscussionPath(strings.TrimSuffix(p, "/**")) {
						return DiscussionFeedback("涉及路径须为仓库相对路径")
					}
				}
				if len(d.Versions) >= 20 {
					return DiscussionFeedback("草稿版本已达上限")
				}
				if ref != d.Baseline.Ref {
					d.Baseline.Pinned = false
					d.Baseline.SHA = ""
				}
				d.Baseline.Ref, d.Baseline.Command, d.Baseline.Targets, d.Baseline.Mode = ref, cmd, targets, mode
				d.ManualMode = true
				d.Phase = discussing
				d.BasisDirty = true
				d.invalidate(now)
			case "pin":
				if len(d.Versions) >= 20 {
					return DiscussionFeedback("草稿版本已达上限")
				}
				if d.Baseline.SHA == "" {
					return errDiscussionStale
				}
				d.Baseline.Ref = d.Baseline.SHA
				d.Phase = discussing
				d.Baseline.Pinned = true
				d.BasisDirty = true
				d.invalidate(now)
			case "input":
				if !d.addInput(a.Form["idea"], now) {
					return DiscussionFeedback("请输入有效内容或检查本草稿的输入上限")
				}
			case "retry":
				if len(d.Versions) >= 20 {
					return DiscussionFeedback("草稿版本已达上限")
				}
				if d.Calls >= s.policy.MaxCalls {
					return DiscussionFeedback("分析调用额度已用完，可手动修改需求")
				}
				if len(d.Inputs) == 0 {
					return DiscussionFeedback("请先发送需求描述")
				}
				d.NeedsAnalysis = true
				d.AnalysisFailed = false
				d.Status = ""
				d.Phase = discussing
				d.invalidate(now)
			case "pause", "discard":
				snap.closeDiscussion(d, now, a.Action == "discard")
				stop = true
			case "confirm":
				if d.Phase != discussionReady || snap.Active != d.ID || !d.confirmable() ||
					d.Current.Digest() != a.Digest || d.Current.Baseline != d.Baseline {
					return errDiscussionStale
				}
				d.Phase = discussionCreating
				snap.Active = ""
				d.ConfirmDigest = a.Digest
				d.ConfirmCard = a.Message
				d.ConfirmRev = a.Revision
				d.TaskID = d.LifecycleID()
				d.Launch = "RESERVED"
				d.invalidate(now)
			default:
				return errDiscussionStale
			}
		}
		// Consume controls in place. A synchronous page is bound to the
		// callback message only after all revision guards above have passed.
		switch a.Action {
		case "pause", "save", "open":
			if d.Phase == discussionPaused || !d.NeedsAnalysis && !d.BasisDirty {
				d.CardID, d.Deliver = a.Message, false
				view(d, "", "")
			} else {
				d.PatchID = a.Message
				d.Panel = "page"
			}
		case "discard":
			view(d, "pending", "")
		case "confirm", "settings", "pin", "retry", "input":
			d.PatchID = a.Message
			d.Panel = "page"
		}
		if fromEntry && a.Action == "open" {
			snap.EntryMessage = ""
			snap.LastHint = time.Time{}
		}
		snap.Seen["e:"+a.Event] = now
		return nil
	})
	if err == nil {
		if stop {
			s.stopDiscussionJob(a.Owner, a.ID)
		}
		s.signal()
	}
	return result, err
}

func discussionLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func (d *Discussion) HasOpenQuestions() bool {
	a := d.Analysis
	return a != nil && (a.Kind != "draft" || len(a.Questions) > 0 || len(a.Blockers) > 0)
}

func (d *Discussion) confirmable() bool {
	return d.Current != nil && d.Current.Draft.Valid() && d.Current.Number > 0 && d.Current.Baseline == d.Baseline &&
		d.Baseline.SHA != "" && d.Baseline.Command != "" && !d.BasisDirty && !d.BasisChanged && !d.NeedsAnalysis &&
		d.Attempt == "" && d.Processed == len(d.Inputs) && !d.HasOpenQuestions()
}

func (d *Discussion) saveVersion(draft engine.RequirementDraft) {
	draft.Mode = d.Baseline.Mode
	next := DiscussionVersion{Number: len(d.Versions) + 1, Draft: draft, Baseline: d.Baseline}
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

// Both entry paths reserve a lifecycle ID and enforce the same repository
// and draft limits in the transaction that consumes the incoming event.
func (s *DiscussionService) beginDiscussion(snap *discussionSnapshot, alias, message string, now time.Time) (*Discussion, error) {
	repo, err := canonicalDiscussionRepo(s.cfg.Remote.AllowedRepos[alias])
	if err != nil || s.cfg.Remote.AllowedRepos[alias] == "" {
		return nil, DiscussionFeedback("请选择可用的授权仓库")
	}
	count := 0
	for _, item := range snap.Drafts {
		if item.Phase != discussionCreated && item.Phase != discussionDiscarded && !s.expired(item) {
			count++
		}
	}
	if count >= 10 {
		return nil, DiscussionFeedback("未完成草稿已达上限")
	}
	item := &Discussion{ID: newDiscussionID(), Alias: alias, Phase: discussing, Revision: 1, Updated: now,
		Baseline:   DiscussionBaseline{Ref: "HEAD", Mode: "feature_design_pause", RepoHash: state.SHA256String(repo)},
		BasisDirty: true, ReplyID: message}
	snap.Drafts[item.ID] = item
	snap.Design = nil
	snap.Active = item.ID
	snap.Activated = now.Truncate(time.Millisecond)

	snap.EntryMessage = ""
	snap.Quick = false
	snap.LastHint = time.Time{}
	return item, nil
}

func (snap *discussionSnapshot) closeDiscussion(d *Discussion, now time.Time, discard bool) {
	d.Phase = discussionPaused
	if discard {
		d.Phase = discussionDiscarded
	}
	if snap.Active == d.ID {
		snap.Active = ""
	}
	d.invalidate(now)
	d.Status = ""
}

func (s *DiscussionService) stopDiscussionJob(owner DiscussionOwner, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if job := s.busy[discussionKey(owner)]; job.id == id && job.cancel != nil {
		job.cancel()
	}
}
