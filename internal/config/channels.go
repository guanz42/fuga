package config

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

var channelIDRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)

const (
	ChannelTypeFeishu   = "feishu"
	ChannelTypeTelegram = "telegram"
	ChannelTypeDingTalk = "dingtalk"
	ChannelTypeWeCom    = "wecom"
)

// ChannelAllowlist defines Fail-Closed operator and optional chat allowlists for one IM channel.
type ChannelAllowlist struct {
	Users []string `json:"users,omitempty"`
	Chats []string `json:"chats,omitempty"`
}

// FeishuChannelConfig configures a Feishu / Lark self-built app over WebSocket long connection.
type FeishuChannelConfig struct {
	AppID        string `json:"app_id,omitempty"`
	AppSecret    string `json:"app_secret,omitempty"`
	NotifyChatID string `json:"notify_chat_id,omitempty"`
}

// TelegramChannelConfig configures a Telegram Bot adapter (planned for Phase 3).
type TelegramChannelConfig struct {
	BotToken      string `json:"bot_token,omitempty"`
	NotifyChatID  string `json:"notify_chat_id,omitempty"`
	EnableMiniApp bool   `json:"enable_mini_app,omitempty"`
}

// DingTalkChannelConfig configures a DingTalk Stream Mode adapter using the official SDK (planned for Phase 3).
type DingTalkChannelConfig struct {
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	NotifyChatID string `json:"notify_chat_id,omitempty"`
}

// WeComChannelConfig configures a zero-public-IP WeCom bot webhook adapter (planned for Phase 3).
type WeComChannelConfig struct {
	WebhookURL     string   `json:"webhook_url,omitempty"`
	NotifyMentions []string `json:"notify_mentions,omitempty"`
}

// ChannelConfig declares one configured IM channel instance under remote.channels.
type ChannelConfig struct {
	ID            string                 `json:"id"`
	Type          string                 `json:"type"`
	Enabled       bool                   `json:"enabled"`
	DefaultNotify bool                   `json:"default_notify,omitempty"`
	Allowlist     ChannelAllowlist       `json:"allowlist,omitempty"`
	Feishu        *FeishuChannelConfig   `json:"feishu,omitempty"`
	Telegram      *TelegramChannelConfig `json:"telegram,omitempty"`
	DingTalk      *DingTalkChannelConfig `json:"dingtalk,omitempty"`
	WeCom         *WeComChannelConfig    `json:"wecom,omitempty"`
}

// ResolveEnvRef resolves "env:VAR_NAME" references from the host environment; plain values are trimmed.
func ResolveEnvRef(raw string) string {
	v := strings.TrimSpace(raw)
	if strings.HasPrefix(v, "env:") {
		name := strings.TrimSpace(strings.TrimPrefix(v, "env:"))
		if name == "" {
			return ""
		}
		return strings.TrimSpace(os.Getenv(name))
	}
	return v
}

// AllowsUser reports whether userID is explicitly authorized in this channel's Fail-Closed allowlist.
func (c ChannelConfig) AllowsUser(userID string) bool {
	userID = strings.TrimSpace(userID)
	if userID == "" || len(c.Allowlist.Users) == 0 {
		return false
	}
	return slices.ContainsFunc(c.Allowlist.Users, func(v string) bool {
		return strings.TrimSpace(v) == userID
	})
}

// AllowsChat reports whether chatID is allowed by this channel's optional chat allowlist.
// When Allowlist.Chats is empty, any non-empty chatID (or empty for menu events without chat_id) is allowed.
func (c ChannelConfig) AllowsChat(chatID string) bool {
	chatID = strings.TrimSpace(chatID)
	if len(c.Allowlist.Chats) == 0 {
		return true
	}
	if chatID == "" {
		return false
	}
	return slices.ContainsFunc(c.Allowlist.Chats, func(v string) bool {
		return strings.TrimSpace(v) == chatID
	})
}

// DefaultNotifyChat returns the channel's configured default outbound target chat ID.
func (c ChannelConfig) DefaultNotifyChat() string {
	switch c.Type {
	case ChannelTypeFeishu:
		if c.Feishu != nil {
			return ResolveEnvRef(c.Feishu.NotifyChatID)
		}
	case ChannelTypeTelegram:
		if c.Telegram != nil {
			return ResolveEnvRef(c.Telegram.NotifyChatID)
		}
	case ChannelTypeDingTalk:
		if c.DingTalk != nil {
			return ResolveEnvRef(c.DingTalk.NotifyChatID)
		}
	}
	return ""
}

// AppID returns the platform application identifier for channel identity binding.
func (c ChannelConfig) AppID() string {
	switch c.Type {
	case ChannelTypeFeishu:
		if c.Feishu != nil {
			return ResolveEnvRef(c.Feishu.AppID)
		}
	case ChannelTypeDingTalk:
		if c.DingTalk != nil {
			return ResolveEnvRef(c.DingTalk.ClientID)
		}
	}
	return c.ID
}

// ChannelByID returns the configured channel matching id.
func (r RemoteConfig) ChannelByID(id string) (ChannelConfig, bool) {
	id = strings.TrimSpace(id)
	for _, ch := range r.Channels {
		if ch.ID == id {
			return ch, true
		}
	}
	return ChannelConfig{}, false
}

// EnabledChannels returns all channels with Enabled == true.
func (r RemoteConfig) EnabledChannels() []ChannelConfig {
	var out []ChannelConfig
	for _, ch := range r.Channels {
		if ch.Enabled {
			out = append(out, ch)
		}
	}
	return out
}

// HasEnabledChannel reports whether at least one IM channel is enabled.
func (r RemoteConfig) HasEnabledChannel() bool {
	for _, ch := range r.Channels {
		if ch.Enabled {
			return true
		}
	}
	return false
}

// HandoffTicketsEnabled reports whether IM -> Mobile Web one-time signed handoff tickets are enabled.
func (r RemoteConfig) HandoffTicketsEnabled() bool {
	if r.HandoffTicketEnabled == nil {
		return true
	}
	return *r.HandoffTicketEnabled
}

func validateChannels(channels []ChannelConfig) error {
	seen := make(map[string]string, len(channels))
	for i, ch := range channels {
		id := strings.TrimSpace(ch.ID)
		if !channelIDRE.MatchString(id) {
			return fmt.Errorf("invalid remote.channels[%d].id %q: must match %s", i, ch.ID, channelIDRE.String())
		}
		lower := strings.ToLower(id)
		if prev, dup := seen[lower]; dup {
			return fmt.Errorf("duplicate remote.channels id %q (conflicts with %q case-insensitively)", id, prev)
		}
		seen[lower] = id

		switch ch.Type {
		case ChannelTypeFeishu:
			if ch.Telegram != nil || ch.DingTalk != nil || ch.WeCom != nil {
				return fmt.Errorf("invalid remote.channels[%q]: feishu channel must only configure the feishu block", id)
			}
		case ChannelTypeTelegram:
			if ch.Feishu != nil || ch.DingTalk != nil || ch.WeCom != nil {
				return fmt.Errorf("invalid remote.channels[%q]: telegram channel must only configure the telegram block", id)
			}
		case ChannelTypeDingTalk:
			if ch.Feishu != nil || ch.Telegram != nil || ch.WeCom != nil {
				return fmt.Errorf("invalid remote.channels[%q]: dingtalk channel must only configure the dingtalk block", id)
			}
		case ChannelTypeWeCom:
			if ch.Feishu != nil || ch.Telegram != nil || ch.DingTalk != nil {
				return fmt.Errorf("invalid remote.channels[%q]: wecom channel must only configure the wecom block", id)
			}
		default:
			return fmt.Errorf("invalid remote.channels[%q].type %q: must be one of feishu, telegram, dingtalk, wecom", id, ch.Type)
		}
	}
	return nil
}
