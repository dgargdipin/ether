package app

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Classify GET (including implicit HEAD), explicit HEAD, and method-less
// console registrations. Track the methods of the newly merged owner actions
// as well so a missing or changed action registration fails this check.
// Inspect source so disabled extensions and routes behind middleware are
// covered without starting an application.
func TestOwnerReadRoutesAreClassified(t *testing.T) {
	packages := []string{
		".", "../admin", "../agent", "../auth", "../availability",
		"../backup", "../calendar", "../cardigann", "../clusterconfig",
		"../episodeorder", "../extend", "../livetv", "../localmedia", "../markers", "../mcp", "../migrate",
		"../mdblist", "../notify", "../onair", "../overlays", "../plugins",
		"../plugins/catalogue", "../plugins/remote", "../plugins/studio", "../ratings",
		"../resolver", "../safety", "../simkl", "../stats", "../trackprefs", "../watchlist",
	}
	set := token.NewFileSet()
	registered := make(map[string]bool)
	for _, dir := range packages {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(set, path, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			path = filepath.ToSlash(path)
			if dir == "." {
				path = "app/" + path
			} else {
				path = strings.TrimPrefix(path, "../")
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if entry := ownerReadRegistration(set, path, fn.Name.Name, n); entry != "" {
						registered[path+" "+fn.Name.Name+" "+entry] = true
					}
					return true
				})
			}
		}
	}

	raw, err := os.ReadFile("testdata/owner_read_routes.txt")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, class, ok := strings.Cut(line, " | ")
		if !ok || class == "" {
			t.Fatalf("missing classification for %q", line)
		}
		if !registered[key] {
			t.Errorf("stale or duplicate owner read classification %s", key)
		}
		delete(registered, key)
	}
	if len(registered) != 0 {
		var unclassified []string
		for key := range registered {
			unclassified = append(unclassified, key)
		}
		slices.Sort(unclassified)
		t.Errorf("review owner read routes before classifying:\n%s", strings.Join(unclassified, "\n"))
	}
}

func ownerReadRegistration(set *token.FileSet, file, function string, n ast.Node) string {
	render := func(expr ast.Expr) string {
		var b bytes.Buffer
		// All route expressions are nodes from a successfully parsed file.
		_ = format.Node(&b, set, expr)
		return b.String()
	}
	switch n := n.(type) {
	case *ast.CallExpr:
		if len(n.Args) != 2 {
			return ""
		}
		switch fn := n.Fun.(type) {
		case *ast.Ident:
			if fn.Name == "get" && function == "Router" && (file == "overlays/http.go" || file == "ratings/http.go") {
				// These helpers register GET and HEAD together with the same
				// handler. The GET entry classifies both methods.
				if lit, ok := n.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if path, err := strconv.Unquote(lit.Value); err == nil {
						return "GET " + path
					}
				}
				return "GET pattern " + render(n.Args[0])
			}
			if fn.Name != "api" && fn.Name != "route" {
				return ""
			}
		case *ast.SelectorExpr:
			switch fn.Sel.Name {
			case "Handle", "HandleFunc", "Mount", "Route":
			case "Get", "Head", "Options":
				pattern := render(n.Args[0])
				if strings.HasPrefix(pattern, `"/`) {
					if path, err := strconv.Unquote(pattern); err == nil {
						pattern = path
					}
					return strings.ToUpper(fn.Sel.Name) + " " + pattern
				}
				return ""
			default:
				return ""
			}
		default:
			return ""
		}
		if pattern, ok := n.Args[0].(*ast.BasicLit); ok {
			value, err := strconv.Unquote(pattern.Value)
			if err != nil {
				return ""
			}
			method, path, explicit := strings.Cut(value, " ")
			if explicit && method != "GET" && method != "HEAD" && method != "OPTIONS" &&
				!trackedOwnerRequest(function, path) {
				return ""
			}
			if explicit {
				return value
			}
			return "* " + value
		}
		pattern := render(n.Args[0])
		if pattern == "ctx" { // slog handlers and the frontend registry
			return ""
		}
		for _, method := range []string{"POST ", "PUT ", "PATCH ", "DELETE "} {
			if strings.HasPrefix(pattern, `"`+method) {
				return ""
			}
		}
		return "pattern " + pattern
	case *ast.KeyValueExpr:
		if function == "buildAdmin" && render(n.Key) == `"catalog-jobs"` {
			// ExtraStatus dispatches this through GET /api/status/{name}.
			return "GET /api/status/catalog-jobs -> " + render(n.Value)
		}
		if function == "extensionHandlers" || function == "publicExtensionHandlers" {
			if key, ok := n.Key.(*ast.BasicLit); ok && key.Kind == token.STRING {
				return "mount " + render(key)
			}
		}
	case *ast.AssignStmt:
		// Extension subtrees are mounted from runtime-built handler maps.
		if !strings.HasSuffix(function, "Handlers") {
			return ""
		}
		if len(n.Lhs) == 1 && len(n.Rhs) == 1 {
			if index, ok := n.Lhs[0].(*ast.IndexExpr); ok {
				if m, ok := index.X.(*ast.Ident); ok && m.Name == "m" {
					return "mount " + render(index.Index)
				}
			}
		}
	}
	return ""
}

func trackedOwnerRequest(function, path string) bool {
	if function == "manualTitleRoutes" || function == "mediuxRoutes" || function == "mediuxLibraryRoutes" {
		return true
	}
	switch path {
	case "/api/pages/{key}/rows/preview", "/api/collections/bulk", "/api/collections/{id}/favorite", "/api/catalog/retier", "/api/catalog/sync":
		return true
	}
	for _, prefix := range []string{"/api/provider-import", "/api/viewers/{id}/trakt", "/api/me/trakt"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}
