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

//go:embed web/*.html web/*.js
var webFS embed.FS

// consoleTemplates holds the parsed SSR templates (layout + index/detail partials).
type consoleTemplates struct {
	tpl *template.Template
}

// indexView is the data model rendered by the index page.
type indexView struct {
	Page       string
	Tasks      []TaskSummary
	ShowLogout bool
	CSRFToken  string
}

// detailView is the data model rendered by the task detail page.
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
}

// loginView is the data model rendered by the non-loopback token login page.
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
		"execCount": func(n *int) string {
			if n == nil {
				return "未知"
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
			"failed": "操作失败，请稍后重试。", "network": "请求失败，请检查网络连接后重试。",
			"invalidResponse": "收到无效的操作响应，请刷新任务状态确认结果。",
		},
	})
	if err != nil {
		http.Error(w, "页面加载失败", http.StatusInternalServerError)
		return
	}
	view := detailView{
		Page:           "detail",
		Detail:         detail,
		ActiveJob:      detail.ActiveJob,
		CSRFToken:      csrfToken,
		ActionsEnabled: actionsEnabled,
		ShowLogout:     showLogout,
		I18n:           string(labels),
	}
	st := detail.State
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

// staticHandler serves only the embedded JS asset under /static/, never the raw .html templates
// (which would leak unrendered Go template source) nor a directory listing.
func staticHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/static/console.js" {
			http.NotFound(w, r)
			return
		}
		data, err := webFS.ReadFile("web/console.js")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
	})
}

// eventID returns a stable SSE id for an event.
func eventID(ev state.Event) string { return itoa(ev.TransitionSeq) }
