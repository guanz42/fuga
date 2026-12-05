package engine

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// TestParseResult summarizes whether a verification command log proves positive (>0) test execution.
type TestParseResult struct {
	ExecutedConfirmed bool
	ExecutedCount     *int
	RuleUsed          string
	Detail            string
}

var (
	ansiEscapeRe     = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	goTestVerboseRe  = regexp.MustCompile(`(?m)^\s*--- PASS:\s+\S+`)
	goTestPkgOKRe    = regexp.MustCompile(`(?m)^ok\s+\S+\s+(.+)$`)
	pytestPassedRe   = regexp.MustCompile(`(?i)\b(\d+)\s+passed\b`)
	pytestNoTestsRe  = regexp.MustCompile(`(?i)(no tests ran|collected 0 items)`)
	jestTestsLineRe  = regexp.MustCompile(`(?m)^\s*Tests:\s+(.+)$`)
	jestPassedNumRe  = regexp.MustCompile(`(?i)\b(\d+)\s+passed\b`)
)

// ParseTestEvidence parses the output of a single engineering verification run to confirm
// that non-zero tests actually executed and passed (AC-11, Q-003, TECH_DESIGN §5.4).
//
// Resolution order:
//  1. Custom test_evidence_regex (when configured): regex match => Confirmed=true, Count=nil.
//  2. Built-in go test -json event stream: counts named tests with Action=="pass".
//  3. Built-in go test -v output: counts "--- PASS:" lines.
//  4. Built-in plain go test output (per Q-003): accepts "ok <pkg> ..." lines excluding
//     "[no test files]", "[no tests to run]", and "testing: warning: no tests to run"
//     => Confirmed=true, Count=nil.
//  5. Built-in pytest summary: sums "<N> passed" counts (>0).
//  6. Built-in Jest / Vitest summary: sums "Tests: ... <N> passed" counts (>0).
//  7. Unrecognized output => Confirmed=false (fail-closed).
func ParseTestEvidence(logText, customRegex string) (TestParseResult, error) {
	clean := stripANSI(strings.ReplaceAll(logText, "\r\n", "\n"))

	if strings.TrimSpace(customRegex) != "" {
		re, err := regexp.Compile(customRegex)
		if err != nil {
			return TestParseResult{}, fmt.Errorf("compile test_evidence_regex: %w", err)
		}
		rule := "regex:" + customRegex
		if re.MatchString(clean) {
			return TestParseResult{
				ExecutedConfirmed: true,
				ExecutedCount:     nil,
				RuleUsed:          rule,
				Detail:            "matched custom test_evidence_regex",
			}, nil
		}
		return TestParseResult{
			ExecutedConfirmed: false,
			ExecutedCount:     nil,
			RuleUsed:          rule,
			Detail:            "custom test_evidence_regex did not match output",
		}, nil
	}

	if res, matched := parseGoTestJSON(clean); matched {
		return res, nil
	}
	if res, matched := parseGoTestText(clean); matched {
		return res, nil
	}
	if res, matched := parsePytest(clean); matched {
		return res, nil
	}
	if res, matched := parseJestVitest(clean); matched {
		return res, nil
	}

	return TestParseResult{
		ExecutedConfirmed: false,
		ExecutedCount:     nil,
		RuleUsed:          "builtin:unrecognized",
		Detail:            "could not confirm non-zero test execution from output; configure test_evidence_regex or use go test/pytest/jest/vitest",
	}, nil
}

type goTestEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
}

func parseGoTestJSON(text string) (TestParseResult, bool) {
	lines := strings.Split(text, "\n")
	jsonEvents := 0
	passed := 0
	failed := 0
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if len(line) < 2 || line[0] != '{' || line[len(line)-1] != '}' {
			continue
		}
		var ev goTestEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil || ev.Action == "" {
			continue
		}
		jsonEvents++
		if ev.Test != "" {
			switch ev.Action {
			case "pass":
				passed++
			case "fail":
				failed++
			}
		}
	}
	if jsonEvents == 0 {
		return TestParseResult{}, false
	}
	c := passed
	confirmed := passed > 0 && failed == 0
	detail := fmt.Sprintf("go test -json: %d passed, %d failed", passed, failed)
	return TestParseResult{
		ExecutedConfirmed: confirmed,
		ExecutedCount:     &c,
		RuleUsed:          "builtin:go-test-json",
		Detail:            detail,
	}, true
}

func parseGoTestText(text string) (TestParseResult, bool) {
	// 1. Verbose output ("--- PASS: TestFoo").
	verboseMatches := goTestVerboseRe.FindAllString(text, -1)
	if len(verboseMatches) > 0 {
		c := len(verboseMatches)
		return TestParseResult{
			ExecutedConfirmed: true,
			ExecutedCount:     &c,
			RuleUsed:          "builtin:go-test-verbose",
			Detail:            fmt.Sprintf("go test -v: %d passing tests", c),
		}, true
	}

	// Explicit all-skipped or zero-match verbose/non-verbose warnings without any passing packages.
	hasNoTestsWarning := strings.Contains(text, "testing: warning: no tests to run")
	hasSkipLine := strings.Contains(text, "--- SKIP:")

	// 2. Non-verbose package summary lines ("ok  pkg  0.123s" or "(cached)").
	pkgMatches := goTestPkgOKRe.FindAllStringSubmatch(text, -1)
	validPkgs := 0
	for _, m := range pkgMatches {
		tail := m[1]
		if strings.Contains(tail, "[no tests to run]") || strings.Contains(tail, "[no test files]") {
			continue
		}
		validPkgs++
	}
	if validPkgs > 0 && !hasNoTestsWarning && !hasSkipLine {
		return TestParseResult{
			ExecutedConfirmed: true,
			ExecutedCount:     nil, // Per Q-003: package-level confirmation does not invent exact test count.
			RuleUsed:          "builtin:go-test-pkg",
			Detail:            fmt.Sprintf("go test: %d package(s) passed", validPkgs),
		}, true
	}

	// Recognized go test output but zero executed tests (e.g. only [no test files] / [no tests to run] / all skipped).
	if len(pkgMatches) > 0 || hasNoTestsWarning || hasSkipLine || strings.Contains(text, "[no test files]") || strings.Contains(text, "[no tests to run]") {
		zero := 0
		return TestParseResult{
			ExecutedConfirmed: false,
			ExecutedCount:     &zero,
			RuleUsed:          "builtin:go-test",
			Detail:            "go test reported zero passing tests (no test files, no tests to run, or all skipped)",
		}, true
	}
	return TestParseResult{}, false
}

func parsePytest(text string) (TestParseResult, bool) {
	lines := strings.Split(text, "\n")
	totalPassed := 0
	sawPytest := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if pytestNoTestsRe.MatchString(trimmed) {
			sawPytest = true
		}
		// Pytest summary lines typically look like "=== 3 passed in 0.12s ===" or "3 passed, 1 skipped in 0.12s".
		if strings.Contains(strings.ToLower(trimmed), " in ") && (strings.Contains(trimmed, "=") || strings.Contains(strings.ToLower(trimmed), "passed") || strings.Contains(strings.ToLower(trimmed), "skipped") || strings.Contains(strings.ToLower(trimmed), "deselected")) {
			if m := pytestPassedRe.FindStringSubmatch(trimmed); len(m) == 2 {
				sawPytest = true
				if n, err := strconv.Atoi(m[1]); err == nil {
					totalPassed += n
				}
			} else if strings.Contains(strings.ToLower(trimmed), "skipped") || strings.Contains(strings.ToLower(trimmed), "deselected") {
				sawPytest = true
			}
		}
	}
	if !sawPytest {
		return TestParseResult{}, false
	}
	c := totalPassed
	return TestParseResult{
		ExecutedConfirmed: totalPassed > 0,
		ExecutedCount:     &c,
		RuleUsed:          "builtin:pytest",
		Detail:            fmt.Sprintf("pytest: %d passed", totalPassed),
	}, true
}

func parseJestVitest(text string) (TestParseResult, bool) {
	matches := jestTestsLineRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		if strings.Contains(text, "No tests found") || strings.Contains(text, "No test files found") {
			zero := 0
			return TestParseResult{
				ExecutedConfirmed: false,
				ExecutedCount:     &zero,
				RuleUsed:          "builtin:jest-vitest",
				Detail:            "jest/vitest: no tests found",
			}, true
		}
		return TestParseResult{}, false
	}
	totalPassed := 0
	for _, m := range matches {
		if pm := jestPassedNumRe.FindStringSubmatch(m[1]); len(pm) == 2 {
			if n, err := strconv.Atoi(pm[1]); err == nil {
				totalPassed += n
			}
		}
	}
	c := totalPassed
	return TestParseResult{
		ExecutedConfirmed: totalPassed > 0,
		ExecutedCount:     &c,
		RuleUsed:          "builtin:jest-vitest",
		Detail:            fmt.Sprintf("jest/vitest: %d passed", totalPassed),
	}, true
}

func stripANSI(s string) string {
	return ansiEscapeRe.ReplaceAllString(s, "")
}
