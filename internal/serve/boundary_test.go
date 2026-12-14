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

// TestArchitectureAndDependencyBoundaries enforces ADR-004 and R-AC-07 automatically:
//  1. Core business packages and internal/serve have zero third-party imports (only Go stdlib and fuga/internal/*)
//     and never import the edge Feishu adapter package.
//  2. internal/provider may encapsulate restrained third-party dependencies internally per ADR-004,
//     but must never leak third-party types in its exported API (protecting engine/state/validator).
//  3. internal/engine never imports internal/serve.
//  4. internal/engine, internal/serve, and internal/serve/feishu never read os.Stdin or call os.Exit.
func TestArchitectureAndDependencyBoundaries(t *testing.T) {
	stdlibOnlyPackages := map[string]bool{
		"fuga/internal/config":       true,
		"fuga/internal/state":        true,
		"fuga/internal/gitops":       true,
		"fuga/internal/validator":    true,
		"fuga/internal/prompt":       true,
		"fuga/internal/engine":       true,
		"fuga/internal/report":       true,
		"fuga/internal/presentation": true,
		"fuga/internal/serve":        true,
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
		if stdlibOnlyPackages[p.ImportPath] {
			for _, imp := range p.Imports {
				if isThirdPartyImport(imp) {
					t.Errorf("ADR-004 violation: %s must not import third-party package %q", p.ImportPath, imp)
				}
				if imp == "fuga/internal/serve/feishu" {
					t.Errorf("ADR-004 violation: %s must not import edge adapter %q", p.ImportPath, imp)
				}
			}
		}
		if p.ImportPath == "fuga/internal/provider" {
			assertNoThirdPartyExportLeak(t, p.ImportPath, p.Dir, p.GoFiles)
		}
		if p.ImportPath == "fuga/internal/engine" {
			for _, imp := range p.Imports {
				if strings.HasPrefix(imp, "fuga/internal/serve") {
					t.Errorf("dependency boundary violation: internal/engine must not import %q", imp)
				}
			}
			assertNoTerminalCoupling(t, p.Dir, p.GoFiles)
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

func assertNoThirdPartyExportLeak(t *testing.T, importPath, dir string, files []string) {
	t.Helper()
	fset := token.NewFileSet()
	for _, name := range files {
		path := filepath.Join(dir, name)
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		thirdPartyIdents := map[string]string{}
		for _, imp := range f.Imports {
			raw := strings.Trim(imp.Path.Value, `"`)
			if !isThirdPartyImport(raw) {
				continue
			}
			local := ""
			if imp.Name != nil {
				local = imp.Name.Name
			} else {
				parts := strings.Split(raw, "/")
				local = parts[len(parts)-1]
				if len(parts) >= 2 && strings.HasPrefix(local, "v") && len(local) >= 2 && local[1] >= '0' && local[1] <= '9' {
					local = parts[len(parts)-2]
				}
			}
			if local != "" && local != "_" && local != "." {
				thirdPartyIdents[local] = raw
			}
		}
		if len(thirdPartyIdents) == 0 {
			continue
		}
		checkTypeExpr := func(expr ast.Expr, contextLabel string) {
			if expr == nil {
				return
			}
			ast.Inspect(expr, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				ident, ok := sel.X.(*ast.Ident)
				if !ok {
					return true
				}
				if pkg, leaked := thirdPartyIdents[ident.Name]; leaked {
					pos := fset.Position(sel.Pos())
					t.Errorf("ADR-004 violation: %s (%s:%d) leaks third-party type %s.%s (%s) in exported %s",
						importPath, pos.Filename, pos.Line, ident.Name, sel.Sel.Name, pkg, contextLabel)
				}
				return true
			})
		}
		checkFieldList := func(fl *ast.FieldList, exportedOnly bool, contextLabel string) {
			if fl == nil {
				return
			}
			for _, field := range fl.List {
				if exportedOnly {
					hasExported := len(field.Names) == 0 // embedded field
					for _, n := range field.Names {
						if n.IsExported() {
							hasExported = true
							break
						}
					}
					if !hasExported {
						continue
					}
				}
				checkTypeExpr(field.Type, contextLabel)
			}
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				if d.Recv != nil {
					checkFieldList(d.Recv, false, "method receiver "+d.Name.Name)
				}
				checkFieldList(d.Type.Params, false, "func "+d.Name.Name)
				checkFieldList(d.Type.Results, false, "func "+d.Name.Name)
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if !s.Name.IsExported() {
							continue
						}
						switch st := s.Type.(type) {
						case *ast.StructType:
							checkFieldList(st.Fields, true, "struct "+s.Name.Name)
						case *ast.InterfaceType:
							checkFieldList(st.Methods, true, "interface "+s.Name.Name)
						default:
							checkTypeExpr(s.Type, "type "+s.Name.Name)
						}
					case *ast.ValueSpec:
						for _, n := range s.Names {
							if n.IsExported() {
								checkTypeExpr(s.Type, "value "+n.Name)
								break
							}
						}
					}
				}
			}
		}
	}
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
				t.Errorf("R-AC-07 violation: %s:%d references os.%s (forbidden outside cmd/fuga)", pos.Filename, pos.Line, sel.Sel.Name)
			}
			return true
		})
	}
}
