package mobile

import (
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"
)

// WizardSession tracks a multi-step conversational form fallback for channels that lack native
// inline forms (e.g. Telegram, DingTalk, WeCom).
type WizardSession struct {
	ID         string
	ChannelID  ChannelID
	UserID     string
	ChatID     string
	MessageID  string
	Form       FormSpec
	Step       int
	Values     map[string]string
	UpdatedAt  time.Time
}

const wizardTTL = 15 * time.Minute

// CapabilityAdapter provides channel-capability degradation primitives:
//  1. Two-step in-place confirmation cards when NativeConfirmDialog == false.
//  2. Step-by-step conversational micro-wizards when InlineForm == false.
type CapabilityAdapter struct {
	mu      sync.Mutex
	wizards map[string]*WizardSession // key: channelID + "\x00" + userID + "\x00" + chatID
	now     func() time.Time
}

func NewCapabilityAdapter() *CapabilityAdapter {
	return &CapabilityAdapter{
		wizards: make(map[string]*WizardSession),
		now:     time.Now,
	}
}

func wizardKey(ch ChannelID, userID, chatID string) string {
	return string(ch) + "\x00" + strings.TrimSpace(userID) + "\x00" + strings.TrimSpace(chatID)
}

// NeedsTwoStepConfirm reports whether a button with Confirm requires an in-place confirmation card.
func NeedsTwoStepConfirm(caps ChannelCapabilities, confirm *ConfirmSpec, params map[string]string) bool {
	if caps.NativeConfirmDialog || confirm == nil {
		return false
	}
	return params["confirmed"] != "1"
}

// BuildTwoStepConfirmCard renders an explicit in-place confirmation card for channels without
// native confirmation popups.
func BuildTwoStepConfirmCard(confirm ConfirmSpec, action ActionPayload, cancelAction ActionPayload) CardDoc {
	confirmedParams := maps.Clone(action.Params)
	if confirmedParams == nil {
		confirmedParams = map[string]string{}
	}
	confirmedParams["confirmed"] = "1"
	return CardDoc{
		Kind:    CardKindConfirm,
		Tone:    ToneAwaitingDecision,
		Title:   confirm.Title,
		Verdict: confirm.Text,
		Badges:  []StatusBadge{{Label: "二次确认", Tone: ToneAwaitingDecision}},
		Actions: []ActionGroup{
			{
				Buttons: []ButtonSpec{
					{
						Label:   "确认执行",
						Style:   "danger",
						Payload: ActionPayload{Action: action.Action, Params: confirmedParams},
					},
					{
						Label:   "取消",
						Style:   "default",
						Payload: cancelAction,
					},
				},
			},
		},
		Footer: "仅在你明确点击「确认执行」后才会触发状态变更。",
	}
}

// StartWizard begins a step-by-step form flow and returns the first step's CardDoc.
func (c *CapabilityAdapter) StartWizard(ch ChannelID, userID, chatID, messageID string, form FormSpec) CardDoc {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.pruneLocked(now)
	vals := make(map[string]string, len(form.Fields))
	for _, f := range form.Fields {
		if f.Initial != "" {
			vals[f.Name] = f.Initial
		}
	}
	sess := &WizardSession{
		ChannelID: ch,
		UserID:    strings.TrimSpace(userID),
		ChatID:    strings.TrimSpace(chatID),
		MessageID: messageID,
		Form:      form,
		Step:      0,
		Values:    vals,
		UpdatedAt: now,
	}
	c.wizards[wizardKey(ch, userID, chatID)] = sess
	return renderWizardCard(sess)
}

// ActiveWizard returns the current non-expired wizard session for the actor, if any.
func (c *CapabilityAdapter) ActiveWizard(ch ChannelID, userID, chatID string) (*WizardSession, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.pruneLocked(now)
	sess, ok := c.wizards[wizardKey(ch, userID, chatID)]
	if !ok {
		return nil, false
	}
	cp := *sess
	cp.Values = maps.Clone(sess.Values)
	return &cp, true
}

// ApplyWizardChoice records a button selection or skip/back/cancel action on an active wizard.
// When completed is true, the caller should dispatch the original form's SubmitAction with values.
func (c *CapabilityAdapter) ApplyWizardChoice(ch ChannelID, userID, chatID, op, value string) (doc CardDoc, submit *ActionPayload, values map[string]string, cancelled bool, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := wizardKey(ch, userID, chatID)
	now := c.now()
	c.pruneLocked(now)
	sess, exists := c.wizards[key]
	if !exists {
		return CardDoc{}, nil, nil, false, false
	}
	sess.UpdatedAt = now
	switch op {
	case "cancel":
		delete(c.wizards, key)
		return CardDoc{
			Kind:    CardKindResult,
			Tone:    ToneNeutral,
			Title:   "已取消操作",
			Verdict: "未提交任何更改。",
		}, nil, nil, true, true
	case "back":
		if sess.Step > 0 {
			sess.Step--
		}
		return renderWizardCard(sess), nil, nil, false, true
	case "skip":
		if sess.Step < len(sess.Form.Fields) && !sess.Form.Fields[sess.Step].Required {
			sess.Step++
		}
		return renderWizardCard(sess), nil, nil, false, true
	case "select":
		if sess.Step < len(sess.Form.Fields) {
			f := sess.Form.Fields[sess.Step]
			sess.Values[f.Name] = value
			sess.Step++
		}
		return renderWizardCard(sess), nil, nil, false, true
	case "submit":
		finalVals := maps.Clone(sess.Values)
		act := sess.Form.SubmitAction
		delete(c.wizards, key)
		return CardDoc{}, &act, finalVals, false, true
	}
	return renderWizardCard(sess), nil, nil, false, true
}

// ReceiveWizardText consumes a direct-chat text reply for a text/multiline wizard step.
func (c *CapabilityAdapter) ReceiveWizardText(ch ChannelID, userID, chatID, text string) (CardDoc, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := wizardKey(ch, userID, chatID)
	now := c.now()
	c.pruneLocked(now)
	sess, exists := c.wizards[key]
	if !exists || sess.Step >= len(sess.Form.Fields) {
		return CardDoc{}, false
	}
	field := sess.Form.Fields[sess.Step]
	if field.Kind == "select" {
		return CardDoc{}, false
	}
	sess.Values[field.Name] = strings.TrimSpace(text)
	sess.Step++
	sess.UpdatedAt = now
	return renderWizardCard(sess), true
}

func (c *CapabilityAdapter) pruneLocked(now time.Time) {
	for k, s := range c.wizards {
		if now.Sub(s.UpdatedAt) >= wizardTTL {
			delete(c.wizards, k)
		}
	}
}

func renderWizardCard(s *WizardSession) CardDoc {
	total := len(s.Form.Fields)
	if s.Step >= total {
		var lines []string
		for _, f := range s.Form.Fields {
			v := strings.TrimSpace(s.Values[f.Name])
			if v == "" {
				v = "（默认/留空）"
			}
			lines = append(lines, fmt.Sprintf("- **%s**：%s", f.Label, v))
		}
		return CardDoc{
			Kind:    CardKindWizard,
			Tone:    ToneAwaitingDecision,
			Title:   "确认提交 · " + s.Form.SubmitLabel,
			Badges:  []StatusBadge{{Label: "核对配置", Tone: ToneAwaitingDecision}},
			Verdict: "请核对以下已填写内容，确认无误后点击提交。",
			Sections: []CardSection{{Markdown: strings.Join(lines, "\n")}},
			Actions: []ActionGroup{{
				Buttons: []ButtonSpec{
					{Label: s.Form.SubmitLabel, Style: "primary", Payload: ActionPayload{Action: "wizard_submit"}},
					{Label: "上一步", Style: "default", Payload: ActionPayload{Action: "wizard_back"}},
					{Label: "取消", Style: "default", Payload: ActionPayload{Action: "wizard_cancel"}},
				},
			}},
		}
	}
	field := s.Form.Fields[s.Step]
	doc := CardDoc{
		Kind:   CardKindWizard,
		Tone:   ToneAwaitingDecision,
		Title:  fmt.Sprintf("%s（第 %d/%d 步）", field.Label, s.Step+1, total),
		Badges: []StatusBadge{{Label: fmt.Sprintf("步骤 %d/%d", s.Step+1, total), Tone: ToneAwaitingDecision}},
	}
	var nav []ButtonSpec
	if field.Kind == "select" {
		doc.Verdict = "请点击下方选项完成选择："
		var optBtns []ButtonSpec
		for _, opt := range field.Options {
			optBtns = append(optBtns, ButtonSpec{
				Label:   opt.Label,
				Style:   "default",
				Payload: ActionPayload{Action: "wizard_select", Params: map[string]string{"value": opt.Value}},
			})
		}
		if len(optBtns) > 0 {
			doc.Actions = append(doc.Actions, ActionGroup{Buttons: optBtns})
		}
	} else {
		hint := field.Placeholder
		if hint == "" {
			hint = "请直接在聊天框发送文本回复。"
		}
		doc.Verdict = "请在聊天框直接回复「" + field.Label + "」：" + hint
	}
	if !field.Required {
		nav = append(nav, ButtonSpec{Label: "跳过此项", Style: "default", Payload: ActionPayload{Action: "wizard_skip"}})
	}
	if s.Step > 0 {
		nav = append(nav, ButtonSpec{Label: "上一步", Style: "default", Payload: ActionPayload{Action: "wizard_back"}})
	}
	nav = append(nav, ButtonSpec{Label: "取消", Style: "default", Payload: ActionPayload{Action: "wizard_cancel"}})
	doc.Actions = append(doc.Actions, ActionGroup{Buttons: nav})
	return doc
}
