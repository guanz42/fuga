package presentation

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

func TestReasonConstantsHaveChineseText(t *testing.T) {
	src, err := parser.ParseFile(token.NewFileSet(), "../state/reasons.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	ast.Inspect(src, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if !strings.HasPrefix(name.Name, "Reason") {
				continue
			}
			value := spec.Values[i].(*ast.BasicLit)
			code, err := strconv.Unquote(value.Value)
			if err != nil {
				t.Fatal(err)
			}
			known[code] = true
			if strings.IndexFunc(ReasonText(code), func(r rune) bool { return unicode.Is(unicode.Han, r) }) < 0 {
				t.Errorf("%s has no Chinese diagnosis", code)
			}
		}
		return false
	})
	if len(known) == 0 || len(known) != len(reasonLabels) {
		t.Fatalf("reason constants: %d, localized reasons: %d", len(known), len(reasonLabels))
	}
}

func TestLabelDomainsAndDiagnosticFallbacks(t *testing.T) {
	if TaskStatusLabel("FAILED") != "任务失败" || QualityStatusLabel("FAILED") != "质量未通过" ||
		StageResultLabel("FAILED") != "失败" {
		t.Fatal("FAILED must be interpreted within its own domain")
	}
	for raw, want := range map[string]string{"PASSED": "通过", "NEEDS_FIX": "需修订", "BLOCKED": "受阻", "FAILED": "失败"} {
		if got := StageResultLabel(raw); got != want {
			t.Errorf("%s = %q, want %q", raw, got, want)
		}
	}
	if StageLabel("future") != "future" || Diagnostic("future_reason", "original <reason>") != "original <reason>" ||
		Diagnostic("", "legacy summary") != "legacy summary" || Diagnostic("", "") != "" {
		t.Fatal("unrecognized or missing values must preserve the available data")
	}
}
