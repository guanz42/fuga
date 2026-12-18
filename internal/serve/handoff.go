package serve

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	handoffTicketTTL  = 5 * time.Minute
	maxHandoffTickets = 4096
)

// HandoffClaims represents the verified payload of a one-time IM -> Mobile Web jump ticket.
type HandoffClaims struct {
	JTI       string `json:"jti"`
	TaskID    string `json:"task_id"`
	Tab       string `json:"tab,omitempty"`
	ChannelID string `json:"channel_id,omitempty"`
	UserID    string `json:"user_id,omitempty"`
	ExpiresAt int64  `json:"exp"`
}

// HandoffIssuer builds deep links for mobile IM cards and workbench pairing.
type HandoffIssuer interface {
	BuildTaskURL(baseURL, taskID, tab, channelID, userID string) string
	BuildRootURL(baseURL, channelID, userID string) string
}

// HandoffManager issues and single-use verifies HMAC-SHA256 signed jump tickets for Mobile Web.
type HandoffManager struct {
	enabled bool
	key     []byte
	now     func() time.Time

	mu      sync.Mutex
	pending map[string]int64 // jti -> expiresAt unix
}

// NewHandoffManager creates a HandoffManager deriving its signing key from secret.
func NewHandoffManager(secret string, enabled bool) *HandoffManager {
	if secret == "" {
		var buf [32]byte
		_, _ = rand.Read(buf[:])
		secret = hex.EncodeToString(buf[:])
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("fuga-mobile-handoff-v1"))
	return &HandoffManager{
		enabled: enabled,
		key:     mac.Sum(nil),
		now:     time.Now,
		pending: make(map[string]int64),
	}
}

// Enabled reports whether signed one-time handoff tickets are enabled.
func (m *HandoffManager) Enabled() bool {
	return m != nil && m.enabled
}

// Issue mints a single-use signed ticket valid for 5 minutes. An empty taskID targets root "/".
func (m *HandoffManager) Issue(taskID, tab, channelID, userID string) string {
	if !m.Enabled() || (taskID != "" && !safeTaskIDRe.MatchString(taskID)) {
		return ""
	}
	tab = sanitizeHandoffTab(tab)
	var jtiRaw [16]byte
	if _, err := rand.Read(jtiRaw[:]); err != nil {
		return ""
	}
	jti := hex.EncodeToString(jtiRaw[:])
	now := m.now()
	exp := now.Add(handoffTicketTTL).Unix()

	claims := HandoffClaims{
		JTI:       jti,
		TaskID:    taskID,
		Tab:       tab,
		ChannelID: strings.TrimSpace(channelID),
		UserID:    strings.TrimSpace(userID),
		ExpiresAt: exp,
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return ""
	}
	enc := base64.RawURLEncoding.EncodeToString(payload)
	sig := m.sign(enc)

	m.mu.Lock()
	m.pruneLocked(now.Unix())
	m.pending[jti] = exp
	m.mu.Unlock()

	return enc + "." + sig
}

// BuildTaskURL returns an absolute Mobile Web URL for taskID, wrapping it in a signed one-time
// /auth/handoff ticket when enabled so authorized mobile users skip manual token entry.
func (m *HandoffManager) BuildTaskURL(baseURL, taskID, tab, channelID, userID string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" || !safeTaskIDRe.MatchString(taskID) {
		return ""
	}
	tab = sanitizeHandoffTab(tab)
	if m != nil && m.enabled {
		if tok := m.Issue(taskID, tab, channelID, userID); tok != "" {
			return base + "/auth/handoff?t=" + url.QueryEscape(tok)
		}
	}
	target := base + "/tasks/" + taskID
	if tab != "" {
		target += "#" + tab
	}
	return target
}

// BuildRootURL returns an absolute Mobile Web URL for the root workbench ("/"), optionally wrapped
// in a single-use /auth/handoff ticket.
func (m *HandoffManager) BuildRootURL(baseURL, channelID, userID string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return ""
	}
	if m != nil && m.enabled {
		if tok := m.Issue("", "", channelID, userID); tok != "" {
			return base + "/auth/handoff?t=" + url.QueryEscape(tok)
		}
	}
	return base + "/"
}

// Consume verifies signature, expiry, and single-use jti, atomically burning the ticket.
func (m *HandoffManager) Consume(raw string) (HandoffClaims, bool) {
	if !m.Enabled() {
		return HandoffClaims{}, false
	}
	enc, sig, ok := strings.Cut(strings.TrimSpace(raw), ".")
	if !ok || enc == "" || sig == "" {
		return HandoffClaims{}, false
	}
	expected := m.sign(enc)
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return HandoffClaims{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return HandoffClaims{}, false
	}
	var claims HandoffClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return HandoffClaims{}, false
	}
	nowUnix := m.now().Unix()
	if claims.JTI == "" || (claims.TaskID != "" && !safeTaskIDRe.MatchString(claims.TaskID)) || claims.ExpiresAt <= nowUnix {
		return HandoffClaims{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(nowUnix)
	exp, exists := m.pending[claims.JTI]
	if !exists || exp <= nowUnix {
		return HandoffClaims{}, false
	}
	delete(m.pending, claims.JTI)
	claims.Tab = sanitizeHandoffTab(claims.Tab)
	return claims, true
}

func (m *HandoffManager) sign(enc string) string {
	mac := hmac.New(sha256.New, m.key)
	_, _ = mac.Write([]byte(enc))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (m *HandoffManager) pruneLocked(nowUnix int64) {
	for jti, exp := range m.pending {
		if exp <= nowUnix {
			delete(m.pending, jti)
		}
	}
	if len(m.pending) >= maxHandoffTickets {
		type item struct {
			jti string
			exp int64
		}
		all := make([]item, 0, len(m.pending))
		for jti, exp := range m.pending {
			all = append(all, item{jti: jti, exp: exp})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].exp < all[j].exp })
		for _, it := range all[:len(all)-maxHandoffTickets+1] {
			delete(m.pending, it.jti)
		}
	}
}

func sanitizeHandoffTab(tab string) string {
	switch strings.ToLower(strings.TrimSpace(tab)) {
	case "overview", "diff", "evidence", "stream":
		return strings.ToLower(strings.TrimSpace(tab))
	default:
		return ""
	}
}

// VerifySignature validates only the HMAC signature and task_id format (even if expired or
// already consumed) so an already-authenticated mobile browser can still land on the intended task.
func (m *HandoffManager) VerifySignature(raw string) (HandoffClaims, bool) {
	if !m.Enabled() {
		return HandoffClaims{}, false
	}
	enc, sig, ok := strings.Cut(strings.TrimSpace(raw), ".")
	if !ok || enc == "" || sig == "" {
		return HandoffClaims{}, false
	}
	if !hmac.Equal([]byte(sig), []byte(m.sign(enc))) {
		return HandoffClaims{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return HandoffClaims{}, false
	}
	var claims HandoffClaims
	if err := json.Unmarshal(payload, &claims); err != nil || (claims.TaskID != "" && !safeTaskIDRe.MatchString(claims.TaskID)) {
		return HandoffClaims{}, false
	}
	claims.Tab = sanitizeHandoffTab(claims.Tab)
	return claims, true
}

// handleAuthHandoff validates and consumes a one-time HMAC ticket, establishes the SameSite=Strict
// session + CSRF cookies, and performs a zero-delay same-origin client transition so cookies apply
// reliably when launched from an external IM WebView.
func (s *Server) handleAuthHandoff(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Robots-Tag", "noindex")

	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.handoff == nil || !s.handoff.Enabled() {
		http.NotFound(w, r)
		return
	}
	rawTicket := r.URL.Query().Get("t")
	claims, ok := s.handoff.Consume(rawTicket)
	if !ok {
		// If the ticket is authentic (valid HMAC) but expired/already used, preserve the target
		// task destination: already-authenticated devices go straight there; others go via /login?next=.
		if signed, sigOK := s.handoff.VerifySignature(rawTicket); sigOK {
			dest := "/"
			if signed.TaskID != "" {
				dest = "/tasks/" + signed.TaskID
				if signed.Tab != "" {
					dest += "#" + signed.Tab
				}
			}
			if s.auth == nil || s.auth.Loopback {
				http.Redirect(w, r, dest, http.StatusSeeOther)
				return
			}
			if authed, _ := s.auth.checkToken(r); authed {
				http.Redirect(w, r, dest, http.StatusSeeOther)
				return
			}
			http.Redirect(w, r, "/login?next="+url.QueryEscape(dest), http.StatusSeeOther)
			return
		}
		if s.auth != nil && !s.auth.Loopback {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		http.Error(w, "跳转票据无效或已过期，请从 IM 卡片重新打开。", http.StatusUnauthorized)
		return
	}
	if s.auth != nil {
		if !s.auth.Loopback {
			s.auth.setSessionCookie(w, r)
		}
		s.auth.setCSRFCookie(w, r)
	}
	target := "/"
	if claims.TaskID != "" {
		target = "/tasks/" + claims.TaskID
		if claims.Tab != "" {
			target += "#" + claims.Tab
		}
	}
	escaped := html.EscapeString(target)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="referrer" content="no-referrer"><meta http-equiv="refresh" content="0;url=%s"><title>正在打开 Fuga 任务…</title></head><body><p>正在跳转到任务详情… <a href="%s">立即打开</a></p><script>window.location.replace(%q);</script></body></html>`, escaped, escaped, target)
}
