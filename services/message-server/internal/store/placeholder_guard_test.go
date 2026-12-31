package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestStoreQueriesUsePostgresPlaceholders guards against reintroducing
// question-mark bind placeholders in non-test store queries now that the
// legacy pgdriver compatibility layer is gone.
func TestStoreQueriesUsePostgresPlaceholders(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			lit, ok := node.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			value := lit.Value
			if unquoted, err := strconvUnquote(lit.Value); err == nil {
				value = unquoted
			}
			if hasBindPlaceholder(value) {
				t.Errorf("%s: string literal contains a ? bind placeholder: %s", fset.Position(lit.Pos()), lit.Value)
			}
			return true
		})
	}
}

func strconvUnquote(value string) (string, error) {
	if len(value) >= 2 && value[0] == '`' {
		return value[1 : len(value)-1], nil
	}
	var out strings.Builder
	for i := 1; i < len(value)-1; i++ {
		if value[i] == '\\' && i+1 < len(value)-1 {
			i++
			out.WriteByte(value[i])
			continue
		}
		out.WriteByte(value[i])
	}
	return out.String(), nil
}

// hasBindPlaceholder reports whether SQL contains a question-mark bind
// placeholder outside quoted strings, identifiers, comments, dollar-quoted
// bodies, and PostgreSQL JSONB ?| / ?& operators.
func hasBindPlaceholder(query string) bool {
	for i := 0; i < len(query); {
		ch := query[i]
		switch {
		case ch == '\'':
			i++
			for i < len(query) {
				if query[i] == '\'' {
					if i+1 < len(query) && query[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case ch == '"':
			i++
			for i < len(query) {
				if query[i] == '"' {
					if i+1 < len(query) && query[i+1] == '"' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case ch == '-' && i+1 < len(query) && query[i+1] == '-':
			for i < len(query) && query[i] != '\n' {
				i++
			}
		case ch == '/' && i+1 < len(query) && query[i+1] == '*':
			i += 2
			for i+1 < len(query) && !(query[i] == '*' && query[i+1] == '/') {
				i++
			}
			if i+1 < len(query) {
				i += 2
			}
		case ch == '$':
			j := i + 1
			for j < len(query) && query[j] >= '0' && query[j] <= '9' {
				j++
			}
			if j < len(query) && query[j] == '$' {
				tag := query[i : j+1]
				if end := strings.Index(query[j+1:], tag); end >= 0 {
					i = j + 1 + end + len(tag)
					continue
				}
			}
			i++
		case ch == '?':
			if i+1 < len(query) && (query[i+1] == '|' || query[i+1] == '&') {
				i += 2
				continue
			}
			return true
		default:
			i++
		}
	}
	return false
}
