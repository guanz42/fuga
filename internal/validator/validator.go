package validator

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Review report validation modes.
const (
	ModeCode   = "code"
	ModeDesign = "design"
)

// Allowed finding severity levels.
const (
	SeverityCritical = "CRITICAL"
	SeverityHigh     = "HIGH"
	SeverityMedium   = "MEDIUM"
	SeverityLow      = "LOW"
)

// Allowed finding lifecycle statuses.
const (
	StatusOpen     = "OPEN"
	StatusFixed    = "FIXED"
	StatusRejected = "REJECTED"
	StatusIgnored  = "IGNORED"
)

// ErrInvalidLocationParagraph marks a 'location.paragraph' value that is neither a
// non-empty string nor a positive integer. Callers that scan rejected historical
// reports can use errors.Is to distinguish this recoverable decode failure from
// other, genuinely blocking report errors.
var ErrInvalidLocationParagraph = errors.New("invalid location.paragraph")

// Location identifies where a finding occurs in code or design artifacts.
type Location struct {
	File      string `json:"file"`
	Line      int    `json:"line,omitempty"`
	Section   string `json:"section,omitempty"`
	Paragraph string `json:"paragraph,omitempty"`
}

// UnmarshalJSON decodes a Location, accepting 'paragraph' as either a non-empty
// string or a positive integer (normalized to its decimal string form). This
// matches what ValidateReviewReport accepts so archived reports remain readable
// by the plain json.Unmarshal callers in report and engine.
func (l *Location) UnmarshalJSON(data []byte) error {
	type locationAlias Location
	var raw struct {
		locationAlias
		Paragraph json.RawMessage `json:"paragraph"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*l = Location(raw.locationAlias)
	if len(raw.Paragraph) == 0 || strings.TrimSpace(string(raw.Paragraph)) == "null" {
		l.Paragraph = ""
		return nil
	}
	paragraph, ok := decodeParagraph(raw.Paragraph)
	if !ok {
		return fmt.Errorf("%w: must be a non-empty string or integer >= 1", ErrInvalidLocationParagraph)
	}
	l.Paragraph = paragraph
	return nil
}

// Finding represents a single structured review finding.
type Finding struct {
	ID         string   `json:"id"`
	Severity   string   `json:"severity"`
	Location   Location `json:"location"`
	Claim      string   `json:"claim"`
	Evidence   string   `json:"evidence"`
	Suggestion string   `json:"suggestion"`
	Status     string   `json:"status"`
	Reason     string   `json:"reason,omitempty"`
}

// ReviewReport represents a parsed findings.json (code) or design-review.json (design).
type ReviewReport struct {
	ReviewerModel string    `json:"reviewer_model"`
	CheckpointSHA string    `json:"checkpoint_sha,omitempty"`
	DesignHash    string    `json:"design_hash,omitempty"`
	Summary       string    `json:"summary"`
	Findings      []Finding `json:"findings"`
}

// TargetRef returns the target identifier bound to the report (checkpoint_sha or design_hash).
func (r ReviewReport) TargetRef() string {
	if r.CheckpointSHA != "" {
		return r.CheckpointSHA
	}
	return r.DesignHash
}

// IsBlockingSeverity reports whether severity blocks task delivery (CRITICAL or HIGH).
func IsBlockingSeverity(severity string) bool {
	return severity == SeverityCritical || severity == SeverityHigh
}

// OpenBlockingFindingIDs returns IDs of findings with CRITICAL/HIGH severity and OPEN status.
func (r ReviewReport) OpenBlockingFindingIDs() []string {
	var ids []string
	for _, f := range r.Findings {
		if IsBlockingSeverity(f.Severity) && f.Status == StatusOpen {
			ids = append(ids, f.ID)
		}
	}
	return ids
}

// BlockingFindingIDs returns IDs of CRITICAL/HIGH findings that are not confirmed FIXED or REJECTED.
// Note: IGNORED in a raw model report still requires an explicit user disposition in state.json
// (per AC-07 / TECH_DESIGN §5.5), so it remains in the blocking set until matched by state.IgnoredFindings.
func (r ReviewReport) BlockingFindingIDs() []string {
	var ids []string
	for _, f := range r.Findings {
		if IsBlockingSeverity(f.Severity) && f.Status != StatusFixed && f.Status != StatusRejected {
			ids = append(ids, f.ID)
		}
	}
	return ids
}

// SeverityCounts returns counts for all four canonical severities.
func (r ReviewReport) SeverityCounts() map[string]int {
	counts := map[string]int{
		SeverityCritical: 0,
		SeverityHigh:     0,
		SeverityMedium:   0,
		SeverityLow:      0,
	}
	for _, f := range r.Findings {
		if _, ok := counts[f.Severity]; ok {
			counts[f.Severity]++
		}
	}
	return counts
}

// CheckReviewerModel verifies that the report's reviewer_model matches the expected model identity
// confirmed by provider metadata (TECH_DESIGN §3.1).
func CheckReviewerModel(report ReviewReport, expectedModel string) error {
	expected := strings.TrimSpace(expectedModel)
	if expected == "" {
		return errors.New("expected reviewer model is empty")
	}
	actual := strings.TrimSpace(report.ReviewerModel)
	if actual == "" {
		return errors.New("report reviewer_model is empty")
	}
	if actual != expected {
		return fmt.Errorf("report reviewer_model %q does not match metadata model %q", actual, expected)
	}
	return nil
}

// ExtractJSONText unwraps a top-level markdown code fence (```json ... ``` or ``` ... ```)
// if the entire payload is wrapped in one. Payloads that already begin with '{' or '['
// are returned trimmed without touching embedded code fences inside JSON strings.
func ExtractJSONText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return trimmed
	}
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	firstNewline := strings.IndexByte(trimmed, '\n')
	if firstNewline < 0 {
		return trimmed
	}
	header := strings.TrimSpace(trimmed[3:firstNewline])
	if header != "" && !strings.EqualFold(header, "json") {
		return trimmed
	}
	rest := trimmed[firstNewline+1:]
	if !strings.HasSuffix(rest, "```") {
		return trimmed
	}
	body := rest[:len(rest)-3]
	return strings.TrimSpace(body)
}

// ValidateReviewReport reads and deterministically validates findings.json (mode="code")
// or design-review.json (mode="design") against target binding, schema, enums, reason
// requirements, and file/line location bounds.
//
// Returns:
//   - report: parsed ReviewReport (partially populated when content validation issues occur)
//   - issues: deterministic validation errors (empty when valid)
//   - err: caller argument error, I/O error, or malformed JSON syntax error
func ValidateReviewReport(reportPath, expectedTargetRef, mode, repoRoot string) (ReviewReport, []string, error) {
	if err := validateArgs(expectedTargetRef, mode, repoRoot); err != nil {
		return ReviewReport{}, nil, err
	}
	if strings.TrimSpace(reportPath) == "" {
		return ReviewReport{}, nil, errors.New("report path is empty")
	}
	raw, err := os.ReadFile(reportPath)
	if err != nil {
		return ReviewReport{}, nil, fmt.Errorf("read review report %s: %w", reportPath, err)
	}
	return ValidateReviewReportBytes(raw, expectedTargetRef, mode, repoRoot)
}

// ValidateReviewReportBytes validates raw review report bytes with the same rules as ValidateReviewReport.
func ValidateReviewReportBytes(raw []byte, expectedTargetRef, mode, repoRoot string) (ReviewReport, []string, error) {
	if err := validateArgs(expectedTargetRef, mode, repoRoot); err != nil {
		return ReviewReport{}, nil, err
	}

	var resolvedRoot string
	if mode == ModeCode {
		var err error
		resolvedRoot, err = resolveRepoRoot(repoRoot)
		if err != nil {
			return ReviewReport{}, nil, err
		}
	}

	jsonText := ExtractJSONText(string(raw))
	if jsonText == "" {
		return ReviewReport{}, nil, errors.New("parse review report JSON: empty input")
	}

	dec := json.NewDecoder(strings.NewReader(jsonText))
	dec.UseNumber()

	var topRaw json.RawMessage
	if err := dec.Decode(&topRaw); err != nil {
		return ReviewReport{}, nil, fmt.Errorf("parse review report JSON: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return ReviewReport{}, nil, errors.New("parse review report JSON: unexpected trailing data after top-level value")
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(topRaw, &top); err != nil || top == nil {
		return ReviewReport{}, []string{"top-level JSON value must be an object containing reviewer_model, target hash, summary, and findings"}, nil
	}

	var (
		report ReviewReport
		issues []string
	)

	// 1. reviewer_model
	if model, ok := decodeNonEmptyString(top, "reviewer_model"); !ok {
		issues = append(issues, "missing or invalid 'reviewer_model': must be a non-empty string")
	} else {
		report.ReviewerModel = model
	}

	// 2. summary
	if summary, ok := decodeNonEmptyString(top, "summary"); !ok {
		issues = append(issues, "missing or invalid 'summary': must be a non-empty string")
	} else {
		report.Summary = summary
	}

	// 3. Target binding (mode-specific)
	expectedTarget := strings.TrimSpace(expectedTargetRef)
	switch mode {
	case ModeCode:
		sha, ok := decodeExactNonEmptyString(top, "checkpoint_sha")
		if !ok {
			issues = append(issues, "missing or invalid 'checkpoint_sha': code review must bind a non-empty checkpoint_sha")
		} else {
			report.CheckpointSHA = sha
			if sha != expectedTarget {
				issues = append(issues, fmt.Sprintf("checkpoint_sha mismatch: got %q, want %q", sha, expectedTarget))
			}
		}
		if hasNonNullField(top, "design_hash") {
			issues = append(issues, "code review report must not include 'design_hash'")
		}
	case ModeDesign:
		dh, ok := decodeExactNonEmptyString(top, "design_hash")
		if !ok {
			issues = append(issues, "missing or invalid 'design_hash': design review must bind a non-empty design_hash")
		} else {
			report.DesignHash = dh
			if dh != expectedTarget {
				issues = append(issues, fmt.Sprintf("design_hash mismatch: got %q, want %q", dh, expectedTarget))
			}
		}
		if hasNonNullField(top, "checkpoint_sha") {
			issues = append(issues, "design review report must not include 'checkpoint_sha'")
		}
	}

	// 4. findings array
	rawFindingsField, exists := top["findings"]
	if !exists {
		issues = append(issues, "missing required field 'findings': must be a JSON array")
		return report, issues, nil
	}
	var rawFindings []json.RawMessage
	if err := json.Unmarshal(rawFindingsField, &rawFindings); err != nil || rawFindings == nil {
		issues = append(issues, "invalid 'findings': must be a JSON array")
		return report, issues, nil
	}

	report.Findings = make([]Finding, 0, len(rawFindings))
	seenIDs := make(map[string]struct{}, len(rawFindings))

	for idx, rawItem := range rawFindings {
		prefix := fmt.Sprintf("findings[%d]", idx+1)
		var item map[string]json.RawMessage
		if err := json.Unmarshal(rawItem, &item); err != nil || item == nil {
			issues = append(issues, fmt.Sprintf("%s: must be a JSON object", prefix))
			continue
		}

		f, itemIssues := validateFinding(item, prefix, mode, resolvedRoot, seenIDs)
		report.Findings = append(report.Findings, f)
		issues = append(issues, itemIssues...)
	}

	return report, issues, nil
}

func validateArgs(expectedTargetRef, mode, repoRoot string) error {
	if mode != ModeCode && mode != ModeDesign {
		return fmt.Errorf("invalid validation mode %q (want %q or %q)", mode, ModeCode, ModeDesign)
	}
	if strings.TrimSpace(expectedTargetRef) == "" {
		return errors.New("expected target ref is empty")
	}
	if mode == ModeCode && strings.TrimSpace(repoRoot) == "" {
		return errors.New("repoRoot is required for code review validation")
	}
	return nil
}

func resolveRepoRoot(repoRoot string) (string, error) {
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", fmt.Errorf("resolve repo root %s: %w", repoRoot, err)
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return "", fmt.Errorf("stat repo root %s: %w", repoRoot, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("repo root %s is not a directory", repoRoot)
	}
	resolved, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("eval symlinks for repo root %s: %w", repoRoot, err)
	}
	return resolved, nil
}

func validateFinding(
	item map[string]json.RawMessage,
	prefix string,
	mode string,
	resolvedRoot string,
	seenIDs map[string]struct{},
) (Finding, []string) {
	var (
		f      Finding
		issues []string
	)

	// id
	if id, ok := decodeNonEmptyString(item, "id"); !ok {
		issues = append(issues, fmt.Sprintf("%s: missing or invalid 'id': must be a non-empty string", prefix))
	} else {
		f.ID = id
		if _, dup := seenIDs[id]; dup {
			issues = append(issues, fmt.Sprintf("%s: duplicate finding id %q", prefix, id))
		}
		seenIDs[id] = struct{}{}
	}

	// severity
	if sev, ok := decodeNonEmptyString(item, "severity"); !ok {
		issues = append(issues, fmt.Sprintf("%s: missing or invalid 'severity'", prefix))
	} else {
		f.Severity = sev
		if !isValidSeverity(sev) {
			issues = append(issues, fmt.Sprintf("%s: invalid severity %q (allowed: CRITICAL, HIGH, MEDIUM, LOW)", prefix, sev))
		}
	}

	// status & reason
	if st, ok := decodeNonEmptyString(item, "status"); !ok {
		issues = append(issues, fmt.Sprintf("%s: missing or invalid 'status'", prefix))
	} else {
		f.Status = st
		if !isValidStatus(st) {
			issues = append(issues, fmt.Sprintf("%s: invalid status %q (allowed: OPEN, FIXED, REJECTED, IGNORED)", prefix, st))
		}
	}

	if hasNonNullField(item, "reason") {
		var reason string
		if err := json.Unmarshal(item["reason"], &reason); err != nil {
			issues = append(issues, fmt.Sprintf("%s: 'reason' must be a string", prefix))
		} else {
			f.Reason = strings.TrimSpace(reason)
		}
	}
	if (f.Status == StatusRejected || f.Status == StatusIgnored) && f.Reason == "" {
		issues = append(issues, fmt.Sprintf("%s: status %s requires a non-empty 'reason'", prefix, f.Status))
	}

	// claim, evidence, suggestion
	if claim, ok := decodeNonEmptyString(item, "claim"); !ok {
		issues = append(issues, fmt.Sprintf("%s: missing or invalid 'claim': must be a non-empty string", prefix))
	} else {
		f.Claim = claim
	}
	if evidence, ok := decodeNonEmptyString(item, "evidence"); !ok {
		issues = append(issues, fmt.Sprintf("%s: missing or invalid 'evidence': must be a non-empty string", prefix))
	} else {
		f.Evidence = evidence
	}
	if suggestion, ok := decodeNonEmptyString(item, "suggestion"); !ok {
		issues = append(issues, fmt.Sprintf("%s: missing or invalid 'suggestion': must be a non-empty string", prefix))
	} else {
		f.Suggestion = suggestion
	}

	// location
	rawLoc, hasLoc := item["location"]
	if !hasLoc {
		issues = append(issues, fmt.Sprintf("%s: missing required field 'location'", prefix))
		return f, issues
	}
	var locObj map[string]json.RawMessage
	if err := json.Unmarshal(rawLoc, &locObj); err != nil || locObj == nil {
		issues = append(issues, fmt.Sprintf("%s: 'location' must be a JSON object", prefix))
		return f, issues
	}

	loc, locIssues := validateLocation(locObj, prefix, f.ID, mode, resolvedRoot)
	f.Location = loc
	issues = append(issues, locIssues...)

	return f, issues
}

func validateLocation(
	locObj map[string]json.RawMessage,
	prefix, findingID, mode, resolvedRoot string,
) (Location, []string) {
	var (
		loc    Location
		issues []string
	)

	label := prefix
	if findingID != "" {
		label = fmt.Sprintf("%s (%s)", prefix, findingID)
	}

	fileVal, hasFile := decodeNonEmptyString(locObj, "file")
	if !hasFile {
		issues = append(issues, fmt.Sprintf("%s: 'location.file' must be a non-empty string", label))
	} else {
		loc.File = fileVal
	}

	// Optional section
	if hasNonNullField(locObj, "section") {
		var sec string
		if err := json.Unmarshal(locObj["section"], &sec); err != nil {
			issues = append(issues, fmt.Sprintf("%s: 'location.section' must be a string", label))
		} else {
			loc.Section = strings.TrimSpace(sec)
		}
	}

	// Optional paragraph (string or positive integer)
	if hasNonNullField(locObj, "paragraph") {
		pStr, ok := decodeParagraph(locObj["paragraph"])
		if !ok {
			issues = append(issues, fmt.Sprintf("%s: 'location.paragraph' must be a non-empty string or integer >= 1", label))
		} else {
			loc.Paragraph = pStr
		}
	}

	switch mode {
	case ModeCode:
		lineNo, ok := decodePositiveInt(locObj, "line")
		if !ok {
			issues = append(issues, fmt.Sprintf("%s: code review requires 'location.line' to be an integer >= 1", label))
		} else {
			loc.Line = lineNo
			if hasFile {
				if citeErr := checkCodeFileCitation(resolvedRoot, loc.File, lineNo); citeErr != "" {
					issues = append(issues, fmt.Sprintf("%s: %s", label, citeErr))
				}
			}
		}

	case ModeDesign:
		if hasNonNullField(locObj, "line") {
			lineNo, ok := decodePositiveInt(locObj, "line")
			if !ok {
				issues = append(issues, fmt.Sprintf("%s: 'location.line' must be an integer >= 1 when provided", label))
			} else {
				loc.Line = lineNo
			}
		}
		if hasFile {
			if designErr := checkDesignFileLocation(loc.File); designErr != "" {
				issues = append(issues, fmt.Sprintf("%s: %s", label, designErr))
			}
		}
		if loc.Section == "" && loc.Paragraph == "" && loc.Line < 1 {
			issues = append(issues, fmt.Sprintf("%s: design review 'location' must specify at least one of 'section', 'paragraph', or 'line' (>= 1)", label))
		}
	}

	return loc, issues
}

func checkCodeFileCitation(resolvedRoot, relPath string, lineNo int) string {
	if filepath.IsAbs(relPath) {
		return fmt.Sprintf("file path must be relative to repository root: %s", relPath)
	}
	clean := filepath.Clean(relPath)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Sprintf("file path escapes repository root: %s", relPath)
	}
	if clean == ".git" || strings.HasPrefix(clean, ".git"+string(filepath.Separator)) {
		return fmt.Sprintf("file path cannot reference .git metadata: %s", relPath)
	}

	candidate := filepath.Join(resolvedRoot, clean)
	info, err := os.Stat(candidate)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Sprintf("file does not exist: %s", relPath)
		}
		return fmt.Sprintf("cannot access file %s: %v", relPath, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Sprintf("path is not a regular file: %s", relPath)
	}

	resolvedTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return fmt.Sprintf("cannot resolve file %s: %v", relPath, err)
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Sprintf("file path escapes repository root via symlink: %s", relPath)
	}
	if rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
		return fmt.Sprintf("file path cannot reference .git metadata: %s", relPath)
	}

	data, err := os.ReadFile(resolvedTarget)
	if err != nil {
		return fmt.Sprintf("cannot read file %s: %v", relPath, err)
	}
	totalLines := countLines(data)
	maxLine := totalLines
	if maxLine < 1 {
		maxLine = 1
	}
	if lineNo < 1 || lineNo > maxLine {
		return fmt.Sprintf("line out of range: %s:%d (file has %d lines)", relPath, lineNo, totalLines)
	}
	return ""
}

func checkDesignFileLocation(relPath string) string {
	if filepath.IsAbs(relPath) {
		return fmt.Sprintf("design review location.file must be a relative path to design.md, got %q", relPath)
	}
	clean := filepath.Clean(relPath)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Sprintf("design review location.file escapes task directory: %q", relPath)
	}
	if clean == "design.md" {
		return ""
	}
	dir := filepath.Dir(clean)
	base := filepath.Base(clean)
	if base == "design.md" && isVersionDir(dir) {
		return ""
	}
	return fmt.Sprintf("design review location.file must reference design.md, not code or other files: %q", relPath)
}

func isVersionDir(dir string) bool {
	if len(dir) < 2 || dir[0] != 'v' {
		return false
	}
	n, err := strconv.Atoi(dir[1:])
	return err == nil && n >= 1
}

func countLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

func isValidSeverity(s string) bool {
	switch s {
	case SeverityCritical, SeverityHigh, SeverityMedium, SeverityLow:
		return true
	default:
		return false
	}
}

func isValidStatus(s string) bool {
	switch s {
	case StatusOpen, StatusFixed, StatusRejected, StatusIgnored:
		return true
	default:
		return false
	}
}

func hasNonNullField(obj map[string]json.RawMessage, key string) bool {
	raw, ok := obj[key]
	if !ok {
		return false
	}
	return strings.TrimSpace(string(raw)) != "null"
}

func decodeNonEmptyString(obj map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := obj[key]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", false
	}
	return trimmed, true
}

func decodeExactNonEmptyString(obj map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := obj[key]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	if strings.TrimSpace(s) == "" {
		return "", false
	}
	return s, true
}

func decodePositiveInt(obj map[string]json.RawMessage, key string) (int, bool) {
	raw, ok := obj[key]
	if !ok {
		return 0, false
	}
	return parsePositiveIntRaw(raw)
}

func parsePositiveIntRaw(raw json.RawMessage) (int, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false
	}
	// Reject strings, booleans, arrays, objects, floats, and scientific notation.
	if strings.HasPrefix(trimmed, "\"") || strings.ContainsAny(trimmed, ".eE") {
		return 0, false
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

func decodeParagraph(raw json.RawMessage) (string, bool) {
	if n, ok := parsePositiveIntRaw(raw); ok {
		return strconv.Itoa(n), true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", false
	}
	return trimmed, true
}
