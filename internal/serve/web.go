package serve

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"

	"fuga/internal/presentation"
	"fuga/internal/state"
)

//go:embed web/*.html web/*.js web/*.css web/*.svg
var webFS embed.FS

// consoleTemplates holds the parsed SSR templates (layout + index/new/detail/login partials).
type consoleTemplates struct {
	tpl *template.Template
}

type indexView struct {
	Page          string
	Tasks         []TaskSummary
	DecisionCount int
	RunningCount  int
	ReadyCount    int
	ShowLogout    bool
	CSRFToken     string
}

type newView struct {
	Page       string
	ShowLogout bool
	CSRFToken  string
}

type detailView struct {
	Page               string
	Detail             TaskDetail
	ActiveJob          bool
	CSRFToken          string
	ActionsEnabled     bool
	ShowLogout         bool
	I18n               string
	Test               *state.TestEvidence
	Patch              *state.PatchEvidence
	CanDeliver         bool
	IsDesignPause      bool
	IsTestFailedPause  bool
	IsReviewBlocked    bool
}

type loginView struct {
	Page       string
	Next       string
	CSRFToken  string
	Error      string
	ShowLogout bool
}

func taskActionVerdict(t TaskSummary) string {
	if t.Corrupt {
		return "状态异常"
	}
	if t.Discussion != nil {
		if t.Discussion.Phase == discussionReady {
			return "待确认需求草稿"
		}
		if t.Discussion.Phase == "BLOCKED" {
			return "草稿梳理受阻"
		}
		return "需求梳理中"
	}
	if t.IsDesignPause {
		return "待审阅设计稿"
	}
	if t.TaskStatus == state.TaskWaitingUser {
		if t.OpenBlockingCount > 0 {
			return fmt.Sprintf("%d 项评审阻塞待拍板", t.OpenBlockingCount)
		}
		if t.QualityStatus == state.QualityFailed {
			return "验证未通过 · 待修复"
		}
		return "待人工决策"
	}
	if t.TaskStatus == state.TaskCompleted {
		if t.DeliveryBranch != "" {
			return "已本地提交"
		}
		if t.CandidateAvailable {
			return "待审阅合入"
		}
	}
	if t.TaskStatus == state.TaskFailed {
		return "已终止或失败"
	}
	return ""
}

func newConsoleTemplates() (*consoleTemplates, error) {
	funcs := template.FuncMap{
		"discussionPhase": presentation.DiscussionPhaseLabel,
		"taskStatus":      presentation.TaskStatusLabel,
		"qualityStatus":   presentation.QualityStatusLabel,
		"processState":    presentation.ProcessStateLabel,
		"stage":           presentation.StageLabel,
		"severity":        presentation.SeverityLabel,
		"disposition":     presentation.DispositionLabel,
		"yesNo":           presentation.YesNo,
		"taskVerdict":     taskActionVerdict,
		"needsAction": func(t TaskSummary) bool {
			if t.Corrupt {
				return false
			}
			if t.TaskStatus == state.TaskWaitingUser {
				return true
			}
			return t.TaskStatus == state.TaskCompleted && t.CandidateAvailable && t.DeliveryBranch == ""
		},
		"shortSHA": func(s string) string {
			if len(s) > 10 {
				return s[:10]
			}
			return s
		},
		"execCount": func(n *int) string {
			if n == nil {
				return "unknown"
			}
			return itoa(int64(*n))
		},
	}
	tpl, err := template.New("layout.html").Funcs(funcs).ParseFS(
		webFS,
		"web/layout.html",
		"web/index.html",
		"web/new.html",
		"web/detail.html",
		"web/login.html",
	)
	if err != nil {
		return nil, err
	}
	return &consoleTemplates{tpl: tpl}, nil
}

func (c *consoleTemplates) renderIndex(w http.ResponseWriter, tasks []TaskSummary, csrfToken string, showLogout bool) {
	var buf bytes.Buffer
	var decCount, runCount, readyCount int
	for _, t := range tasks {
		if t.Corrupt {
			continue
		}
		switch {
		case t.TaskStatus == state.TaskWaitingUser:
			decCount++
		case t.TaskStatus == state.TaskRunning:
			runCount++
		case t.TaskStatus == state.TaskCompleted && t.CandidateAvailable && t.DeliveryBranch == "":
			readyCount++
		}
	}
	view := indexView{
		Page:          "index",
		Tasks:         tasks,
		DecisionCount: decCount,
		RunningCount:  runCount,
		ReadyCount:    readyCount,
		CSRFToken:     csrfToken,
		ShowLogout:    showLogout,
	}
	if err := c.tpl.ExecuteTemplate(&buf, "layout.html", view); err != nil {
		http.Error(w, "页面加载失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

func (c *consoleTemplates) renderNew(w http.ResponseWriter, csrfToken string, showLogout bool) {
	var buf bytes.Buffer
	view := newView{
		Page:       "new",
		CSRFToken:  csrfToken,
		ShowLogout: showLogout,
	}
	if err := c.tpl.ExecuteTemplate(&buf, "layout.html", view); err != nil {
		http.Error(w, "页面加载失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

func (c *consoleTemplates) renderDetail(w http.ResponseWriter, detail TaskDetail, csrfToken string, actionsEnabled, showLogout bool) {
	var buf bytes.Buffer
	labels, err := json.Marshal(consoleI18n{
		Labels:       presentation.BrowserLabels(),
		ActionErrors: actionErrors,
		HTTP:         actionHTTP,
		Messages: map[string]string{
			"rawDetails": "原始详情", "unrecorded": "未记录",
			"taskStatus": "任务状态", "qualityStatus": "质量结论",
			"resume": "已受理恢复任务", "ignore": "已忽略评审问题",
			"export": "候选已导出", "patch": "补丁", "delivery": "交付报告",
			"commit": "已完成本地提交（未 push）", "cancel": "已发送中止请求", "decision": "已提交设计意见并启动重写",
			"steer":  "已写入人工指引并交回开发修复",
			"failed": "操作失败，请稍后重试。", "network": "请求失败，请检查网络连接后重试。",
			"invalidResponse": "收到无效的操作响应，请刷新任务状态确认结果。",
		},
	})
	if err != nil {
		http.Error(w, "页面加载失败", http.StatusInternalServerError)
		return
	}
	st := detail.State
	canDeliver := !detail.ActiveJob &&
		(st.ProcessState == "" || st.ProcessState == state.ProcessIdle) &&
		st.CandidateAvailable && st.CheckpointSHA != "" &&
		st.TaskStatus == state.TaskCompleted &&
		(st.QualityStatus == state.QualityPassed || st.QualityStatus == state.QualityAcceptedWithRisks)
	isDesignPause := detail.IsDesignPause || (st.PauseAfterDesign && st.TaskStatus == state.TaskWaitingUser &&
		st.IsStageValidlyCompleted(state.StageDesignReview) && !st.IsStageValidlyCompleted(state.StageDev))
	isReviewBlocked := !isDesignPause && st.TaskStatus == state.TaskWaitingUser && len(detail.OpenBlockingItems()) > 0
	isTestFailedPause := !isDesignPause && !isReviewBlocked &&
		(st.TaskStatus == state.TaskWaitingUser || st.TaskStatus == state.TaskFailed) &&
		st.Evidence.Test != nil && !st.Evidence.Test.IsPassed()

	view := detailView{
		Page:              "detail",
		Detail:            detail,
		ActiveJob:         detail.ActiveJob,
		CSRFToken:         csrfToken,
		ActionsEnabled:    actionsEnabled,
		ShowLogout:        showLogout,
		I18n:              string(labels),
		CanDeliver:        canDeliver,
		IsDesignPause:     isDesignPause,
		IsReviewBlocked:   isReviewBlocked,
		IsTestFailedPause: isTestFailedPause,
	}
	evidence := st.QualityEvidence()
	if evidence.TestsRan {
		view.Test = st.Evidence.Test
	}
	if evidence.PatchAttempted {
		view.Patch = st.Evidence.Patch
	}
	if err := c.tpl.ExecuteTemplate(&buf, "layout.html", view); err != nil {
		http.Error(w, "页面加载失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

func (c *consoleTemplates) renderLogin(w http.ResponseWriter, status int, nextPath, csrfToken, errMsg string) {
	var buf bytes.Buffer
	view := loginView{
		Page:      "login",
		Next:      nextPath,
		CSRFToken: csrfToken,
		Error:     errMsg,
	}
	if err := c.tpl.ExecuteTemplate(&buf, "layout.html", view); err != nil {
		http.Error(w, "页面加载失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	manifest := map[string]any{
		"name":             "Fuga · 移动交付工作台",
		"short_name":       "Fuga",
		"description":      "多声部协作，一人定音 · 本地受控移动研发工作台",
		"start_url":        "/",
		"scope":            "/",
		"display":          "standalone",
		"orientation":      "portrait-primary",
		"background_color": "#0E1015",
		"theme_color":      "#0E1015",
		"icons": []map[string]string{
			{
				"src":     "/static/icon.svg",
				"sizes":   "any",
				"type":    "image/svg+xml",
				"purpose": "any maskable",
			},
		},
	}
	w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_ = json.NewEncoder(w).Encode(manifest)
}

// staticHandler serves only the embedded CSS, JS, and SVG assets under /static/.
func staticHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var file, ct string
		switch r.URL.Path {
		case "/static/console.js":
			file, ct = "web/console.js", "application/javascript; charset=utf-8"
		case "/static/studio.js":
			file, ct = "web/studio.js", "application/javascript; charset=utf-8"
		case "/static/app.css":
			file, ct = "web/app.css", "text/css; charset=utf-8"
		case "/static/icon.svg":
			file, ct = "web/icon.svg", "image/svg+xml"
		default:
			http.NotFound(w, r)
			return
		}
		data, err := webFS.ReadFile(file)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
	})
}

func eventID(ev state.Event) string { return itoa(ev.TransitionSeq) }
