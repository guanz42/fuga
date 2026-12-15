package serve

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"fuga/internal/state"
)

// ActivityPulse summarizes sanitized live execution telemetry for an actively running stage.
// It never exposes raw model output, source snippets, or secrets to IM cards.
type ActivityPulse struct {
	Stage      string `json:"stage"`
	ElapsedSec int64  `json:"elapsed_sec"`
	Activity   string `json:"activity"`
	ToolCalls  int    `json:"tool_calls"`
	UpdatedAt  string `json:"updated_at,omitempty"`
}

const (
	pulseMinInterval = 20 * time.Second
	pulseReadLimit   = 256 * 1024
)

// ReadActivityPulse extracts sanitized execution activity from the latest attempt stream
// of an actively running task. Returns nil when the task is not actively executing a stage.
func ReadActivityPulse(taskDir string, st state.TaskState, now time.Time) *ActivityPulse {
	if st.TaskStatus != state.TaskRunning {
		return nil
	}
	stage := st.ActiveStage
	if stage == "" {
		stage = st.CurrentStage
	}
	if stage == "" {
		return nil
	}
	pulse := &ActivityPulse{
		Stage:    stage,
		Activity: defaultStageActivity(stage),
	}
	if started, err := time.Parse(time.RFC3339, st.UpdatedAt); err == nil && !now.Before(started) {
		pulse.ElapsedSec = int64(now.Sub(started).Seconds())
	}
	if stage == state.StageTest {
		pulse.Activity = "正在执行本地验证命令"
		pulse.UpdatedAt = now.Format(time.RFC3339)
		return pulse
	}
	streamPath := latestAttemptStreamPath(taskDir, st)
	if streamPath == "" {
		return pulse
	}
	raw, err := readTailBounded(streamPath, pulseReadLimit)
	if err != nil || len(raw) == 0 {
		return pulse
	}
	if info, serr := os.Stat(streamPath); serr == nil {
		pulse.UpdatedAt = info.ModTime().Format(time.RFC3339)
	}
	var toolCalls int
	var lastActivity string
	var firstTS time.Time
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev struct {
			Kind   string `json:"kind"`
			Type   string `json:"type"`
			Tool   string `json:"tool"`
			Name   string `json:"name"`
			TS     string `json:"ts"`
			Method string `json:"method"`
		}
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		if firstTS.IsZero() && ev.TS != "" {
			if parsed, err := time.Parse(time.RFC3339, ev.TS); err == nil {
				firstTS = parsed
			}
		}
		kind := strings.ToLower(strings.TrimSpace(ev.Kind + " " + ev.Type + " " + ev.Method))
		tool := strings.ToLower(strings.TrimSpace(ev.Tool + " " + ev.Name))
		switch {
		case strings.Contains(kind, "tool") || tool != "":
			toolCalls++
			lastActivity = classifyToolActivity(tool)
		case strings.Contains(kind, "think") || strings.Contains(kind, "reason"):
			lastActivity = "正在推演方案与边界"
		case strings.Contains(kind, "text") || strings.Contains(kind, "message") || strings.Contains(kind, "delta"):
			lastActivity = "正在整理阶段产物"
		}
	}
	if !firstTS.IsZero() && !now.Before(firstTS) {
		if sec := int64(now.Sub(firstTS).Seconds()); sec > pulse.ElapsedSec {
			pulse.ElapsedSec = sec
		}
	}
	pulse.ToolCalls = toolCalls
	if lastActivity != "" {
		pulse.Activity = lastActivity
	}
	return pulse
}

func defaultStageActivity(stage string) string {
	switch stage {
	case state.StageDesign:
		return "正在分析代码并起草设计方案"
	case state.StageDesignReview:
		return "正在独立审阅设计契约与风险"
	case state.StageDev:
		return "正在编写代码与自测"
	case state.StageReview:
		return "正在独立审查代码变更"
	case state.StageTest:
		return "正在执行本地验证命令"
	default:
		return "正在执行中"
	}
}

func classifyToolActivity(tool string) string {
	switch {
	case strings.Contains(tool, "edit") || strings.Contains(tool, "write") || strings.Contains(tool, "patch"):
		return "正在编辑仓库文件"
	case strings.Contains(tool, "bash") || strings.Contains(tool, "shell") || strings.Contains(tool, "command") || strings.Contains(tool, "exec"):
		return "正在执行检查或测试命令"
	case strings.Contains(tool, "read") || strings.Contains(tool, "grep") || strings.Contains(tool, "search") || strings.Contains(tool, "glob") || strings.Contains(tool, "find"):
		return "正在检索与阅读代码"
	default:
		return "正在调用工具处理任务"
	}
}

func latestAttemptStreamPath(taskDir string, st state.TaskState) string {
	if st.ActiveAttemptID != "" && safeTaskIDRe.MatchString(st.ActiveAttemptID) {
		if p, err := resolveAttemptStreamPath(taskDir, st.ActiveAttemptID); err == nil {
			return p
		}
	}
	version := st.Version
	if version <= 0 {
		version = 1
	}
	attemptsDir := filepath.Join(taskDir, "v"+strconv.Itoa(version), "attempts")
	entries, err := os.ReadDir(attemptsDir)
	if err != nil || len(entries) == 0 {
		return ""
	}
	var latestPath string
	var latestMod time.Time
	for _, e := range entries {
		if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		p := filepath.Join(attemptsDir, e.Name(), "stream.jsonl")
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if info.ModTime().After(latestMod) {
			latestMod = info.ModTime()
			latestPath = p
		}
	}
	return latestPath
}

func readTailBounded(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, os.ErrNotExist
	}
	size := info.Size()
	if size <= maxBytes {
		return os.ReadFile(path)
	}
	if _, err := f.Seek(size-maxBytes, 0); err != nil {
		return nil, err
	}
	buf := make([]byte, maxBytes)
	n, err := f.Read(buf)
	if err != nil && n == 0 {
		return nil, err
	}
	buf = buf[:n]
	if idx := bytes.IndexByte(buf, '\n'); idx >= 0 && idx+1 < len(buf) {
		buf = buf[idx+1:]
	}
	return buf, nil
}
