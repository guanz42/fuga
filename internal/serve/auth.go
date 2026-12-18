package serve

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// MinServeTokenBytes is the minimum byte length enforced for non-loopback serve tokens (Q-008).
const MinServeTokenBytes = 16

const (
	csrfCookieName    = "fuga_csrf"
	csrfHeaderName    = "X-Fuga-CSRF"
	csrfFormField     = "csrf_token"
	sessionCookieName = "fuga_serve_token"
)

// IsLoopbackAddr reports whether listenAddr binds strictly to a loopback host (127.0.0.1, ::1, or
// localhost). Wildcard addresses (0.0.0.0, ::, "") and LAN IPs return false.
func IsLoopbackAddr(listenAddr string) (bool, error) {
	host, _, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil {
		return false, fmt.Errorf("invalid listen address %q: %w", listenAddr, err)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false, nil
	}
	if strings.EqualFold(host, "localhost") {
		return true, nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false, nil
	}
	return ip.IsLoopback(), nil
}

// isLoopbackHostHeader checks an HTTP Host header (with or without port) against loopback hosts
// to defend loopback endpoints against DNS rebinding attacks.
func isLoopbackHostHeader(rawHost string) bool {
	h := strings.TrimSpace(rawHost)
	if h == "" {
		return false
	}
	host := h
	if parsedHost, _, err := net.SplitHostPort(h); err == nil {
		host = parsedHost
	} else if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// DefaultTokenFilePath returns ~/.fuga/serve.token.
func DefaultTokenFilePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home: %w", err)
	}
	return filepath.Join(home, ".fuga", "serve.token"), nil
}

// LoadServeToken loads and validates the bearer token required for non-loopback listening.
// Priority: FUGA_SERVE_TOKEN env var > tokenFile (default ~/.fuga/serve.token).
// When reading from tokenFile, the file must not be a symlink and must have exact mode 0600.
func LoadServeToken(tokenFile string) (string, error) {
	if envTok := strings.TrimSpace(os.Getenv("FUGA_SERVE_TOKEN")); envTok != "" {
		if len(envTok) < MinServeTokenBytes {
			return "", fmt.Errorf("FUGA_SERVE_TOKEN must be at least %d bytes", MinServeTokenBytes)
		}
		return envTok, nil
	}
	path := strings.TrimSpace(tokenFile)
	if path == "" {
		var err error
		path, err = DefaultTokenFilePath()
		if err != nil {
			return "", err
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("non-loopback listen requires FUGA_SERVE_TOKEN or a 0600 token file at %s (pass --init-token to generate one)", path)
		}
		return "", fmt.Errorf("stat token file %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("token file %s must not be a symlink", path)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("token file %s must be a regular file", path)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		return "", fmt.Errorf("token file %s has unsafe permissions %04o (must be 0600)", path, perm)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read token file %s: %w", path, err)
	}
	tok := strings.TrimSpace(string(data))
	if len(tok) < MinServeTokenBytes {
		return "", fmt.Errorf("token file %s must contain a non-empty token of at least %d bytes", path, MinServeTokenBytes)
	}
	return tok, nil
}

// EnsureServeToken creates a 0600 random token file when missing, then validates via LoadServeToken.
func EnsureServeToken(tokenFile string) (token, resolvedPath string, created bool, err error) {
	if envTok := strings.TrimSpace(os.Getenv("FUGA_SERVE_TOKEN")); envTok != "" {
		tok, lerr := LoadServeToken(tokenFile)
		return tok, "", false, lerr
	}
	path := strings.TrimSpace(tokenFile)
	if path == "" {
		path, err = DefaultTokenFilePath()
		if err != nil {
			return "", "", false, err
		}
	}
	if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
		if mkErr := os.MkdirAll(filepath.Dir(path), 0o700); mkErr != nil {
			return "", path, false, fmt.Errorf("create token directory: %w", mkErr)
		}
		var raw [32]byte
		if _, rerr := rand.Read(raw[:]); rerr != nil {
			return "", path, false, fmt.Errorf("generate token: %w", rerr)
		}
		f, oerr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if oerr != nil {
			return "", path, false, fmt.Errorf("create token file %s: %w", path, oerr)
		}
		_, werr := f.WriteString(hex.EncodeToString(raw[:]) + "\n")
		cerr := f.Close()
		if werr != nil {
			_ = os.Remove(path)
			return "", path, false, werr
		}
		if cerr != nil {
			_ = os.Remove(path)
			return "", path, false, cerr
		}
		created = true
	}
	tok, err := LoadServeToken(path)
	return tok, path, created, err
}

// AuthPolicy enforces loopback Host/Origin/CSRF defenses and non-loopback Bearer/cookie token
// authentication per docs/TECH_DESIGN.md §9 and R-AC-01.
type AuthPolicy struct {
	Loopback  bool
	Token     string // required when !Loopback
	CSRFToken string // per-process random token for browser form/fetch CSRF protection
}

// NewAuthPolicy builds an AuthPolicy with a freshly generated random CSRF token.
func NewAuthPolicy(loopback bool, token string) (*AuthPolicy, error) {
	if !loopback && len(token) < MinServeTokenBytes {
		return nil, fmt.Errorf("non-loopback auth policy requires a token of at least %d bytes", MinServeTokenBytes)
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, fmt.Errorf("generate csrf token: %w", err)
	}
	return &AuthPolicy{
		Loopback:  loopback,
		Token:     token,
		CSRFToken: hex.EncodeToString(raw[:]),
	}, nil
}

func isPublicStaticAsset(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch r.URL.Path {
	case "/static/app.css", "/static/icon.svg", "/manifest.webmanifest":
		return true
	default:
		return false
	}
}

// Wrap returns an http.Handler enforcing authentication and write CSRF/Host/Origin checks.
func (a *AuthPolicy) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		usedCookieAuth := false
		if !a.Loopback && r.URL.Path != "/login" && r.URL.Path != "/auth/handoff" && !isPublicStaticAsset(r) {
			ok, viaCookie := a.checkToken(r)
			if !ok {
				if shouldRedirectToLogin(r) {
					nextURL := safeNextPath(r.URL.RequestURI())
					target := "/login"
					if nextURL != "/" {
						target = "/login?next=" + url.QueryEscape(nextURL)
					}
					http.Redirect(w, r, target, http.StatusSeeOther)
					return
				}
				w.Header().Set("WWW-Authenticate", `Bearer realm="fuga"`)
				writeAuthError(w, r, http.StatusUnauthorized, "unauthorized")
				return
			}
			usedCookieAuth = viaCookie
		}

		if isWriteMethod(r.Method) {
			if err := a.checkWriteSafety(r, usedCookieAuth); err != nil {
				writeAuthError(w, r, http.StatusForbidden, err.Error())
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

// shouldRedirectToLogin returns true for interactive browser HTML page navigations (e.g. tapping
// a Feishu card link on mobile) while keeping API/CLI callers on 401 Unauthorized.
func shouldRedirectToLogin(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/static/") {
		return false
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// safeNextPath ensures post-login redirects only target local paths and cannot open-redirect.
func safeNextPath(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return "/"
	}
	if strings.ContainsAny(p, "\\\r\n") {
		return "/"
	}
	return p
}

func isSecureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

// checkToken verifies Authorization: Bearer <token> or the same-origin session cookie in constant time.
func (a *AuthPolicy) checkToken(r *http.Request) (ok bool, viaCookie bool) {
	if authz := r.Header.Get("Authorization"); authz != "" {
		if strings.HasPrefix(authz, "Bearer ") {
			cand := strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
			if subtleEqual(cand, a.Token) {
				return true, false
			}
		}
		// Explicit Authorization header failed: do not silently fall back to cookie.
		return false, false
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && subtleEqual(c.Value, a.Token) {
		return true, true
	}
	return false, false
}

// checkWriteSafety validates Host, Sec-Fetch-Site, Origin, and CSRF token on state-changing HTTP calls.
func (a *AuthPolicy) checkWriteSafety(r *http.Request, usedCookieAuth bool) error {
	if a.Loopback && !isLoopbackHostHeader(r.Host) {
		return fmt.Errorf("forbidden: non-loopback Host header %q on loopback write endpoint", r.Host)
	}
	if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" {
		if sfs != "same-origin" && sfs != "none" {
			return fmt.Errorf("forbidden: cross-site Sec-Fetch-Site %q", sfs)
		}
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if !originMatchesHost(origin, r.Host) {
			return fmt.Errorf("forbidden: cross-origin request from %q", origin)
		}
	}
	// Enforce the startup CSRF token whenever a browser session cookie is present (loopback UI or
	// non-loopback cookie auth) or the request is a browser form submission.
	_, hasCSRFCookie := r.Cookie(csrfCookieName)
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	isForm := strings.HasPrefix(ct, "application/x-www-form-urlencoded") || strings.HasPrefix(ct, "multipart/form-data")
	if hasCSRFCookie == nil || usedCookieAuth || isForm {
		if !a.hasValidCSRFToken(r) {
			return errors.New("forbidden: missing or invalid CSRF token")
		}
	}
	return nil
}

func (a *AuthPolicy) hasValidCSRFToken(r *http.Request) bool {
	if a.CSRFToken == "" {
		return false
	}
	if hdr := strings.TrimSpace(r.Header.Get(csrfHeaderName)); hdr != "" {
		return subtleEqual(hdr, a.CSRFToken)
	}
	// Check form field if form-encoded (ParseForm preserves body for downstream handlers on form posts).
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
		if err := r.ParseForm(); err == nil {
			if v := strings.TrimSpace(r.PostFormValue(csrfFormField)); v != "" {
				return subtleEqual(v, a.CSRFToken)
			}
		}
	}
	return false
}

// setCSRFCookie attaches the HttpOnly/SameSite=Strict CSRF cookie on HTML page responses.
func (a *AuthPolicy) setCSRFCookie(w http.ResponseWriter, r *http.Request) {
	if a == nil || a.CSRFToken == "" {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    a.CSRFToken,
		Path:     "/",
		HttpOnly: true,
		Secure:   isSecureRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
}

// setSessionCookie stores the verified serve token in an HttpOnly/SameSite=Strict session cookie
// for mobile/browser access over non-loopback transports (e.g. Tailscale).
func (a *AuthPolicy) setSessionCookie(w http.ResponseWriter, r *http.Request) {
	if a == nil || a.Token == "" {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    a.Token,
		Path:     "/",
		MaxAge:   30 * 24 * 3600,
		HttpOnly: true,
		Secure:   isSecureRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
}

func (a *AuthPolicy) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isSecureRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
}

func originMatchesHost(origin, host string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return strings.EqualFold(u.Host, strings.TrimSpace(host))
}

func isWriteMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

func subtleEqual(a, b string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func writeAuthError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSONError(w, status, msg)
		return
	}
	http.Error(w, msg, status)
}
