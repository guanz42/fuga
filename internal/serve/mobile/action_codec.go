package mobile

import (
	"crypto/rand"
	"encoding/base64"
	"maps"
	"strconv"
	"strings"
	"time"

	"fuga/internal/serve"
)

const (
	actionTokenPrefix = "a:"
	compactNavPrefix  = "v1|"
	actionTokenTTL    = 7 * 24 * time.Hour
)

// ActionCodec encodes ActionPayload into compact callback strings (<= 18B for stateful actions)
// so strict byte-limited platforms (Telegram 64B, WeCom 128B) remain secure and tamper-proof.
type ActionCodec struct {
	store serve.ActionTokenStore
	now   func() time.Time
}

// NewActionCodec builds an ActionCodec backed by store.
func NewActionCodec(store serve.ActionTokenStore) *ActionCodec {
	return &ActionCodec{store: store, now: time.Now}
}

// Encode serializes payload into a compact string bounded by maxBytes (0 = always prefer compact/token).
// Pure navigation (task_list / task_open) uses stateless compact encoding when it fits; write and
// context-heavy actions mint an 18-byte server-side opaque token bound to channel & actor.
func (c *ActionCodec) Encode(channelID ChannelID, userID, chatID string, payload ActionPayload, maxBytes int) string {
	if compact, ok := encodeCompactNav(payload); ok && (maxBytes <= 0 || len(compact) <= maxBytes) {
		return compact
	}
	if c == nil || c.store == nil {
		return ""
	}
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return ""
	}
	token := actionTokenPrefix + base64.RawURLEncoding.EncodeToString(raw[:]) // 2 + 16 = 18 bytes
	params := maps.Clone(payload.Params)
	var seq int64
	if params != nil {
		if s := strings.TrimSpace(params["transition_seq"]); s != "" {
			seq, _ = strconv.ParseInt(s, 10, 64)
		}
	}
	rec := serve.ActionTokenRecord{
		ChannelID:     string(channelID),
		UserID:        strings.TrimSpace(userID),
		ChatID:        strings.TrimSpace(chatID),
		TaskID:        strings.TrimSpace(params["task_id"]),
		TransitionSeq: seq,
		Action:        strings.TrimSpace(payload.Action),
		Params:        params,
		ExpiresAt:     c.now().Add(actionTokenTTL).Unix(),
	}
	if err := c.store.SaveActionToken(token, rec); err != nil {
		return ""
	}
	return token
}

// Resolve decodes a compact navigation string or resolves an opaque server-side token while
// verifying channel and optional user/chat binding.
func (c *ActionCodec) Resolve(channelID ChannelID, userID, chatID, raw string) (ActionPayload, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ActionPayload{}, false
	}
	if strings.HasPrefix(raw, compactNavPrefix) {
		return decodeCompactNav(raw)
	}
	if !strings.HasPrefix(raw, actionTokenPrefix) || c == nil || c.store == nil {
		return ActionPayload{}, false
	}
	rec, ok := c.store.LookupActionToken(raw)
	if !ok {
		return ActionPayload{}, false
	}
	if rec.ChannelID != "" && rec.ChannelID != string(channelID) {
		return ActionPayload{}, false
	}
	if rec.UserID != "" && strings.TrimSpace(userID) != "" && rec.UserID != strings.TrimSpace(userID) {
		return ActionPayload{}, false
	}
	if rec.ChatID != "" && strings.TrimSpace(chatID) != "" && rec.ChatID != strings.TrimSpace(chatID) {
		return ActionPayload{}, false
	}
	params := maps.Clone(rec.Params)
	if params == nil {
		params = map[string]string{}
	}
	if rec.TaskID != "" && params["task_id"] == "" {
		params["task_id"] = rec.TaskID
	}
	if rec.TransitionSeq > 0 && params["transition_seq"] == "" {
		params["transition_seq"] = strconv.FormatInt(rec.TransitionSeq, 10)
	}
	return ActionPayload{Action: rec.Action, Params: params}, true
}

func encodeCompactNav(p ActionPayload) (string, bool) {
	switch p.Action {
	case "task_list":
		page := strings.TrimSpace(p.Params["menu_page"])
		if page == "" {
			page = "0"
		}
		if _, err := strconv.Atoi(page); err != nil {
			return "", false
		}
		return compactNavPrefix + "l|" + page, true
	case "task_open":
		taskID := strings.TrimSpace(p.Params["task_id"])
		page := strings.TrimSpace(p.Params["menu_page"])
		if page == "" {
			page = "0"
		}
		if taskID == "" || strings.Contains(taskID, "|") {
			return "", false
		}
		encoded := compactNavPrefix + "o|" + taskID + "|" + page
		if len(encoded) <= 64 {
			return encoded, true
		}
	}
	return "", false
}

func decodeCompactNav(raw string) (ActionPayload, bool) {
	rest := strings.TrimPrefix(raw, compactNavPrefix)
	parts := strings.Split(rest, "|")
	switch {
	case len(parts) == 2 && parts[0] == "l":
		return ActionPayload{
			Action: "task_list",
			Params: map[string]string{"menu_page": parts[1]},
		}, true
	case len(parts) == 3 && parts[0] == "o" && parts[1] != "":
		return ActionPayload{
			Action: "task_open",
			Params: map[string]string{"task_id": parts[1], "menu_page": parts[2]},
		}, true
	default:
		return ActionPayload{}, false
	}
}
