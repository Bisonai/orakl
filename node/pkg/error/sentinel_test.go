package error

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serviceConsts returns the names of the Service consts in sentinel.go, in iota order.
func serviceConsts(t *testing.T) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "sentinel.go", nil, 0)
	require.NoError(t, err)
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		if typ, ok := gen.Specs[0].(*ast.ValueSpec).Type.(*ast.Ident); !ok || typ.Name != "Service" {
			continue
		}
		var names []string
		for _, spec := range gen.Specs {
			names = append(names, spec.(*ast.ValueSpec).Names[0].Name)
		}
		return names
	}
	return nil
}

func TestEveryServiceHasName(t *testing.T) {
	names := serviceConsts(t)
	require.NotEmpty(t, names)
	for i, name := range names {
		assert.Equal(t, name, Service(i).String())
	}
	assert.Len(t, ServiceNames, len(names))
	assert.Contains(t, ErrDalEmptyConfigs.Error(), "Service: Dal,")
}
