package websocketfetcher

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every REST call a provider makes to an exchange must go through the
// fetcher's proxy (PROXIES; "" = direct), like its websocket. Fails on a
// request.Request call in providers/ without a request.WithProxy option.
func TestProvidersRequestsUseProxy(t *testing.T) {
	err := filepath.WalkDir("providers", func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !isRequestRequest(call.Fun) {
				return true
			}
			for _, arg := range call.Args {
				if c, ok := arg.(*ast.CallExpr); ok && isSel(c.Fun, "request", "WithProxy") {
					return true
				}
			}
			t.Errorf("%s: request.Request without request.WithProxy", fset.Position(call.Pos()))
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// isRequestRequest matches request.Request and request.Request[T].
func isRequestRequest(fun ast.Expr) bool {
	switch f := fun.(type) {
	case *ast.IndexExpr:
		return isSel(f.X, "request", "Request")
	case *ast.IndexListExpr:
		return isSel(f.X, "request", "Request")
	}
	return isSel(fun, "request", "Request")
}

func isSel(e ast.Expr, pkg, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkg
}
