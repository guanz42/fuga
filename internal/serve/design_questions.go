package serve

import (
	"context"

	"path/filepath"
	"strings"
	"time"

	"fuga/internal/engine"
	"fuga/internal/state"
)

const designQuestion = "DESIGN_QUESTION"

// Questions have a separate history. Only the user's notes are ever copied
// to decision.md, even if an answer contains imperative language.
func isDesignQuestion(text string) bool {
	if strings.HasPrefix(text, "意见：") || strings.HasPrefix(text, "意见:") {
		return false
	}
	return strings.HasPrefix(text, "问：") || strings.HasPrefix(text, "问:") ||
		strings.HasSuffix(text, "？") || strings.HasSuffix(text, "?")
}

func (s *DiscussionService) queueDesignQuestion(snap *discussionSnapshot, text string, now time.Time) string {
	d := snap.Design
	q := snap.DesignQA
	if q != nil && (q.ID != d.Session || q.Status == "进程状态待核对") {
		return "上一次问答的进程状态待核对。仍可直接发送修改意见。"
	}
	if q == nil {
		q = &Discussion{ID: d.Session, Phase: designQuestion}
		snap.DesignQA = q
	}
	if q.Calls >= s.policy.MaxCalls || !q.addInput(text, now) {
		return "本次设计问答已达上限。仍可直接发修改意见或发“核对意见”。"
	}
	q.Phase = designQuestion
	q.Deliver = false
	return ""
}

// A switched or expired chat must not retain its transcript. Preserve
// in-flight process metadata until the normal recovery guard clears it.
func (snap *discussionSnapshot) clearDetachedQA() {
	q := snap.DesignQA
	if q == nil || snap.Design != nil && snap.Design.Session == q.ID {
		return
	}
	if q.Attempt == "" {
		snap.DesignQA = nil
		return
	}
	q.Inputs, q.Replies = nil, nil
	q.NeedsAnalysis, q.Deliver = false, false
}

func (s *DiscussionService) workDesignQuestion(ctx context.Context, snap discussionSnapshot, q *Discussion, update discussionUpdate) {
	d := snap.Design
	if d == nil || d.Session != q.ID || !s.Allows(snap.Owner) {
		return
	}
	if !s.designCurrent(snap.Owner, d.Target) || s.now().Sub(d.Updated) >= designChatTTL {
		if err := update(func(cur *discussionSnapshot, _ *Discussion) error {
			if cur.Design == nil || cur.Design.Session != q.ID {
				return staleDesign
			}
			cur.Design = nil
			return nil
		}); err == nil {
			s.replyDesign(snap.Owner, q.ID, staleDesign.Error())
		}
		return
	}
	if q.NeedsAnalysis {
		ctx, cancel := context.WithTimeout(ctx, time.Duration(s.policy.TimeoutSec)*time.Second)
		defer cancel()
		st, err := s.loadDiscussionTask(d.Target.TaskID)
		if err != nil || st.TaskID != d.Target.TaskID || st.TransitionSeq != d.Target.Seq || st.Version != d.Target.Version {
			s.analysisStatus(q, update, "无法读取当前设计")
			return
		}
		content, err := readDesignFile(filepath.Join(s.actions.runsRoot, st.TaskID), st)
		if err != nil || content == "" || state.SHA256String(content) != d.Target.Hash {
			s.analysisStatus(q, update, "设计文件发生变化")
			return
		}
		in := engine.DiscussionInput{Messages: q.Inputs, Design: &engine.DesignInquiry{
			Content: truncateDesign(content, maxFullDesignRunes, "\n（仅提供了部分设计稿）"), Answers: q.Replies, Notes: d.Notes,
		}}
		s.runAnalysis(ctx, snap.Owner, q, in, update)
		return
	}
	text := q.Replies[len(q.Inputs)]
	if text == "" {
		text = "这次设计问答未完成，已记录的意见不受影响。可稍后重新提问。"
		if q.Attempt != "" {
			text = "问答进程状态待核对，请在主机检查。"
		}
	}
	// Recheck the bound session after any asynchronous analysis before delivery.
	if err := update(func(cur *discussionSnapshot, live *Discussion) error {
		if cur.Design == nil || cur.Design.Session != q.ID || live.Revision != q.Revision {
			return staleDesign
		}
		return nil
	}); err != nil {
		return
	}
	s.deliverView(ctx, snap, q, DiscussionView{Text: text}, update)
}

// A text request brings the review to the bottom of the conversation.
// Only a successful send of the still-current review transfers card authority.
func (s *DiscussionService) sendDesignReview(o DiscussionOwner, d DesignChat) {
	s.actions.Jobs().Go(func(ctx context.Context) {
		receipt, err := s.send(ctx, o, DiscussionView{Design: &d}, d.Review)
		if err != nil || receipt.Chat != o.Chat || receipt.Message == "" {
			s.replyDesign(o, d.Session, "核对卡发送失败。请重新发“核对意见”，或点设计卡上的「核对意见」。")
			return
		}
		_ = s.change(o, func(snap *discussionSnapshot) error {
			if snap.Design == nil || snap.Design.Session != d.Session || snap.Design.Review != d.Review {
				return staleDesign
			}
			snap.Design.Message = receipt.Message
			return nil
		})
	})
}
