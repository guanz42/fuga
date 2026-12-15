package serve

import (
	"bytes"
	"embed"
	"encoding/json"
	"html/template"
	"net/http"

	"fuga/internal/presentation"
	"fuga/internal/state"
)

//go:embed web/*.html web/*.js web/*.css
var webFS embed.FS

// consoleTemplates holds the parsed SSR templates (layout + index/detail/login partials).
type consoleTemplates struct {
	tpl *template.Template
}

type indexView struct {
	Page       string
	Tasks      []TaskSummary
	ShowLogout bool
	CSRFToken  string
}

type detailView struct {
	Page           string
	Detail         TaskDetail
	ActiveJob      bool
	CSRFToken      string
	ActionsEnabled bool
	ShowLogout     bool
	I18n           string
	Test           *state.TestEvidence
	Patch          *state.PatchEvidence
	CanDeliver     bool
	IsDesignPause  bool
}

type loginView struct {
	Page       string
	Next       string
	CSRFToken  string
	Error      string
	ShowLogout bool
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
	tpl, err := template.New("layout.html").Funcs(funcs).ParseFS(webFS, "web/layout.html", "web/index.html", "web/detail.html", "web/login.html")
	if err != nil {
		return nil, err
	}
	return &consoleTemplates{tpl: tpl}, nil
}

func (c *consoleTemplates) renderIndex(w http.ResponseWriter, tasks []TaskSummary, csrfToken string, showLogout bool) {
	var buf bytes.Buffer
	view := indexView{
		Page:       "index",
		Tasks:      tasks,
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
	isDesignPause := st.PauseAfterDesign && st.TaskStatus == state.TaskWaitingUser &&
		st.IsStageValidlyCompleted(state.StageDesignReview) && !st.IsStageValidlyCompleted(state.StageDev)

	view := detailView{
		Page:           "detail",
		Detail:         detail,
		ActiveJob:      detail.ActiveJob,
		CSRFToken:      csrfToken,
		ActionsEnabled: actionsEnabled,
		ShowLogout:     showLogout,
		I18n:           string(labels),
		CanDeliver:     canDeliver,
		IsDesignPause:  isDesignPause,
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

// staticHandler serves only the embedded CSS and JS assets under /static/.
func staticHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var file, ct string
		switch r.URL.Path {
		case "/static/console.js":
			file, ct = "web/console.js", "application/javascript; charset=utf-8"
		case "/static/app.css":
			file, ct = "web/app.css", "text/css; charset=utf-8"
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
