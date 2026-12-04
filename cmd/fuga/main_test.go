package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRunCLIHelpAndVersion(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"--help"}, &out, &errBuf); code != 0 {
		t.Fatalf("--help exit code = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "fuga <command>") {
		t.Errorf("unexpected --help output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"version"}, &out, &errBuf); code != 0 {
		t.Fatalf("version exit code = %d, want 0", code)
	}
	if !strings.Contains(out.String(), version) {
		t.Errorf("unexpected version output: %q", out.String())
	}
}

func TestRunCLIUsageErrors(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runCLI(nil, &out, &errBuf); code != 2 {
		t.Fatalf("empty args exit code = %d, want 2", code)
	}
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"bogus"}, &out, &errBuf); code != 2 {
		t.Fatalf("unknown command exit code = %d, want 2", code)
	}
	if !strings.Contains(errBuf.String(), `unknown command "bogus"`) {
		t.Errorf("unexpected stderr: %q", errBuf.String())
	}
}
