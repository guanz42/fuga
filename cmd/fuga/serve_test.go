package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupServeCLIEnv(t *testing.T) (homeDir, runsRoot string) {
	t.Helper()
	base := t.TempDir()
	homeDir = filepath.Join(base, "home")
	sysTmp := filepath.Join(base, "systmp")
	runsRoot = filepath.Join(base, "runs")
	for _, d := range []string{homeDir, sysTmp, runsRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("TMPDIR", sysTmp)
	t.Setenv("FUGA_SERVE_TOKEN", "")
	return homeDir, runsRoot
}

func TestServeCLIStartupGates(t *testing.T) {
	t.Run("non-loopback without token exits 2", func(t *testing.T) {
		_, runsRoot := setupServeCLIEnv(t)
		var out, errBuf bytes.Buffer
		code := runServe(context.Background(), []string{"--listen", "0.0.0.0:7788", "--runs-root", runsRoot, "--no-im"}, &out, &errBuf)
		if code != exitUsageOrBl {
			t.Fatalf("code = %d, want 2 (stderr=%s)", code, errBuf.String())
		}
	})

	t.Run("non-loopback with 0644 token file exits 2", func(t *testing.T) {
		homeDir, runsRoot := setupServeCLIEnv(t)
		tokFile := filepath.Join(homeDir, "bad.token")
		if err := os.WriteFile(tokFile, []byte("0123456789abcdef-long\n"), 0o644); err != nil {
			t.Fatalf("write token: %v", err)
		}
		var out, errBuf bytes.Buffer
		code := runServe(context.Background(), []string{"--listen", "0.0.0.0:7788", "--runs-root", runsRoot, "--token-file", tokFile, "--no-im"}, &out, &errBuf)
		if code != exitUsageOrBl {
			t.Fatalf("code = %d, want 2 (stderr=%s)", code, errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "0600") {
			t.Errorf("stderr should mention 0600: %s", errBuf.String())
		}
	})

	t.Run("plaintext --token flag is not supported", func(t *testing.T) {
		_, runsRoot := setupServeCLIEnv(t)
		var out, errBuf bytes.Buffer
		code := runServe(context.Background(), []string{"--token", "secret", "--runs-root", runsRoot}, &out, &errBuf)
		if code != exitUsageOrBl {
			t.Fatalf("code = %d, want 2", code)
		}
	})

	t.Run("unsafe runs-root /tmp exits 2", func(t *testing.T) {
		setupServeCLIEnv(t)
		var out, errBuf bytes.Buffer
		code := runServe(context.Background(), []string{"--runs-root", "/tmp/fuga-unsafe", "--no-im"}, &out, &errBuf)
		if code != exitUsageOrBl {
			t.Fatalf("code = %d, want 2 (stderr=%s)", code, errBuf.String())
		}
	})

	t.Run("feishu channel enabled without credentials fails closed with exit 2", func(t *testing.T) {
		homeDir, runsRoot := setupServeCLIEnv(t)
		fugaDir := filepath.Join(homeDir, ".fuga")
		if err := os.MkdirAll(fugaDir, 0o755); err != nil {
			t.Fatalf("mkdir .fuga: %v", err)
		}
		if err := os.WriteFile(filepath.Join(fugaDir, "config.json"),
			[]byte(`{"remote":{"channels":[{"id":"fs","type":"feishu","enabled":true,"feishu":{}}]}}`), 0o644); err != nil {
			t.Fatalf("write global config: %v", err)
		}
		var out, errBuf bytes.Buffer
		code := runServe(context.Background(), []string{"--runs-root", runsRoot}, &out, &errBuf)
		if code != exitUsageOrBl {
			t.Fatalf("code = %d, want 2 (stderr=%s)", code, errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "app_id") {
			t.Errorf("stderr should mention app_id: %s", errBuf.String())
		}
	})

	t.Run("planned channel enabled fails closed with clear message", func(t *testing.T) {
		homeDir, runsRoot := setupServeCLIEnv(t)
		fugaDir := filepath.Join(homeDir, ".fuga")
		if err := os.MkdirAll(fugaDir, 0o755); err != nil {
			t.Fatalf("mkdir .fuga: %v", err)
		}
		if err := os.WriteFile(filepath.Join(fugaDir, "config.json"),
			[]byte(`{"remote":{"channels":[{"id":"tg","type":"telegram","enabled":true}]}}`), 0o644); err != nil {
			t.Fatalf("write global config: %v", err)
		}
		var out, errBuf bytes.Buffer
		code := runServe(context.Background(), []string{"--runs-root", runsRoot}, &out, &errBuf)
		if code != exitUsageOrBl {
			t.Fatalf("code = %d, want 2 (stderr=%s)", code, errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "--no-im") {
			t.Errorf("stderr should mention --no-im: %s", errBuf.String())
		}
	})

	t.Run("loopback starts and shuts down cleanly on ctx cancel", func(t *testing.T) {
		_, runsRoot := setupServeCLIEnv(t)
		ctx, cancel := context.WithCancel(context.Background())
		var out, errBuf bytes.Buffer
		done := make(chan int, 1)
		go func() {
			done <- runServe(ctx, []string{"--listen", "127.0.0.1:0", "--runs-root", runsRoot, "--no-im"}, &out, &errBuf)
		}()
		// Give server a brief moment to bind, then trigger graceful shutdown.
		time.Sleep(150 * time.Millisecond)
		cancel()
		select {
		case code := <-done:
			if code != exitOK {
				t.Fatalf("code = %d, want 0 (stdout=%s stderr=%s)", code, out.String(), errBuf.String())
			}
			if !strings.Contains(out.String(), "Fuga 控制台已启动 http://127.0.0.1:") {
				t.Errorf("unexpected stdout: %q", out.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("runServe did not shut down cleanly after cancel")
		}
	})

	t.Run("non-loopback with --init-token creates 0600 token file and starts cleanly", func(t *testing.T) {
		homeDir, runsRoot := setupServeCLIEnv(t)
		tokFile := filepath.Join(homeDir, ".fuga", "serve.token")
		ctx, cancel := context.WithCancel(context.Background())
		var out, errBuf bytes.Buffer
		done := make(chan int, 1)
		go func() {
			done <- runServe(ctx, []string{"--listen", "0.0.0.0:0", "--runs-root", runsRoot, "--token-file", tokFile, "--init-token", "--no-im"}, &out, &errBuf)
		}()
		time.Sleep(150 * time.Millisecond)
		cancel()
		select {
		case code := <-done:
			if code != exitOK {
				t.Fatalf("code = %d, want 0 (stdout=%s stderr=%s)", code, out.String(), errBuf.String())
			}
			info, err := os.Stat(tokFile)
			if err != nil {
				t.Fatalf("expected token file created: %v", err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Fatalf("token file perm = %o, want 0600", perm)
			}
			if !strings.Contains(out.String(), "一次性配对码") {
				t.Errorf("expected startup PIN banner on non-loopback: %s", out.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("runServe --init-token did not shut down cleanly")
		}
	})
}
