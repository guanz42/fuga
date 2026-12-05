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
