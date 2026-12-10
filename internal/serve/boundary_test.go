package serve_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestArchitectureAndDependencyBoundaries enforces ADR-002 and R-AC-07 automatically:
//  1. Core 8 packages have zero third-party imports (only Go stdlib and fuga/internal/*).
//  2. internal/serve itself has zero third-party imports (Feishu SDK is confined to internal/serve/feishu).
//  3. internal/engine never imports internal/serve.
//  4. internal/serve and internal/serve/feishu never read os.Stdin or call os.Exit.
func TestArchitectureAndDependencyBoundaries(t *testing.T) {
	corePackages := map[string]bool{
		"fuga/internal/config":       true,
		"fuga/internal/state":        true,
		"fuga/internal/gitops":       true,
		"fuga/internal/provider":     true,
		"fuga/internal/validator":    true,
		"fuga/internal/prompt":       true,
		"fuga/internal/engine":       true,
		"fuga/internal/report":       true,
		"fuga/internal/presentation": true,
	}

	cmd := exec.Command("go", "list", "-json", "../../internal/...")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v (%s)", err, string(out))
	}

	type pkgInfo struct {
		ImportPath string
		Dir        string
		GoFiles    []string
		Imports    []string
	}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	var pkgs []pkgInfo
	for dec.More() {
		var p pkgInfo
		if err := dec.Decode(&p); err != nil {
			t.Fatalf("decode go list: %v", err)
		}
		pkgs = append(pkgs, p)
	}
	if len(pkgs) == 0 {
		t.Fatalf("expected internal packages from go list")
	}

	for _, p := range pkgs {
		if corePackages[p.ImportPath] || p.ImportPath == "fuga/internal/serve" {
			for _, imp := range p.Imports {
				if isThirdPartyImport(imp) {
					t.Errorf("ADR-002 violation: %s must not import third-party package %q", p.ImportPath, imp)
				}
			}
		}
		if p.ImportPath == "fuga/internal/engine" {
			for _, imp := range p.Imports {
				if strings.HasPrefix(imp, "fuga/internal/serve") {
					t.Errorf("dependency boundary violation: internal/engine must not import %q", imp)
				}
			}
		}
		if strings.HasPrefix(p.ImportPath, "fuga/internal/serve") {
			assertNoTerminalCoupling(t, p.Dir, p.GoFiles)
		}
	}
}

func isThirdPartyImport(imp string) bool {
	if strings.HasPrefix(imp, "fuga/") {
		return false
	}
	first, _, _ := strings.Cut(imp, "/")
	return strings.Contains(first, ".")
}

func assertNoTerminalCoupling(t *testing.T, dir string, files []string) {
	t.Helper()
	fset := token.NewFileSet()
	for _, name := range files {
		path := filepath.Join(dir, name)
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || ident.Name != "os" {
				return true
			}
			if sel.Sel.Name == "Stdin" || sel.Sel.Name == "Exit" {
				pos := fset.Position(sel.Pos())
				t.Errorf("R-AC-07 violation: %s:%d references os.%s (forbidden in internal/serve)", pos.Filename, pos.Line, sel.Sel.Name)
			}
			return true
		})
	}
}
