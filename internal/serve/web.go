package serve

import (
	"bytes"
	"embed"
	"html/template"
	"net/http"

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
	IsIndex bool
	Tasks   []TaskSummary
}

// detailView is the data model rendered by the task detail page.
type detailView struct {
	IsIndex        bool
	Detail         TaskDetail
	ActiveJob      bool
	CSRFToken      string
	ActionsEnabled bool
}

func newConsoleTemplates() (*consoleTemplates, error) {
	funcs := template.FuncMap{
		// execCount renders a nullable executed count as "unknown" when nil, else its value.
		"execCount": func(n *int) string {
			if n == nil {
				return "unknown"
			}
			return itoa(int64(*n))
		},
	}
	tpl, err := template.New("layout.html").Funcs(funcs).ParseFS(webFS, "web/layout.html", "web/index.html", "web/detail.html")
	if err != nil {
		return nil, err
	}
	return &consoleTemplates{tpl: tpl}, nil
}

func (c *consoleTemplates) renderIndex(w http.ResponseWriter, tasks []TaskSummary) {
	var buf bytes.Buffer
	if err := c.tpl.ExecuteTemplate(&buf, "layout.html", indexView{IsIndex: true, Tasks: tasks}); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

func (c *consoleTemplates) renderDetail(w http.ResponseWriter, detail TaskDetail, csrfToken string, actionsEnabled bool) {
	var buf bytes.Buffer
	view := detailView{
		IsIndex:        false,
		Detail:         detail,
		ActiveJob:      detail.ActiveJob,
		CSRFToken:      csrfToken,
		ActionsEnabled: actionsEnabled,
	}
	if err := c.tpl.ExecuteTemplate(&buf, "layout.html", view); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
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
