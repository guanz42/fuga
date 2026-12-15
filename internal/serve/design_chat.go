package serve

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"fuga/internal/engine"
)

const designChatTTL = 30 * time.Minute
const staleDesign = DiscussionFeedback("讨论已结束或设计有变化，请从任务列表查看最新设计")

// DesignChat is private to one DiscussionOwner. Review is a one-time token
// for the exact notes displayed on the bound message.
type DesignChat struct {
	Target                            engine.DesignTarget
	Session, Message, ReplyID, Review string
	Notes                             []string
	Updated                           time.Time
}

func (d DesignChat) Feedback() string { return strings.Join(d.Notes, "\n\n") }

func (s *DiscussionService) designCurrent(o DiscussionOwner, target engine.DesignTarget) bool {
	if s.actions.Jobs().IsActive(target.TaskID) {
		return false
	}
	if s.watcher != nil {
		if route := s.watcher.taskRoute(target.TaskID); route.ChatID != "" && (route.ChatID != o.Chat || route.ChannelID != o.Channel) {
			return false
		}
	}
	st, err := s.loadDiscussionTask(target.TaskID)
	if err != nil || !target.Matches(st, filepath.Join(s.actions.runsRoot, target.TaskID)) {
		return false
	}
	return st.DiscussionSource == nil || st.DiscussionSource.RouteHash == discussionRouteHash(o.Channel, o.App, o.User, o.Chat)
}

func (s *DiscussionService) recordDesignInput(snap *discussionSnapshot, text string, now time.Time) string {
	d := snap.Design
	if now.Sub(d.Updated) >= designChatTTL || !s.designCurrent(snap.Owner, d.Target) {
		snap.Design = nil
		return "本条未记录。" + staleDesign.Error()
	}
	d.Updated = now
	switch strings.TrimRight(text, "。！!") {
	case "撤回上一条":
		if len(d.Notes) == 0 {
			return "当前没有设计意见。请直接发送修改建议。"
		}
		d.Notes = d.Notes[:len(d.Notes)-1]
	case "核对意见":
		return "还没有修改意见。直接发修改建议，或用“问：”提问。"
	case "确认", "提交", "提交意见并重写设计":
		return "发“核对意见”查看全文，再点「提交意见并重写设计」。"
	default:
		if isDesignQuestion(text) {
			return s.queueDesignQuestion(snap, text, now)
		}
		text = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(text, "意见："), "意见:"))
		if text == "" {
			return "请在“意见：”后写下修改建议。"
		}
		notes := append(d.Notes, text)
		if len([]rune(strings.Join(notes, "\n\n"))) > 3000 || len(notes) > 50 {
			return "这条没有记录。意见合计最多 3000 字、50 条，可发“撤回上一条”后精简。"
		}
		d.Notes = notes
	}
	d.Review = ""
	return fmt.Sprintf("%s · 设计 v%d 现有 %d 条意见。可继续发消息，或发“核对意见”。", d.Target.TaskID, d.Target.Version, len(d.Notes))
}

func (s *DiscussionService) replyDesign(o DiscussionOwner, session, reply string) {
	s.actions.Jobs().Go(func(ctx context.Context) {
		receipt, err := s.send(ctx, o, DiscussionView{Text: reply}, newDiscussionID())
		if err != nil || receipt.Chat != o.Chat {
			slog.Warn("design reply delivery failed")
			return
		}
		_ = s.change(o, func(snap *discussionSnapshot) error {
			if snap.Design == nil || snap.Design.Session != session {
				return staleDesign
			}
			snap.Design.ReplyID = receipt.Message
			return nil
		})
	})
}

// ApplyDesignChat consumes the confirmation before performing any task I/O
// with side effects. Replayed callbacks cannot append the same decision.
func (s *DiscussionService) ApplyDesignChat(a DiscussionAction, seq int64, session string) (*DesignChat, error) {
	if !s.Allows(a.Owner) || a.Owner.Chat == "" || a.Event == "" || a.Message == "" || a.ID == "" || seq <= 0 {
		return nil, staleDesign
	}
	var result *DesignChat
	var expired bool
	var activated time.Time
	err := s.change(a.Owner, func(snap *discussionSnapshot) error {
		now := s.now()
		if !snap.Seen["e:"+a.Event].IsZero() {
			return staleDesign
		}
		snap.Seen["e:"+a.Event] = now
		d := snap.Design
		if a.Action == "start" {
			if active := snap.Drafts[snap.Active]; active != nil && !s.expired(active) && active.Phase != discussionCreated {
				return DiscussionFeedback("请先发“查看草稿”暂存当前需求，再讨论设计")
			}
			st, err := s.loadDiscussionTask(a.ID)
			if err != nil {
				return staleDesign
			}
			target := engine.DesignTarget{TaskID: a.ID, Seq: seq, Version: st.Version, Hash: st.Hashes.DesignMD}
			if !s.designCurrent(a.Owner, target) {
				return staleDesign
			}
			if d == nil || d.Target != target || now.Sub(d.Updated) >= designChatTTL {
				d = &DesignChat{Target: target}
			}
			d.Session, d.Message, d.Review = newDiscussionID(), a.Message, ""
			d.ReplyID = ""
			snap.Design = d
			snap.Activated = now.Truncate(time.Millisecond)
		} else {
			if d == nil || d.Message != a.Message || d.Session != session || d.Target.TaskID != a.ID || d.Target.Seq != seq {
				return staleDesign
			}
			if a.Action == "exit" {
				snap.Design = nil
				return nil
			}
			if now.Sub(d.Updated) >= designChatTTL || !s.designCurrent(a.Owner, d.Target) {
				snap.Design = nil
				expired = true
				return nil
			}
			switch a.Action {
			case "review":
				if len(d.Notes) == 0 {
					return DiscussionFeedback("请先在单聊发送设计意见")
				}
				d.Review = newDiscussionID()
			case "submit":
				if d.Review == "" || d.Review != a.Digest || len(d.Notes) == 0 {
					return DiscussionFeedback("意见已变化，请重新核对意见")
				}
				activated = snap.Activated
				snap.Design = nil
			default:
				return staleDesign
			}
		}
		d.Updated = now
		result = d
		return nil
	})
	if err != nil {
		return nil, err
	}
	if expired {
		return nil, staleDesign
	}
	if a.Action != "submit" {
		return result, nil
	}
	eng := engine.New(s.actions.baseCfg, nil, nil)
	if _, err := eng.UpdateDesignDecision(result.Target, result.Feedback()); err != nil {
		// Retain notes after transient lock contention, but never revive an
		// older conversation after the owner has switched tasks.
		if restoreErr := s.change(a.Owner, func(snap *discussionSnapshot) error {
			if snap.Design != nil || !snap.Activated.Equal(activated) || !s.designCurrent(a.Owner, result.Target) {
				return staleDesign
			}
			result.Review = ""
			snap.Design = result
			return nil
		}); restoreErr == nil {
			return nil, DiscussionFeedback("未写入意见，草稿已保留。请稍后重新核对再提交")
		}
		return nil, DiscussionFeedback("未写入意见。请检查任务状态和设计版本后重新讨论")
	}
	if err := s.actions.StartResume(a.ID, ""); err != nil {
		return nil, DiscussionFeedback("意见已写入，自动恢复失败。请从任务列表恢复，无需重复提交")
	}
	return nil, nil
}
