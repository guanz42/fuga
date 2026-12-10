package serve

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsLoopbackAddr(t *testing.T) {
	cases := []struct {
		addr    string
		want    bool
		wantErr bool
	}{
		{"127.0.0.1:7788", true, false},
		{"localhost:7788", true, false},
		{"LOCALHOST:7788", true, false},
		{"[::1]:7788", true, false},
		{"0.0.0.0:7788", false, false},
		{"[::]:7788", false, false},
		{":7788", false, false},
		{"192.168.1.10:7788", false, false},
		{"100.64.0.1:7788", false, false},
		{"not-an-addr", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.addr, func(t *testing.T) {
			got, err := IsLoopbackAddr(tc.addr)
			if (err != nil) != tc.wantErr {
				t.Fatalf("IsLoopbackAddr(%q) err=%v wantErr=%v", tc.addr, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("IsLoopbackAddr(%q) = %v, want %v", tc.addr, got, tc.want)
			}
		})
	}
}

func TestLoadServeToken(t *testing.T) {
	t.Run("env var overrides file", func(t *testing.T) {
		t.Setenv("FUGA_SERVE_TOKEN", "0123456789abcdef-env")
		tok, err := LoadServeToken(filepath.Join(t.TempDir(), "missing.token"))
		if err != nil {
			t.Fatalf("LoadServeToken: %v", err)
		}
		if tok != "0123456789abcdef-env" {
			t.Errorf("tok = %q", tok)
		}
	})

	t.Run("env var too short rejected", func(t *testing.T) {
		t.Setenv("FUGA_SERVE_TOKEN", "short")
		if _, err := LoadServeToken(""); err == nil {
			t.Fatalf("expected error for short FUGA_SERVE_TOKEN")
		}
	})

	t.Run("0600 file succeeds", func(t *testing.T) {
		t.Setenv("FUGA_SERVE_TOKEN", "")
		p := filepath.Join(t.TempDir(), "serve.token")
		if err := os.WriteFile(p, []byte("super-secret-token-12345\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		tok, err := LoadServeToken(p)
		if err != nil {
			t.Fatalf("LoadServeToken: %v", err)
		}
		if tok != "super-secret-token-12345" {
			t.Errorf("tok = %q", tok)
		}
	})

	t.Run("unsafe 0644 permissions rejected", func(t *testing.T) {
		t.Setenv("FUGA_SERVE_TOKEN", "")
		p := filepath.Join(t.TempDir(), "serve.token")
		if err := os.WriteFile(p, []byte("super-secret-token-12345\n"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		if _, err := LoadServeToken(p); err == nil || !strings.Contains(err.Error(), "0600") {
			t.Fatalf("expected 0600 permission error, got %v", err)
		}
	})

	t.Run("symlink rejected", func(t *testing.T) {
		t.Setenv("FUGA_SERVE_TOKEN", "")
		dir := t.TempDir()
		realFile := filepath.Join(dir, "real.token")
		if err := os.WriteFile(realFile, []byte("super-secret-token-12345\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		link := filepath.Join(dir, "link.token")
		if err := os.Symlink(realFile, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := LoadServeToken(link); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error, got %v", err)
		}
	})

	t.Run("too short file rejected", func(t *testing.T) {
		t.Setenv("FUGA_SERVE_TOKEN", "")
		p := filepath.Join(t.TempDir(), "serve.token")
		if err := os.WriteFile(p, []byte("tiny\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		if _, err := LoadServeToken(p); err == nil {
			t.Fatalf("expected error for short token file")
		}
	})

	t.Run("missing file rejected", func(t *testing.T) {
		t.Setenv("FUGA_SERVE_TOKEN", "")
		if _, err := LoadServeToken(filepath.Join(t.TempDir(), "absent.token")); err == nil {
			t.Fatalf("expected error for missing token file")
		}
	})
}

func TestAuthPolicyLoopbackWriteDefenses(t *testing.T) {
	policy, err := NewAuthPolicy(true, "")
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := policy.Wrap(okHandler)

	// GET without token on loopback succeeds.
	req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Host = "127.0.0.1:7788"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("loopback GET status = %d, want 200", rec.Code)
	}

	// Non-loopback Host header on write rejected (DNS rebinding defense -> 403).
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/t1/export", nil)
	req.Host = "evil.example.com"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("non-loopback Host write status = %d, want 403", rec.Code)
	}

	// Cross-origin Origin header rejected (403).
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/t1/export", nil)
	req.Host = "127.0.0.1:7788"
	req.Header.Set("Origin", "http://evil.example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin Origin write status = %d, want 403", rec.Code)
	}

	// Cross-site Sec-Fetch-Site rejected (403).
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/t1/export", nil)
	req.Host = "127.0.0.1:7788"
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-site Sec-Fetch-Site status = %d, want 403", rec.Code)
	}

	// Browser form POST with cookie but missing CSRF token rejected (403).
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/t1/export", strings.NewReader("force=true"))
	req.Host = "127.0.0.1:7788"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://127.0.0.1:7788")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: policy.CSRFToken})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("missing CSRF token on form POST status = %d, want 403", rec.Code)
	}

	// Same-origin browser request with valid X-Fuga-CSRF header succeeds (200).
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/t1/export", nil)
	req.Host = "127.0.0.1:7788"
	req.Header.Set("Origin", "http://127.0.0.1:7788")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set(csrfHeaderName, policy.CSRFToken)
	req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: policy.CSRFToken})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("valid CSRF header POST status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	// Same-origin form POST with hidden csrf_token field succeeds (200).
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/t1/export", strings.NewReader("csrf_token="+policy.CSRFToken))
	req.Host = "127.0.0.1:7788"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://127.0.0.1:7788")
	req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: policy.CSRFToken})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("valid CSRF form field POST status = %d, want 200", rec.Code)
	}
}

func TestAuthPolicyNonLoopbackBearerAndCookie(t *testing.T) {
	const secret = "0123456789abcdef-secret"
	policy, err := NewAuthPolicy(false, secret)
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}
	h := policy.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Missing token -> 401.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tasks", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", rec.Code)
	}

	// Wrong token -> 401.
	req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer wrong-token-value-12345")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", rec.Code)
	}

	// Valid Bearer token -> 200 (both GET and POST).
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/t1/export", nil)
	req.Host = "box.tailnet.ts.net"
	req.Header.Set("Authorization", "Bearer "+secret)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid Bearer POST status = %d, want 200", rec.Code)
	}

	// Valid session cookie on GET (SSE) -> 200.
	req = httptest.NewRequest(http.MethodGet, "/api/tasks/t1/events?stream=1", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: secret})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid session cookie GET status = %d, want 200", rec.Code)
	}

	// Valid session cookie on POST without CSRF -> 403.
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/t1/export", nil)
	req.Host = "box.tailnet.ts.net"
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: secret})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cookie-authenticated POST without CSRF status = %d, want 403", rec.Code)
	}
}

func TestSafeNextPath(t *testing.T) {
	cases := map[string]string{
		"":                         "/",
		"/":                        "/",
		"/tasks/task-1":            "/tasks/task-1",
		"/tasks/task-1?tab=events": "/tasks/task-1?tab=events",
		"https://evil.example.com": "/",
		"//evil.example.com/phish": "/",
		"/\\evil.example.com":      "/",
		"relative/path":            "/",
		"/ok\r\nSet-Cookie: bad":   "/",
	}
	for in, want := range cases {
		if got := safeNextPath(in); got != want {
			t.Errorf("safeNextPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNonLoopbackBrowserLoginAndLogoutFlow(t *testing.T) {
	const secret = "0123456789abcdef-mobile"
	srv, runsRoot := newTestServer(t)
	writeTask(t, runsRoot, mkState("task-mob", "2026-12-06T18:00:00Z"))
	policy, err := NewAuthPolicy(false, secret)
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}
	srv.SetAuthPolicy(policy)
	h := srv.Handler()

	// 1. Unauthenticated browser HTML navigation to /tasks/task-mob redirects 303 to /login?next=...
	req := httptest.NewRequest(http.MethodGet, "/tasks/task-mob", nil)
	req.Host = "box.tailnet.ts.net"
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("unauthenticated HTML GET status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/login?next=%2Ftasks%2Ftask-mob" {
		t.Fatalf("redirect Location = %q", loc)
	}

	// 2. Unauthenticated API call still returns 401 (never redirects).
	req = httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Host = "box.tailnet.ts.net"
	req.Header.Set("Accept", "text/html,application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated API GET status = %d, want 401", rec.Code)
	}

	// 3. GET /login renders token form and sets CSRF cookie.
	req = httptest.NewRequest(http.MethodGet, "/login?next=%2Ftasks%2Ftask-mob", nil)
	req.Host = "box.tailnet.ts.net"
	req.Header.Set("X-Forwarded-Proto", "https")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "登录 Fuga 控制台") {
		t.Fatalf("GET /login status=%d body=%q", rec.Code, rec.Body.String())
	}
	var csrfCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == csrfCookieName {
			csrfCookie = c
		}
	}
	if csrfCookie == nil || !csrfCookie.HttpOnly || !csrfCookie.Secure {
		t.Fatalf("expected HttpOnly+Secure CSRF cookie on HTTPS /login, got %+v", csrfCookie)
	}

	// 4. POST /login without CSRF rejected 403.
	req = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("token="+secret+"&next=/tasks/task-mob"))
	req.Host = "box.tailnet.ts.net"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://box.tailnet.ts.net")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST /login without CSRF status = %d, want 403", rec.Code)
	}

	// 5. POST /login with wrong token -> 401 and no session cookie.
	req = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("csrf_token="+policy.CSRFToken+"&token=wrong-token-123456&next=/tasks/task-mob"))
	req.Host = "box.tailnet.ts.net"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://box.tailnet.ts.net")
	req.AddCookie(csrfCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "令牌无效") {
		t.Fatalf("POST /login wrong token status = %d, body=%s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			t.Fatalf("wrong token must not set session cookie")
		}
	}

	// 6. POST /login with valid token and external next -> sets HttpOnly+Secure session cookie and clamps open redirect to "/".
	req = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("csrf_token="+policy.CSRFToken+"&token="+secret+"&next=https://evil.com"))
	req.Host = "box.tailnet.ts.net"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://box.tailnet.ts.net")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.AddCookie(csrfCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /login valid token status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Fatalf("open redirect was not clamped: Location=%q", loc)
	}
	var sessCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || !sessCookie.HttpOnly || !sessCookie.Secure || sessCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected HttpOnly+Secure+SameSiteStrict session cookie, got %+v", sessCookie)
	}

	// 7. Using session cookie unlocks /tasks/task-mob (with 退出登录 button) and /api/tasks.
	req = httptest.NewRequest(http.MethodGet, "/tasks/task-mob", nil)
	req.Host = "box.tailnet.ts.net"
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "退出登录") {
		t.Fatalf("authenticated detail page status=%d missing 退出登录", rec.Code)
	}

	// 8. POST /logout with CSRF clears session cookie and redirects to /login.
	req = httptest.NewRequest(http.MethodPost, "/logout", strings.NewReader("csrf_token="+policy.CSRFToken))
	req.Host = "box.tailnet.ts.net"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://box.tailnet.ts.net")
	req.AddCookie(sessCookie)
	req.AddCookie(csrfCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("POST /logout status=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("POST /logout did not expire session cookie")
	}
}
