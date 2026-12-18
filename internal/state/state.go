package state

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Task lifecycle statuses (strictly separated from quality status).
const (
	TaskRunning     = "RUNNING"
	TaskWaitingUser = "WAITING_USER"
	TaskCompleted   = "COMPLETED"
	TaskFailed      = "FAILED"
)

// Quality statuses (strictly evidence-bound to the current snapshot).
const (
	QualityPending           = "PENDING"
	QualityPassed            = "PASSED"
	QualityAcceptedWithRisks = "ACCEPTED_WITH_RISKS"
	QualityFailed            = "FAILED"
)

// Stage execution result values.
const (
	StageResultPassed   = "PASSED"
	StageResultNeedsFix = "NEEDS_FIX"
	StageResultBlocked  = "BLOCKED"
	StageResultFailed   = "FAILED"
)

// Subprocess lifecycle states for crash-safe resume checks.
const (
	ProcessIdle      = "IDLE"
	ProcessLaunching = "LAUNCHING"
	ProcessRunning   = "RUNNING"
	ProcessUnknown   = "UNKNOWN"
)

// Workflow stage identifiers.
const (
	// StageDiscussion precedes engine initialization and cannot be resumed as an execution stage.
	StageDiscussion   = "discussion"
	StageDesign       = "design"
	StageDesignReview = "design-review"
	StageDev          = "dev"
	StageReview       = "review"
	StageTest         = "test"
)

// StageOrder defines the canonical sequential order of workflow stages.
var StageOrder = []string{
	StageDesign,
	StageDesignReview,
	StageDev,
	StageReview,
	StageTest,
}

// Hashes tracks content hashes of task inputs and artifacts used for safe resume.
type Hashes struct {
	TaskSpec   string `json:"task_spec"`
	TestCmd    string `json:"test_cmd"`
	TestRule   string `json:"test_rule"`
	DecisionMD string `json:"decision_md"`
	DesignMD   string `json:"design_md"`
	GuidanceMD string `json:"guidance_md,omitempty"`
}

// ModelBinding records the probed and frozen model identity for a role.
type ModelBinding struct {
	Upstream       *string `json:"upstream,omitempty"`
	CLI            string  `json:"cli"`
	Version        string  `json:"version"`
	RequestedModel string  `json:"requested_model"`
	ActualModel    string  `json:"actual_model"`
	MetadataSource string  `json:"metadata_source"`
}

// ModelsInfo holds the frozen model identities for both workflow roles.
type ModelsInfo struct {
	Design       *ModelBinding `json:"design,omitempty"`
	DesignReview *ModelBinding `json:"design_review,omitempty"`
	Dev          *ModelBinding `json:"dev,omitempty"`
	Review       *ModelBinding `json:"review,omitempty"`
}

// ForStage also reads tasks created before design had independent bindings.
func (m ModelsInfo) ForStage(stage string) *ModelBinding {
	switch stage {
	case StageDesign:
		if m.Design != nil {
			return m.Design
		}
		return m.Dev
	case StageDesignReview:
		if m.DesignReview != nil {
			return m.DesignReview
		}
		return m.Review
	case StageDev:
		return m.Dev
	case StageReview:
		return m.Review
	default:
		return nil
	}
}

// ReviewEvidence binds a validated review report to its exact target hash and attempt ID.
type ReviewEvidence struct {
	AttemptID          string   `json:"attempt_id"`
	Version            int      `json:"version"`
	ReportPath         string   `json:"report_path"`
	TargetHash         string   `json:"target_hash"`
	ReviewerModel      string   `json:"reviewer_model"`
	Valid              bool     `json:"valid"`
	BlockingFindingIDs []string `json:"blocking_finding_ids,omitempty"`
}

// TestEvidence binds an engineering verification run to the exact checkpoint, command, and rule.
// ExecutedCount is a pointer without omitempty so unknown counts (e.g. custom test_evidence_regex
// without numeric extraction) serialize as null, distinct from an explicit 0 count.
type TestEvidence struct {
	AttemptID         string `json:"attempt_id"`
	Version           int    `json:"version"`
	CheckpointSHA     string `json:"checkpoint_sha"`
	TestCmdHash       string `json:"test_cmd_hash"`
	TestRuleHash      string `json:"test_rule_hash"`
	LogPath           string `json:"log_path"`
	RuleUsed          string `json:"rule_used"`
	ExitCode          int    `json:"exit_code"`
	Consistent        bool   `json:"consistent"`
	Passed            bool   `json:"passed"`
	ExecutedConfirmed bool   `json:"executed_confirmed"`
	ExecutedCount     *int   `json:"executed_count"`
}

// IsPassed reports whether the engineering verification succeeded cleanly:
// exit code must be 0, workspace consistency must hold, and Passed must be true.
func (t TestEvidence) IsPassed() bool {
	return t.ExitCode == 0 && t.Consistent && t.Passed
}

// IsExecutedConfirmed reports whether positive test execution is confirmed.
// A non-nil ExecutedCount <= 0 explicitly indicates zero executed tests and always returns false.
// A nil ExecutedCount indicates an unknown numeric count (e.g. custom test_evidence_regex match)
// and defers to ExecutedConfirmed.
func (t TestEvidence) IsExecutedConfirmed() bool {
	if !t.ExecutedConfirmed {
		return false
	}
	if t.ExecutedCount != nil && *t.ExecutedCount <= 0 {
		return false
	}
	return true
}

// PatchEvidence binds Tree SHA patch reconstruction verification to the current checkpoint.
type PatchEvidence struct {
	CheckpointSHA  string `json:"checkpoint_sha"`
	CheckpointTree string `json:"checkpoint_tree"`
	PatchPath      string `json:"patch_path"`
	SHA256         string `json:"sha256,omitempty"`
	Attempted      bool   `json:"attempted"`
	Verified       bool   `json:"verified"`
	Detail         string `json:"detail,omitempty"`
}

// DeliveryEvidence records a completed local merge-commit or local branch creation in orig_repo.
type DeliveryEvidence struct {
	Mode           string `json:"mode"` // "local_commit" | "local_branch"
	Branch         string `json:"branch"`
	CommitSHA      string `json:"commit_sha"`
	CommitMessage  string `json:"commit_message"`
	CheckpointTree string `json:"checkpoint_tree"`
	CommittedAt    string `json:"committed_at"`
}

// HookEvidence summarizes one external command and links to its full output.
type HookEvidence struct {
	Stage         string `json:"stage"`
	CheckpointSHA string `json:"checkpoint_sha,omitempty"`
	Name          string `json:"name"`
	ExitCode      int    `json:"exit_code"`
	DurationMS    int64  `json:"duration_ms"`
	TimedOut      bool   `json:"timed_out,omitempty"`
	Tampered      bool   `json:"tampered,omitempty"`
	Truncated     bool   `json:"truncated,omitempty"`
	LogPath       string `json:"log_path"`
	Warn          string `json:"warn,omitempty"`
}

// EvidenceState holds the active evidence bound to the current task snapshot.
type EvidenceState struct {
	DesignReview           *ReviewEvidence   `json:"design_review,omitempty"`
	CodeReview             *ReviewEvidence   `json:"code_review,omitempty"`
	PreContextHooks        []HookEvidence    `json:"pre_context_hooks,omitempty"`
	PreContextRenderedPath string            `json:"pre_context_rendered_path,omitempty"`
	PreReviewHooks         []HookEvidence    `json:"pre_review_hooks,omitempty"`
	Test                   *TestEvidence     `json:"test,omitempty"`
	Patch                  *PatchEvidence    `json:"patch,omitempty"`
	Delivery               *DeliveryEvidence `json:"delivery,omitempty"`
}

// IgnoredFinding records a user disposition bound to (stage, target_hash, report_attempt_id, finding_id).
type IgnoredFinding struct {
	Stage           string `json:"stage"`
	TargetHash      string `json:"target_hash"`
	ReportAttemptID string `json:"report_attempt_id"`
	FindingID       string `json:"finding_id"`
	Status          string `json:"status"`
	Reason          string `json:"reason"`
	DecidedAt       string `json:"decided_at"`
}

// StageRecord captures timing, outcome, and nullable usage metrics for a stage attempt.
// TokensUsed and CostUSD are pointers without omitempty so unknown metrics serialize as null, never 0.
type StageRecord struct {
	ReasonCode    string   `json:"reason_code,omitempty"`
	TransitionSeq int64    `json:"transition_seq"`
	AttemptID     string   `json:"attempt_id"`
	Version       int      `json:"version"`
	Stage         string   `json:"stage"`
	Result        string   `json:"result"`
	StartedAt     string   `json:"started_at"`
	FinishedAt    string   `json:"finished_at"`
	DurationMS    int64    `json:"duration_ms"`
	Provider      string   `json:"provider,omitempty"`
	Model         string   `json:"model,omitempty"`
	SessionID     string   `json:"session_id,omitempty"`
	TokensUsed    *int64   `json:"tokens_used"`
	CostUSD       *float64 `json:"cost_usd"`
	ReportPath    string   `json:"report_path,omitempty"`
	Summary       string   `json:"summary,omitempty"`
}

// TaskState is the sole authoritative state persisted atomically in state.json.
type DiscussionSource struct {
	RouteHash string `json:"route_hash,omitempty"`
	ID        string `json:"id"`
	Version   int    `json:"version"`
	Digest    string `json:"digest"`
}

type TaskState struct {
	DiscussionSource  *DiscussionSource `json:"discussion_source,omitempty"`
	TaskID            string            `json:"task_id"`
	Title             string            `json:"title,omitempty"`
	OrigRepo          string            `json:"orig_repo"`
	BaseSHA           string            `json:"base_sha"`
	Template          string            `json:"template"`
	EnableDesignStage bool              `json:"enable_design_stage"`
	PauseAfterDesign  bool              `json:"pause_after_design,omitempty"`
	ActiveDesignPath  string            `json:"active_design_path,omitempty"`
	HookEnv           map[string]string `json:"hook_env,omitempty"`

	TaskStatus    string `json:"task_status"`
	QualityStatus string `json:"quality_status"`
	CurrentStage  string `json:"current_stage"`
	Version       int    `json:"version"`
	TransitionSeq int64  `json:"transition_seq"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`

	ProcessState    string `json:"process_state"`
	ActivePID       int    `json:"active_pid"`
	ActivePGID      int    `json:"active_pgid"`
	ActiveAttemptID string `json:"active_attempt_id,omitempty"`
	ActiveBootID    string `json:"active_boot_id,omitempty"`
	ActiveStage     string `json:"active_stage,omitempty"`

	MaxRevisions          int `json:"max_revisions"`
	DesignRevisionCount   int `json:"design_revision_count"`
	CodeRevisionCount     int `json:"code_revision_count"`
	PendingDesignRevision int `json:"pending_design_revision,omitempty"`
	PendingCodeRevision   int `json:"pending_code_revision,omitempty"`
	MaxAgentCalls         int `json:"max_agent_calls"`
	AgentCallsUsed        int `json:"agent_calls_used"`

	CheckpointSHA      string `json:"checkpoint_sha,omitempty"`
	CheckpointTree     string `json:"checkpoint_tree,omitempty"`
	CandidateAvailable bool   `json:"candidate_available"`

	Hashes          Hashes           `json:"hashes"`
	Models          ModelsInfo       `json:"models"`
	CompletedStages map[string]bool  `json:"completed_stages"`
	Evidence        EvidenceState    `json:"evidence"`
	IgnoredFindings []IgnoredFinding `json:"ignored_findings"`
	StageHistory    []StageRecord    `json:"stage_history"`
}

// Event is a single JSONL notification/audit record appended to events.jsonl.
type Event struct {
	ReasonCode    string `json:"reason_code,omitempty"`
	TS            string `json:"ts"`
	TaskID        string `json:"task_id"`
	TransitionSeq int64  `json:"transition_seq"`
	Version       int    `json:"version"`
	Stage         string `json:"stage"`
	Event         string `json:"event"`
	Summary       string `json:"summary"`
	TaskStatus    string `json:"task_status"`
	QualityStatus string `json:"quality_status"`
}

// QualityEvidence summarizes snapshot-bound evidence required to compute quality_status.
type QualityEvidence struct {
	DesignRequired         bool
	DesignReviewValid      bool
	CodeReviewValid        bool
	OpenBlocking           int
	IgnoredBlocking        int
	TestsRan               bool
	TestsPassed            bool
	TestsExecutedConfirmed bool
	PatchAttempted         bool
	PatchVerified          bool
}

// StatePath returns the path to state.json inside taskDir.
func StatePath(taskDir string) string {
	return filepath.Join(taskDir, "state.json")
}

// EventsPath returns the path to events.jsonl inside taskDir.
func EventsPath(taskDir string) string {
	return filepath.Join(taskDir, "events.jsonl")
}

// Load reads and parses state.json from taskDir.
func Load(taskDir string) (TaskState, error) {
	data, err := os.ReadFile(StatePath(taskDir))
	if err != nil {
		return TaskState{}, fmt.Errorf("read state.json: %w", err)
	}
	var st TaskState
	if err := json.Unmarshal(data, &st); err != nil {
		return TaskState{}, fmt.Errorf("parse state.json: %w", err)
	}
	if st.CompletedStages == nil {
		st.CompletedStages = make(map[string]bool)
	}
	return st, nil
}

// SaveAtomic writes state.json via state.json.tmp -> Sync -> Close -> os.Rename.
func SaveAtomic(taskDir string, st TaskState) error {
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		return fmt.Errorf("create task dir %s: %w", taskDir, err)
	}
	if st.CompletedStages == nil {
		st.CompletedStages = make(map[string]bool)
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	data = append(data, '\n')

	finalPath := StatePath(taskDir)
	tmpPath := finalPath + ".tmp"

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("open temp state file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename temp state file: %w", err)
	}
	return nil
}

// AppendEvent appends a single-line JSON event to events.jsonl and syncs it to disk.
func AppendEvent(taskDir string, ev Event) error {
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		return fmt.Errorf("create task dir %s: %w", taskDir, err)
	}
	if ev.TS == "" {
		ev.TS = time.Now().Format(time.RFC3339)
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}
	line = append(line, '\n')

	f, err := os.OpenFile(EventsPath(taskDir), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open events.jsonl: %w", err)
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return fmt.Errorf("write events.jsonl: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync events.jsonl: %w", err)
	}
	return f.Close()
}

// LoadEvents reads all events from events.jsonl. If the file does not exist, it returns nil, nil.
func LoadEvents(taskDir string) ([]Event, error) {
	f, err := os.Open(EventsPath(taskDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open events.jsonl: %w", err)
	}
	defer f.Close()

	var events []Event
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		text := strings.TrimSpace(scanner.Text())
		if text == "" {
			continue
		}
		var ev Event
		if err := json.Unmarshal([]byte(text), &ev); err != nil {
			return nil, fmt.Errorf("parse events.jsonl line %d: %w", lineNo, err)
		}
		events = append(events, ev)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read events.jsonl: %w", err)
	}
	return events, nil
}

// ReadEventsSince returns the valid events in taskDir/events.jsonl with TransitionSeq > afterSeq.
//   - If the file does not exist, it returns nil, nil.
//   - If the final line has not yet been terminated by a newline and JSON decoding hits
//     io.ErrUnexpectedEOF (a concurrent half-line write or a crash-truncated tail), that
//     unfinished trailing line is silently skipped rather than treated as corruption.
//   - Any corruption in a middle line returns a parse error.
//   - Events are de-duplicated by TransitionSeq and returned in ascending TransitionSeq order.
//
// Filtering by afterSeq (rather than a byte offset) keeps the stream monotonic even when
// ReconcileEvents atomically rewrites events.jsonl and replaces its inode.
func ReadEventsSince(taskDir string, afterSeq int64) ([]Event, error) {
	events, _, _, _, err := readEventsForReconcile(taskDir)
	if err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, nil
	}
	filtered := make([]Event, 0, len(events))
	for _, ev := range events {
		if ev.TransitionSeq > afterSeq {
			filtered = append(filtered, ev)
		}
	}
	return dedupeAndSortEvents(filtered), nil
}

// dedupeAndSortEvents drops duplicate TransitionSeq values (keeping the first seen) and
// returns events in ascending TransitionSeq order.
func dedupeAndSortEvents(events []Event) []Event {
	if len(events) == 0 {
		return events
	}
	seen := make(map[int64]struct{}, len(events))
	out := make([]Event, 0, len(events))
	for _, ev := range events {
		if _, ok := seen[ev.TransitionSeq]; ok {
			continue
		}
		seen[ev.TransitionSeq] = struct{}{}
		out = append(out, ev)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].TransitionSeq < out[j].TransitionSeq })
	return out
}

// ReconcileEvents ensures events.jsonl is clean and has caught up to st.TransitionSeq.
// If the process crashed mid-write leaving an incomplete trailing JSON line in events.jsonl,
// ReconcileEvents preserves all preceding valid records, drops the truncated trailing line
// atomically, and then appends a single state_reconciled event if maxSeq < st.TransitionSeq.
// Any corrupted record before the final non-empty line still returns an error.
// Calling ReconcileEvents repeatedly is idempotent (deduplicated by TransitionSeq).
func ReconcileEvents(taskDir string, st TaskState) (bool, error) {
	events, validLines, truncatedTail, needsRewrite, err := readEventsForReconcile(taskDir)
	if err != nil {
		return false, err
	}

	if truncatedTail || needsRewrite {
		if err := rewriteEventsAtomic(taskDir, validLines); err != nil {
			return false, err
		}
	}

	var maxSeq int64
	for _, ev := range events {
		if ev.TransitionSeq > maxSeq {
			maxSeq = ev.TransitionSeq
		}
	}

	if st.TransitionSeq > 0 && maxSeq < st.TransitionSeq {
		ev := Event{
			TS:            time.Now().Format(time.RFC3339),
			TaskID:        st.TaskID,
			TransitionSeq: st.TransitionSeq,
			Version:       st.Version,
			Stage:         st.CurrentStage,
			Event:         "state_reconciled",
			ReasonCode:    ReasonStateReconciled,
			Summary:       fmt.Sprintf("reconciled missing event for transition_seq=%d (task_status=%s)", st.TransitionSeq, st.TaskStatus),
			TaskStatus:    st.TaskStatus,
			QualityStatus: st.QualityStatus,
		}
		if err := AppendEvent(taskDir, ev); err != nil {
			return false, err
		}
		return true, nil
	}

	return truncatedTail, nil
}

type numberedLine struct {
	lineNo     int
	text       string
	hasNewline bool
}

func readEventsForReconcile(taskDir string) (events []Event, validLines []string, truncatedTail bool, needsRewrite bool, err error) {
	data, readErr := os.ReadFile(EventsPath(taskDir))
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			return nil, nil, false, false, nil
		}
		return nil, nil, false, false, fmt.Errorf("read events.jsonl: %w", readErr)
	}
	if len(data) == 0 {
		return nil, nil, false, false, nil
	}

	normalized := strings.ReplaceAll(string(data), "\r\n", "\n")
	rawLines := strings.Split(normalized, "\n")
	var nonEmpty []numberedLine
	for i, l := range rawLines {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			continue
		}
		// All lines except the final slice element were terminated by '\n'.
		hasNL := i < len(rawLines)-1
		nonEmpty = append(nonEmpty, numberedLine{
			lineNo:     i + 1,
			text:       trimmed,
			hasNewline: hasNL,
		})
	}

	for idx, nl := range nonEmpty {
		var ev Event
		if uerr := decodeEventLine(nl.text, &ev); uerr != nil {
			// Only treat an unterminated final line whose JSON decode hits io.ErrUnexpectedEOF
			// as a crash-truncated write. All other syntax, trailing-token, or type errors
			// must preserve the original audit log untouched and fail with an error.
			if idx == len(nonEmpty)-1 && !nl.hasNewline && errors.Is(uerr, io.ErrUnexpectedEOF) {
				truncatedTail = true
				break
			}
			return nil, nil, false, false, fmt.Errorf("parse events.jsonl line %d: %w", nl.lineNo, uerr)
		}
		events = append(events, ev)
		validLines = append(validLines, nl.text)
	}

	if !truncatedTail && len(data) > 0 && data[len(data)-1] != '\n' {
		needsRewrite = true
	}
	return events, validLines, truncatedTail, needsRewrite, nil
}

func decodeEventLine(line string, ev *Event) error {
	dec := json.NewDecoder(strings.NewReader(line))
	if err := dec.Decode(ev); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON value on event line")
		}
		// Any trailing syntax/truncation error after a complete JSON object is corruption,
		// not a single truncated write of the current line (wrap without exposing ErrUnexpectedEOF).
		return fmt.Errorf("unexpected trailing content after JSON object: %v", err)
	}
	return nil
}

func rewriteEventsAtomic(taskDir string, validLines []string) error {
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		return fmt.Errorf("create task dir %s: %w", taskDir, err)
	}
	var sb strings.Builder
	for _, l := range validLines {
		sb.WriteString(l)
		sb.WriteByte('\n')
	}

	finalPath := EventsPath(taskDir)
	tmpPath := finalPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("open temp events file: %w", err)
	}
	if _, err := f.WriteString(sb.String()); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp events file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sync temp events file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp events file: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename temp events file: %w", err)
	}
	return nil
}

// SHA256Bytes returns the lowercase hex SHA-256 digest of data.
func SHA256Bytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// SHA256String returns the lowercase hex SHA-256 digest of s.
func SHA256String(s string) string {
	return SHA256Bytes([]byte(s))
}

// SHA256File reads path and returns its lowercase hex SHA-256 digest.
func SHA256File(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("hash file %s: %w", path, err)
	}
	return SHA256Bytes(data), nil
}

// HashOptionalFile returns the SHA-256 of path, or "" if the file does not exist.
func HashOptionalFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("hash optional file %s: %w", path, err)
	}
	return SHA256Bytes(data), nil
}

// HashTaskSpec computes the SHA-256 of task.md excluding the "## Verification Command" section,
// so editing only the verification command does not invalidate upstream design/dev/review stages.
func HashTaskSpec(taskMDPath string) (string, error) {
	data, err := os.ReadFile(taskMDPath)
	if err != nil {
		return "", fmt.Errorf("read task.md %s: %w", taskMDPath, err)
	}
	specText, _ := splitTaskMarkdown(string(data))
	return SHA256String(specText), nil
}

// ExtractTestCmd extracts the verification command from the "## Verification Command" section of task.md.
func ExtractTestCmd(taskMDPath string) (string, error) {
	data, err := os.ReadFile(taskMDPath)
	if err != nil {
		return "", fmt.Errorf("read task.md %s: %w", taskMDPath, err)
	}
	_, cmdText := splitTaskMarkdown(string(data))
	return cmdText, nil
}

// splitTaskMarkdown splits task.md into (specWithoutVerificationSection, extractedVerificationCommand).
func splitTaskMarkdown(content string) (string, string) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	var specLines []string
	var verifySectionLines []string

	inVerifySection := false
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		// Track fenced code blocks so headings inside code blocks are not treated as sections.
		if fc, fl, ok := parseFenceLine(trimmed); ok {
			if !inFence {
				inFence = true
				fenceChar = fc
				fenceLen = fl
			} else if fc == fenceChar && fl >= fenceLen && strings.TrimSpace(trimmed[fl:]) == "" {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
			if inVerifySection {
				verifySectionLines = append(verifySectionLines, line)
			} else {
				specLines = append(specLines, line)
			}
			continue
		}

		if !inFence {
			if isVerificationHeading(trimmed) {
				inVerifySection = true
				continue
			}
			if inVerifySection && isLevel1Or2Heading(trimmed) {
				inVerifySection = false
			}
		}

		if inVerifySection {
			verifySectionLines = append(verifySectionLines, line)
		} else {
			specLines = append(specLines, line)
		}
	}

	specText := strings.TrimSpace(strings.Join(specLines, "\n"))
	testCmd := extractCommandFromSection(verifySectionLines)
	return specText, testCmd
}

func parseFenceLine(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	return ch, n, true
}

func isVerificationHeading(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "##") {
		return false
	}
	// Must be level 2 ("## "), not level 3 ("### ").
	if len(trimmed) < 3 || trimmed[2] != ' ' {
		return false
	}
	title := strings.TrimSpace(strings.TrimRight(trimmed[3:], "#"))
	return strings.EqualFold(title, "Verification Command")
}

func isLevel1Or2Heading(trimmed string) bool {
	if strings.HasPrefix(trimmed, "# ") {
		return true
	}
	if strings.HasPrefix(trimmed, "## ") {
		return true
	}
	return false
}

func extractCommandFromSection(lines []string) string {
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	var fencedLines []string
	foundFence := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if fc, fl, ok := parseFenceLine(trimmed); ok {
			if !inFence {
				inFence = true
				fenceChar = fc
				fenceLen = fl
				foundFence = true
				continue
			}
			if fc == fenceChar && fl >= fenceLen && strings.TrimSpace(trimmed[fl:]) == "" {
				break
			}
		}
		if inFence {
			fencedLines = append(fencedLines, line)
		}
	}

	if foundFence {
		return strings.TrimSpace(strings.Join(fencedLines, "\n"))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// StageIndex returns the 0-based order index of stage, or -1 if unknown.
func StageIndex(stage string) int {
	for i, s := range StageOrder {
		if s == stage {
			return i
		}
	}
	return -1
}

// IsValidStage reports whether stage is a recognized workflow stage name.
func IsValidStage(stage string) bool {
	return StageIndex(stage) >= 0
}

// RequiredStages returns the ordered list of stages required for this task.
func (st TaskState) RequiredStages() []string {
	if st.EnableDesignStage {
		return []string{StageDesign, StageDesignReview, StageDev, StageReview, StageTest}
	}
	return []string{StageDev, StageReview, StageTest}
}

// IsStageValidlyCompleted reports whether stage is recorded as validly completed.
func (st TaskState) IsStageValidlyCompleted(stage string) bool {
	if st.CompletedStages == nil {
		return false
	}
	return st.CompletedStages[stage]
}

// InvalidateFromStage clears CompletedStages and bound evidence from stage onward.
func (st *TaskState) InvalidateFromStage(stage string) {
	idx := StageIndex(stage)
	if idx < 0 {
		return
	}
	if stage == st.RequiredStages()[0] {
		st.Evidence.PreContextHooks = nil
		st.Evidence.PreContextRenderedPath = ""
	}
	if st.CompletedStages == nil {
		st.CompletedStages = make(map[string]bool)
	}
	for i := idx; i < len(StageOrder); i++ {
		s := StageOrder[i]
		delete(st.CompletedStages, s)
		switch s {
		case StageDesignReview:
			st.Evidence.DesignReview = nil
		case StageReview:
			st.Evidence.CodeReview = nil
			st.Evidence.PreReviewHooks = nil
		case StageTest:
			st.Evidence.Test = nil
		}
	}
	// Re-executing upstream stages (before test) invalidates the current patch verification.
	// Re-running only StageTest preserves existing patch evidence bound to the unchanged checkpoint
	// (per task-state-recovery rule idle-test-cmd).
	if stage != StageTest {
		st.Evidence.Patch = nil
		st.Evidence.Delivery = nil
	}
}

// FirstUnfinishedStage returns the earliest required stage not yet validly completed,
// or "" if all required stages are completed.
func FirstUnfinishedStage(st TaskState) string {
	for _, s := range st.RequiredStages() {
		if !st.IsStageValidlyCompleted(s) {
			return s
		}
	}
	return ""
}

// ComputeEarliestRequiredStage returns the earlier of:
//  1. the first unfinished required stage, and
//  2. the earliest stage invalidated by input/artifact/code changes.
//
// Returns "" when all required stages are completed and no inputs changed.
func ComputeEarliestRequiredStage(st TaskState, cur Hashes, repoDirty bool) string {
	earliest := FirstUnfinishedStage(st)
	pickEarlier := func(stage string) {
		if earliest == "" || StageIndex(stage) < StageIndex(earliest) {
			earliest = stage
		}
	}

	if cur.TaskSpec != st.Hashes.TaskSpec || cur.DecisionMD != st.Hashes.DecisionMD {
		if st.EnableDesignStage {
			pickEarlier(StageDesign)
		} else {
			pickEarlier(StageDev)
		}
	}
	if st.EnableDesignStage && cur.DesignMD != st.Hashes.DesignMD {
		pickEarlier(StageDesignReview)
	}
	if cur.GuidanceMD != st.Hashes.GuidanceMD {
		pickEarlier(StageDev)
	}
	if repoDirty {
		pickEarlier(StageReview)
	}
	if cur.TestCmd != st.Hashes.TestCmd || cur.TestRule != st.Hashes.TestRule {
		pickEarlier(StageTest)
	}
	return earliest
}

// ValidateResumeFrom checks whether a user-requested --from stage is permitted given requiredStage.
// Skipping ahead past requiredStage is rejected; jumping earlier is allowed when valid for the template.
func ValidateResumeFrom(st TaskState, requiredStage, requestedFrom string) error {
	if requestedFrom == "" {
		return nil
	}
	if !IsValidStage(requestedFrom) {
		return fmt.Errorf("unknown stage %q (valid: %s)", requestedFrom, strings.Join(st.RequiredStages(), ", "))
	}
	if !st.EnableDesignStage && (requestedFrom == StageDesign || requestedFrom == StageDesignReview) {
		return fmt.Errorf("stage %q is not enabled for this task (design stage disabled)", requestedFrom)
	}
	if requiredStage != "" && StageIndex(requestedFrom) > StageIndex(requiredStage) {
		return fmt.Errorf("cannot resume from %q: earliest required stage is %q", requestedFrom, requiredStage)
	}
	return nil
}

// HasIgnoredFinding checks whether the exact (stage, targetHash, reportAttemptID, findingID) tuple is ignored.
func (st TaskState) HasIgnoredFinding(stage, targetHash, reportAttemptID, findingID string) bool {
	for _, ig := range st.IgnoredFindings {
		if ig.Stage == stage &&
			ig.TargetHash == targetHash &&
			ig.ReportAttemptID == reportAttemptID &&
			ig.FindingID == findingID &&
			ig.Status == "IGNORED" {
			return true
		}
	}
	return false
}

// QualityEvidence derives snapshot-bound QualityEvidence from TaskState.
func (st TaskState) QualityEvidence() QualityEvidence {
	ev := QualityEvidence{
		DesignRequired: st.EnableDesignStage,
	}

	if st.EnableDesignStage && st.Evidence.DesignReview != nil {
		dr := st.Evidence.DesignReview
		if dr.Valid && st.Hashes.DesignMD != "" && dr.TargetHash == st.Hashes.DesignMD {
			ev.DesignReviewValid = true
			for _, id := range dr.BlockingFindingIDs {
				if st.HasIgnoredFinding(StageDesignReview, dr.TargetHash, dr.AttemptID, id) {
					ev.IgnoredBlocking++
				} else {
					ev.OpenBlocking++
				}
			}
		}
	}

	if st.Evidence.CodeReview != nil {
		cr := st.Evidence.CodeReview
		if cr.Valid && st.CheckpointSHA != "" && cr.TargetHash == st.CheckpointSHA {
			ev.CodeReviewValid = true
			for _, id := range cr.BlockingFindingIDs {
				if st.HasIgnoredFinding(StageReview, cr.TargetHash, cr.AttemptID, id) {
					ev.IgnoredBlocking++
				} else {
					ev.OpenBlocking++
				}
			}
		}
	}

	if st.Evidence.Test != nil {
		t := st.Evidence.Test
		if st.CheckpointSHA != "" &&
			t.CheckpointSHA == st.CheckpointSHA &&
			t.TestCmdHash == st.Hashes.TestCmd &&
			t.TestRuleHash == st.Hashes.TestRule {
			ev.TestsRan = true
			ev.TestsPassed = t.IsPassed()
			ev.TestsExecutedConfirmed = t.IsExecutedConfirmed()
		}
	}

	if st.Evidence.Patch != nil {
		p := st.Evidence.Patch
		if st.CheckpointSHA != "" &&
			st.CheckpointTree != "" &&
			p.CheckpointSHA == st.CheckpointSHA &&
			p.CheckpointTree == st.CheckpointTree &&
			p.Attempted {
			ev.PatchAttempted = true
			ev.PatchVerified = p.Verified
		}
	}

	return ev
}

// ComputeQualityStatus determines quality_status purely from snapshot-bound QualityEvidence.
// Matches docs/TECH_DESIGN.md §5.4 and docs/PRD.md §5.1.
func ComputeQualityStatus(ev QualityEvidence) string {
	if (ev.PatchAttempted && !ev.PatchVerified) || (ev.TestsRan && (!ev.TestsPassed || !ev.TestsExecutedConfirmed)) {
		return QualityFailed
	}
	if !ev.PatchAttempted || !ev.TestsRan || !ev.CodeReviewValid || (ev.DesignRequired && !ev.DesignReviewValid) {
		return QualityPending
	}
	if ev.OpenBlocking > 0 {
		return QualityFailed
	}
	if ev.IgnoredBlocking > 0 {
		return QualityAcceptedWithRisks
	}
	return QualityPassed
}

// NormalizeTitle cleans an explicit task title or derives one from the first non-empty line of goal.
func NormalizeTitle(explicit, goal string) string {
	const maxExplicitRunes = 60
	const maxDerivedRunes = 40
	if cleaned := cleanSingleLine(explicit); cleaned != "" {
		return truncateTitleRunes(cleaned, maxExplicitRunes)
	}
	for _, rawLine := range strings.Split(strings.ReplaceAll(goal, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		line = strings.TrimLeft(line, "#-*•> ")
		line = cleanSingleLine(line)
		if line != "" {
			return truncateTitleRunes(line, maxDerivedRunes)
		}
	}
	return ""
}

func cleanSingleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateTitleRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}
