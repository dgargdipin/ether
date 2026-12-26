package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

var (
	indexNameToken = regexp.MustCompile(`[a-z_][a-z_0-9]{5,}`)
	indexDDL       = regexp.MustCompile(`(?is)\b(CREATE\s+(UNIQUE\s+)?|DROP\s+)INDEX\b`)
)

// retiredNameFiles hold retired names that no query reads: the definitions of
// released indexes, and migration components named like one.
var retiredNameFiles = map[string]bool{
	"pluginitems/library_browse_order.go":  true,
	"pluginitems/title_rank_popularity.go": true,
	"store/postgres_upgrade_indexes.go":    true,
}

// TestNoQueryNamesARetiredIndex fails when code outside a migration still
// names an index the schema no longer has. SQLite does not plan around a
// missing index a query names in INDEXED BY: it returns an error. A name is
// found wherever a string holds it, a constant or a map key included.
//
// The catalogue is the exception. Its queries name the order they want through
// Catalog.indexedBy, which resolves a retired name (title_indexes.go), and
// TestQueriesPinIndexesThroughIndexedBy keeps them from writing INDEXED BY
// themselves.
func TestNoQueryNamesARetiredIndex(t *testing.T) {
	root := ".."
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		if strings.HasPrefix(path, filepath.Join(root, "catalog")+string(filepath.Separator)) {
			return nil
		}
		if name, err := filepath.Rel(root, path); err != nil || retiredNameFiles[filepath.ToSlash(name)] {
			return err
		}
		files := token.NewFileSet()
		file, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok {
				if fun, ok := call.Fun.(*ast.SelectorExpr); ok && fun.Sel.Name == "RetireIndexes" {
					return false
				}
			}
			literal, ok := node.(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				return true
			}
			text, err := strconv.Unquote(literal.Value)
			if err != nil || indexDDL.MatchString(text) {
				return true
			}
			for _, name := range indexNameToken.FindAllString(text, -1) {
				if store.IndexRetired(store.SQLite, name) {
					t.Errorf("%s names %s, which SQLite no longer has: a query that pins it fails", files.Position(literal.Pos()), name)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
