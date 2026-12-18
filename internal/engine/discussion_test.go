package engine

import (
	"strings"
	"testing"

	"fuga/internal/gitops"
)

func TestRequirementAnalysisRejectsInvalidOutput(t *testing.T) {
	const output = `{"kind":"draft","reply":"ready","questions":[],"blockers":[],"evidence":[{"path":"docs/requirements.md","start":1,"end":1}],"draft":{"title":"Idea","goal":"Outcome","scope":["Feature"],"constraints":[],"non_goals":[],"acceptance":["Observable result"],"suggested_mode":"bug"}}`
	docs := []gitops.DiscussionDocument{{Path: "docs/requirements.md", Text: "Line one"}}
	for _, tc := range []struct {
		name, raw string
		ok        bool
	}{
		{"grounded", output, true},
		{"duplicate", strings.Replace(output, `"kind":"draft"`, `"kind":"ask","kind":"draft"`, 1), false},
		{"control field", strings.Replace(output, `"kind":"draft"`, `"kind":"draft","command":"x"`, 1), false},
		{"unknown evidence", strings.Replace(output, "docs/requirements.md", ".env", 1), false},
		{"line outside evidence", strings.Replace(output, `"end":1`, `"end":4`, 1), false},
		{"empty acceptance", strings.Replace(output, `["Observable result"]`, `[]`, 1), false},
		{"trailing value", output + "{}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseRequirementAnalysis(tc.raw, docs)
			if (err == nil) != tc.ok {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestDesignAnswerOnlyAcceptsText(t *testing.T) {
	if a, err := parseDesignAnswer(`{"reply":"保留现有接口可以降低迁移成本。"}`); err != nil || a.Reply == "" || a.Draft != nil || a.SuggestedNote != "" {
		t.Fatalf("unexpected answer %+v, %v", a, err)
	}
	if a, err := parseDesignAnswer(`{"reply":"建议改为最多重试 1 次。","suggested_note":"Webhook 发送失败最多重试 1 次"}`); err != nil || a.SuggestedNote != "Webhook 发送失败最多重试 1 次" {
		t.Fatalf("unexpected suggested_note answer %+v, %v", a, err)
	}
	for _, raw := range []string{`{"reply":"ok","command":"start"}`, `{"reply":"ok","draft":null}`, `{"reply":"first","reply":"second"}`, `{"reply":" "}`, `{"reply":"ok"}{}`} {
		if _, err := parseDesignAnswer(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}
