package validator

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupTestRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"src/app.go":     "package src\n\nfunc Run() error {\n\treturn nil\n}\n",
		"src/empty.txt":  "",
		"src/no_nl.txt":  "line1\nline2",
		".git/HEAD":      "ref: refs/heads/main\n",
		"sub/README.md":  "# doc\n",
	}
	for rel, content := range files {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	return root
}

func writeReport(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}
	return p
}

func assertContainsIssue(t *testing.T, issues []string, substr string) {
	t.Helper()
	for _, iss := range issues {
		if strings.Contains(iss, substr) {
			return
		}
	}
	t.Fatalf("expected validation issue containing %q, got: %v", substr, issues)
}

func TestValidateCodeReviewValid(t *testing.T) {
	repo := setupTestRepo(t)
	sha := "abcdef1234567890abcdef1234567890abcdef12"

	reportJSON := `{
		"reviewer_model": "claude-sonnet-4",
		"checkpoint_sha": "` + sha + `",
		"summary": "Found one high-severity issue and one low note.",
		"findings": [
			{
				"id": "F-001",
				"severity": "HIGH",
				"location": {"file": "src/app.go", "line": 3},
				"claim": "Run ignores cancellation context.",
				"evidence": "Line 3 defines Run() without context.Context parameter.",
				"suggestion": "Accept ctx context.Context and honor ctx.Done().",
				"status": "OPEN"
			},
			{
				"id": "F-002",
				"severity": "LOW",
				"location": {"file": "src/no_nl.txt", "line": 2},
				"claim": "Missing trailing newline.",
				"evidence": "File has 2 lines without trailing LF.",
				"suggestion": "Add trailing LF.",
				"status": "REJECTED",
				"reason": "Cosmetic formatting outside scope."
			},
			{
				"id": "F-003",
				"severity": "CRITICAL",
				"location": {"file": "src/empty.txt", "line": 1},
				"claim": "Empty placeholder file.",
				"evidence": "src/empty.txt has 0 bytes.",
				"suggestion": "Populate or remove placeholder.",
				"status": "FIXED"
			}
		]
	}`

	report, issues, err := ValidateReviewReport(writeReport(t, reportJSON), sha, ModeCode, repo)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("expected 0 validation issues, got: %v", issues)
	}
	if report.ReviewerModel != "claude-sonnet-4" {
		t.Fatalf("got reviewer_model %q, want claude-sonnet-4", report.ReviewerModel)
	}
	if report.TargetRef() != sha {
		t.Fatalf("got TargetRef %q, want %q", report.TargetRef(), sha)
	}
	if err := CheckReviewerModel(report, "claude-sonnet-4"); err != nil {
		t.Fatalf("CheckReviewerModel failed: %v", err)
	}
	if err := CheckReviewerModel(report, "gpt-5"); err == nil {
		t.Fatal("expected CheckReviewerModel mismatch error")
	}

	openBlocking := report.OpenBlockingFindingIDs()
	if len(openBlocking) != 1 || openBlocking[0] != "F-001" {
		t.Fatalf("OpenBlockingFindingIDs = %v, want [F-001]", openBlocking)
	}
	blocking := report.BlockingFindingIDs()
	if len(blocking) != 1 || blocking[0] != "F-001" {
		t.Fatalf("BlockingFindingIDs = %v, want [F-001]", blocking)
	}
	counts := report.SeverityCounts()
	if counts[SeverityCritical] != 1 || counts[SeverityHigh] != 1 || counts[SeverityMedium] != 0 || counts[SeverityLow] != 1 {
		t.Fatalf("unexpected SeverityCounts: %v", counts)
	}
}

func TestValidateCodeReviewEmptyFindingsValid(t *testing.T) {
	repo := setupTestRepo(t)
	sha := "1111111111111111111111111111111111111111"

	// Also verify fenced JSON and embedded markdown fences inside summary/evidence.
	fenced := "```json\n" + `{
		"reviewer_model": "claude-sonnet-4",
		"checkpoint_sha": "` + sha + `",
		"summary": "No defects found.",
		"findings": []
	}` + "\n```"

	report, issues, err := ValidateReviewReportBytes([]byte(fenced), sha, ModeCode, repo)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("expected 0 issues, got: %v", issues)
	}
	if len(report.Findings) != 0 {
		t.Fatalf("expected 0 findings, got %d", len(report.Findings))
	}
}

func TestExtractJSONTextPreservesEmbeddedCodeFences(t *testing.T) {
	repo := setupTestRepo(t)
	sha := "2222222222222222222222222222222222222222"

	raw := `{
		"reviewer_model": "claude-sonnet-4",
		"checkpoint_sha": "` + sha + `",
		"summary": "Evidence includes code fence",
		"findings": [
			{
				"id": "F-001",
				"severity": "MEDIUM",
				"location": {"file": "src/app.go", "line": 4},
				"claim": "Sample issue",
				"evidence": "Snippet:\n` + "```go\\nfunc Run() { return }\\n```" + `",
				"suggestion": "Fix snippet",
				"status": "OPEN"
			}
		]
	}`

	_, issues, err := ValidateReviewReportBytes([]byte(raw), sha, ModeCode, repo)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("expected 0 issues, got: %v", issues)
	}
}

func TestValidateCodeReviewTargetMismatchAndConflictingField(t *testing.T) {
	repo := setupTestRepo(t)
	expected := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wrong := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	raw := `{
		"reviewer_model": "claude-sonnet-4",
		"checkpoint_sha": "` + wrong + `",
		"design_hash": "deadbeef",
		"summary": "Stale report",
		"findings": []
	}`

	_, issues, err := ValidateReviewReportBytes([]byte(raw), expected, ModeCode, repo)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertContainsIssue(t, issues, "checkpoint_sha mismatch")
	assertContainsIssue(t, issues, "must not include 'design_hash'")
}

func TestValidateCodeReviewFileAndLineBounds(t *testing.T) {
	repo := setupTestRepo(t)
	sha := "cccccccccccccccccccccccccccccccccccccccc"

	// Create an outside file and a symlink inside repo pointing outside.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret\n"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(repo, "src", "escape_link.txt")); err != nil {
		t.Fatalf("create escape symlink: %v", err)
	}
	// Also create a symlink pointing into .git/HEAD.
	if err := os.Symlink(filepath.Join(repo, ".git", "HEAD"), filepath.Join(repo, "src", "git_link.txt")); err != nil {
		t.Fatalf("create git symlink: %v", err)
	}

	raw := `{
		"reviewer_model": "claude-sonnet-4",
		"checkpoint_sha": "` + sha + `",
		"summary": "Location errors",
		"findings": [
			{
				"id": "F-001",
				"severity": "HIGH",
				"location": {"file": "src/missing.go", "line": 1},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			},
			{
				"id": "F-002",
				"severity": "HIGH",
				"location": {"file": "src/app.go", "line": 99},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			},
			{
				"id": "F-003",
				"severity": "HIGH",
				"location": {"file": "../outside.go", "line": 1},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			},
			{
				"id": "F-004",
				"severity": "HIGH",
				"location": {"file": "/etc/passwd", "line": 1},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			},
			{
				"id": "F-005",
				"severity": "HIGH",
				"location": {"file": "src", "line": 1},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			},
			{
				"id": "F-006",
				"severity": "HIGH",
				"location": {"file": "src/escape_link.txt", "line": 1},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			},
			{
				"id": "F-007",
				"severity": "HIGH",
				"location": {"file": ".git/HEAD", "line": 1},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			},
			{
				"id": "F-008",
				"severity": "HIGH",
				"location": {"file": "src/git_link.txt", "line": 1},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			},
			{
				"id": "F-009",
				"severity": "HIGH",
				"location": {"file": "src/app.go", "line": 0},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			},
			{
				"id": "F-010",
				"severity": "HIGH",
				"location": {"file": "src/app.go", "line": 1.5},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			},
			{
				"id": "F-011",
				"severity": "HIGH",
				"location": {"file": "src/app.go", "line": "3"},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			}
		]
	}`

	_, issues, err := ValidateReviewReportBytes([]byte(raw), sha, ModeCode, repo)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertContainsIssue(t, issues, "F-001): file does not exist")
	assertContainsIssue(t, issues, "F-002): line out of range")
	assertContainsIssue(t, issues, "F-003): file path escapes repository root")
	assertContainsIssue(t, issues, "F-004): file path must be relative")
	assertContainsIssue(t, issues, "F-005): path is not a regular file")
	assertContainsIssue(t, issues, "F-006): file path escapes repository root via symlink")
	assertContainsIssue(t, issues, "F-007): file path cannot reference .git metadata")
	assertContainsIssue(t, issues, "F-008): file path cannot reference .git metadata")
	assertContainsIssue(t, issues, "F-009): code review requires 'location.line'")
	assertContainsIssue(t, issues, "F-010): code review requires 'location.line'")
	assertContainsIssue(t, issues, "F-011): code review requires 'location.line'")
}

func TestValidateEnumsDuplicateIDAndRequiredReason(t *testing.T) {
	repo := setupTestRepo(t)
	sha := "dddddddddddddddddddddddddddddddddddddddd"

	raw := `{
		"reviewer_model": "",
		"checkpoint_sha": "` + sha + `",
		"summary": "   ",
		"findings": [
			{
				"id": "F-001",
				"severity": "BLOCKER",
				"location": {"file": "src/app.go", "line": 1},
				"claim": "c", "evidence": "e", "suggestion": "s",
				"status": "WONTFIX"
			},
			{
				"id": "F-001",
				"severity": "HIGH",
				"location": {"file": "src/app.go", "line": 2},
				"claim": "", "evidence": "e", "suggestion": "",
				"status": "REJECTED"
			},
			{
				"id": "F-002",
				"severity": "CRITICAL",
				"location": {"file": "src/app.go", "line": 3},
				"claim": "c", "evidence": "e", "suggestion": "s",
				"status": "IGNORED",
				"reason": "   "
			}
		]
	}`

	report, issues, err := ValidateReviewReportBytes([]byte(raw), sha, ModeCode, repo)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertContainsIssue(t, issues, "missing or invalid 'reviewer_model'")
	assertContainsIssue(t, issues, "missing or invalid 'summary'")
	assertContainsIssue(t, issues, "invalid severity \"BLOCKER\"")
	assertContainsIssue(t, issues, "invalid status \"WONTFIX\"")
	assertContainsIssue(t, issues, "duplicate finding id \"F-001\"")
	assertContainsIssue(t, issues, "missing or invalid 'claim'")
	assertContainsIssue(t, issues, "missing or invalid 'suggestion'")
	assertContainsIssue(t, issues, "status REJECTED requires a non-empty 'reason'")
	assertContainsIssue(t, issues, "status IGNORED requires a non-empty 'reason'")

	// Verify model-supplied IGNORED on CRITICAL remains in BlockingFindingIDs
	// so state.go requires explicit user disposition (AC-07).
	blocking := report.BlockingFindingIDs()
	foundF002 := false
	for _, id := range blocking {
		if id == "F-002" {
			foundF002 = true
		}
	}
	if !foundF002 {
		t.Fatalf("expected model-emitted IGNORED CRITICAL finding F-002 to remain in BlockingFindingIDs, got %v", blocking)
	}
}

func TestValidateDesignReviewValidAndInvalidLocations(t *testing.T) {
	designHash := "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

	validDesign := `{
		"reviewer_model": "claude-sonnet-4",
		"design_hash": "` + designHash + `",
		"summary": "Design missing lock contention handling.",
		"findings": [
			{
				"id": "D-001",
				"severity": "HIGH",
				"location": {"file": "design.md", "section": "§3.2 Concurrency"},
				"claim": "No lock failure exit code defined.",
				"evidence": "PRD requires deterministic exit code 2 for safety blocks.",
				"suggestion": "Specify fail-closed exit code 2 on flock EWOULDBLOCK.",
				"status": "OPEN"
			},
			{
				"id": "D-002",
				"severity": "MEDIUM",
				"location": {"file": "v1/design.md", "paragraph": 4},
				"claim": "Ambiguous retry counter behavior.",
				"evidence": "Paragraph 4 does not mention budget retention on failure.",
				"suggestion": "Clarify pre-allocated budget is retained.",
				"status": "OPEN"
			}
		]
	}`

	report, issues, err := ValidateReviewReportBytes([]byte(validDesign), designHash, ModeDesign, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("expected 0 issues for valid design review, got: %v", issues)
	}
	if report.TargetRef() != designHash {
		t.Fatalf("TargetRef = %q, want %q", report.TargetRef(), designHash)
	}
	if report.Findings[1].Location.Paragraph != "4" {
		t.Fatalf("expected paragraph '4', got %q", report.Findings[1].Location.Paragraph)
	}

	// Design review citing code file, missing section/paragraph/line, and wrong design_hash.
	invalidDesign := `{
		"reviewer_model": "claude-sonnet-4",
		"design_hash": "wrong-hash",
		"checkpoint_sha": "should-not-be-here",
		"summary": "Invalid design locations",
		"findings": [
			{
				"id": "D-001",
				"severity": "HIGH",
				"location": {"file": "internal/engine/engine.go", "line": 10},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			},
			{
				"id": "D-002",
				"severity": "HIGH",
				"location": {"file": "design.md"},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			},
			{
				"id": "D-003",
				"severity": "HIGH",
				"location": {"file": "docs/design.md", "section": "Overview"},
				"claim": "c", "evidence": "e", "suggestion": "s", "status": "OPEN"
			}
		]
	}`

	_, issues, err = ValidateReviewReportBytes([]byte(invalidDesign), designHash, ModeDesign, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertContainsIssue(t, issues, "design_hash mismatch")
	assertContainsIssue(t, issues, "must not include 'checkpoint_sha'")
	assertContainsIssue(t, issues, "D-001): design review location.file must reference design.md")
	assertContainsIssue(t, issues, "D-002): design review 'location' must specify at least one of 'section', 'paragraph', or 'line'")
	assertContainsIssue(t, issues, "D-003): design review location.file must reference design.md")
}

func TestValidateInvalidInputsAndMalformedJSON(t *testing.T) {
	repo := setupTestRepo(t)
	sha := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

	// Invalid mode
	if _, _, err := ValidateReviewReportBytes([]byte(`{}`), sha, "unknown", repo); err == nil {
		t.Fatal("expected error for unknown mode")
	}
	// Empty expected target
	if _, _, err := ValidateReviewReportBytes([]byte(`{}`), " ", ModeCode, repo); err == nil {
		t.Fatal("expected error for empty expectedTargetRef")
	}
	// Missing repoRoot for code mode
	if _, _, err := ValidateReviewReportBytes([]byte(`{}`), sha, ModeCode, ""); err == nil {
		t.Fatal("expected error for missing repoRoot in code mode")
	}
	// Missing report file
	if _, _, err := ValidateReviewReport(filepath.Join(t.TempDir(), "nope.json"), sha, ModeCode, repo); err == nil {
		t.Fatal("expected error for missing report file")
	}
	// Malformed JSON
	if _, _, err := ValidateReviewReportBytes([]byte(`{bad json`), sha, ModeCode, repo); err == nil {
		t.Fatal("expected error for malformed JSON")
	}
	// Trailing garbage
	if _, _, err := ValidateReviewReportBytes([]byte(`{"findings":[]} trailing`), sha, ModeCode, repo); err == nil {
		t.Fatal("expected error for trailing JSON garbage")
	}
	// Top-level array instead of object
	_, issues, err := ValidateReviewReportBytes([]byte(`[]`), sha, ModeCode, repo)
	if err != nil {
		t.Fatalf("unexpected error for top-level array: %v", err)
	}
	assertContainsIssue(t, issues, "top-level JSON value must be an object")

	// Missing / null findings array
	_, issues, err = ValidateReviewReportBytes([]byte(`{"reviewer_model":"m","checkpoint_sha":"`+sha+`","summary":"s","findings":null}`), sha, ModeCode, repo)
	if err != nil {
		t.Fatalf("unexpected error for null findings: %v", err)
	}
	assertContainsIssue(t, issues, "invalid 'findings': must be a JSON array")
}

func TestLocationUnmarshalAcceptsIntegerAndStringParagraph(t *testing.T) {
	// Integer-valued paragraph (as accepted by validation) must round-trip through
	// plain json.Unmarshal into ReviewReport, which report/engine rely on.
	reportJSON := `{
		"reviewer_model": "claude-sonnet-4",
		"design_hash": "abc",
		"summary": "s",
		"findings": [
			{"id":"D-001","severity":"HIGH","location":{"file":"a.md","paragraph":4},
			 "claim":"c","evidence":"e","suggestion":"s","status":"OPEN"},
			{"id":"D-002","severity":"LOW","location":{"file":"b.md","paragraph":"§7"},
			 "claim":"c","evidence":"e","suggestion":"s","status":"OPEN"}
		]
	}`
	var rep ReviewReport
	if err := json.Unmarshal([]byte(reportJSON), &rep); err != nil {
		t.Fatalf("unmarshal with integer paragraph failed: %v", err)
	}
	if got := rep.Findings[0].Location.Paragraph; got != "4" {
		t.Fatalf("integer paragraph = %q, want \"4\"", got)
	}
	if got := rep.Findings[1].Location.Paragraph; got != "§7" {
		t.Fatalf("string paragraph = %q, want \"§7\"", got)
	}

	// Omitted / null paragraph decodes to empty string.
	var loc Location
	if err := json.Unmarshal([]byte(`{"file":"c.md"}`), &loc); err != nil || loc.Paragraph != "" {
		t.Fatalf("omitted paragraph: loc=%+v err=%v", loc, err)
	}

	// Invalid paragraph (zero, float, empty string) is rejected with the sentinel
	// error so callers scanning rejected history can treat it as recoverable.
	for _, bad := range []string{`{"file":"x.md","paragraph":0}`, `{"file":"x.md","paragraph":1.5}`, `{"file":"x.md","paragraph":""}`} {
		var badLoc Location
		err := json.Unmarshal([]byte(bad), &badLoc)
		if err == nil {
			t.Fatalf("expected rejection for %s", bad)
		}
		if !errors.Is(err, ErrInvalidLocationParagraph) {
			t.Fatalf("expected ErrInvalidLocationParagraph for %s, got %v", bad, err)
		}
	}
}

func TestReviewSchemaJSONStrictShape(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		raw       string
		targetKey string
		targetVal string
	}{
		{"design", DesignReviewSchemaJSON("deepseek-v4.1-flash", "hash-abc"), "design_hash", "hash-abc"},
		{"code", CodeReviewSchemaJSON("deepseek-v4.1-flash", "sha-123"), "checkpoint_sha", "sha-123"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc map[string]any
			if err := json.Unmarshal([]byte(tc.raw), &doc); err != nil {
				t.Fatalf("schema is not valid JSON: %v", err)
			}
			if doc["additionalProperties"] != false {
				t.Fatalf("root schema must set additionalProperties=false")
			}
			props := doc["properties"].(map[string]any)
			targetProp := props[tc.targetKey].(map[string]any)
			enumVals := targetProp["enum"].([]any)
			if len(enumVals) != 1 || enumVals[0] != tc.targetVal {
				t.Fatalf("%s enum = %v, want [%s]", tc.targetKey, enumVals, tc.targetVal)
			}
			modelProp := props["reviewer_model"].(map[string]any)
			if modelProp["enum"].([]any)[0] != "deepseek-v4.1-flash" {
				t.Fatalf("reviewer_model enum = %v", modelProp["enum"])
			}
		})
	}
}
