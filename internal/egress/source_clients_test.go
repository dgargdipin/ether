package egress_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// By keeping socket and client construction in egress, a client made
// before startup still follows the live policy when it sends a request.
func TestSourceClientsUseEgress(t *testing.T) {
	packages := []string{
		"debrid", "newznab", "cardigann", "usenet", "stremio", "extras",
		"releasehealth", "resolver", "artwork", "animemap", "scenenumbering",
		"tmdb", "tvdb", "mdblist", "llm", "trakt", "simkl", "subtitles",
	}
	for _, pkg := range packages {
		t.Run(pkg, func(t *testing.T) {
			entries, err := os.ReadDir(filepath.Join("..", pkg))
			if err != nil {
				t.Fatal(err)
			}
			files := token.NewFileSet()
			for _, entry := range entries {
				name := entry.Name()
				if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
					continue
				}
				path := filepath.Join("..", pkg, name)
				file, err := parser.ParseFile(files, path, nil, 0)
				if err != nil {
					t.Fatal(err)
				}
				checkSourceConstructors(t, files, file)
			}
		})
	}
}

func checkSourceConstructors(t *testing.T, files *token.FileSet, file *ast.File) {
	t.Helper()
	imports := map[string]string{}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			t.Fatal(err)
		}
		switch path {
		case "net/http", "net", "crypto/tls":
		default:
			continue
		}
		name := filepath.Base(path)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if name == "." {
			t.Errorf("%s: use a named import so outbound constructors can be checked", files.Position(spec.Pos()))
		}
		imports[name] = path
	}
	forbidden := func(expr ast.Expr, constructor bool) {
		sel, ok := expr.(*ast.SelectorExpr)
		if !ok {
			return
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok {
			return
		}
		name := sel.Sel.Name
		var bypass bool
		switch imports[pkg.Name] {
		case "net/http":
			switch name {
			case "Client", "Transport":
				bypass = constructor
			case "DefaultClient", "DefaultTransport", "ProxyFromEnvironment", "Get", "Head", "Post", "PostForm":
				bypass = true
			}
		case "net":
			bypass = name == "Dialer" && constructor || name == "Dial" || name == "DialTCP" || name == "DialTimeout"
		case "crypto/tls":
			bypass = name == "Dialer" && constructor || name == "Dial" || name == "DialWithDialer"
		}
		if bypass {
			t.Errorf("%s: use the egress client or dialer for %s.%s", files.Position(sel.Pos()), pkg.Name, name)
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.CompositeLit:
			forbidden(n.Type, true)
		case *ast.ValueSpec:
			forbidden(n.Type, true)
		case *ast.CallExpr:
			if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "new" && len(n.Args) == 1 {
				forbidden(n.Args[0], true)
			}
		case *ast.SelectorExpr:
			forbidden(n, false)
		}
		return true
	})
}
