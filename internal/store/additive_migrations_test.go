package store

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// destructiveMigrationBaseline freezes the pre-v0.4.2 migrations that already
// shipped destructive DDL (DROP TABLE, DROP COLUMN, RENAME COLUMN, ALTER TABLE
// ... RENAME TO, or ALTER COLUMN ... TYPE). New migrations after v0.4.2 must
// follow expand-and-contract so older live cluster nodes stay compatible during
// rolling upgrades without requiring database.deferMigrations.
var destructiveMigrationBaseline = map[string]bool{
	"auth/4":                          true,
	"auth/9":                          true,
	"availability_coverage/3":         true,
	"availability_hidden_intervals/1": true,
	"catalog/30":                      true,
	"collections/20":                  true,
	"collections/29":                  true,
	"collections_addon_imports/3":     true,
	"experience_receipts/5":           true,
	"frontend_image_grants/8":         true,
	"frontend_tickets/3":              true,
	"handle_reservations/2":           true,
	"invites/3":                       true,
	"livetv/24":                       true,
	"mcp_pairings/2":                  true,
	"newznab/10":                      true,
	"onair/6":                         true,
	"personalize/6":                   true,
	"playback_audio_fallback/2":       true,
	"plex/3":                          true,
	"plexwatch/5":                     true,
	"plexwatch/6":                     true,
	"pluginitems/16":                  true,
	"pluginitems/50":                  true,
	"plugins_catalogue/3":             true,
	"release_observations_retired/1":  true,
	"sessions_version_ids/1":          true,
	"state/7":                         true,
	"state/10":                        true,
	"subtitles_auto/2":                true,
	"watchsend/2":                     true,
	"xtream_connections/2":            true,
	// Test-only fixture (logical_test.go): a schema history with a renamed
	// column, a dropped column and a dropped table, for
	// TestLogicalRestoresAcrossDropsAndRenames. It never ships.
	"storetest_history/1": true,
}

var destructiveDDLPatterns = []struct {
	name string
	re   *regexp.Regexp
}{
	{name: "DROP TABLE", re: regexp.MustCompile(`\bDROP\s+TABLE\b`)},
	{name: "DROP COLUMN", re: regexp.MustCompile(`\bDROP\s+COLUMN\b`)},
	{name: "RENAME COLUMN", re: regexp.MustCompile(`\bRENAME\s+COLUMN\b`)},
	{name: "ALTER TABLE ... RENAME TO", re: regexp.MustCompile(`\bALTER\s+TABLE\b[^;]*?\bRENAME\s+TO\b`)},
	{name: "ALTER COLUMN ... TYPE", re: regexp.MustCompile(`\bALTER\s+COLUMN\b[^;]*?\bTYPE\b`)},
}

// stripSQLCommentsAndStrings removes SQL single-quoted string literals and
// -- / /* */ comments, then normalizes whitespace and uppercases the SQL so
// destructive DDL checks cannot be fooled by newlines, indentation, or prose.
func stripSQLCommentsAndStrings(sqlText string) string {
	var b strings.Builder
	b.Grow(len(sqlText))
	for i := 0; i < len(sqlText); {
		switch {
		case sqlText[i] == '\'':
			b.WriteString(" '' ")
			i++
			for i < len(sqlText) {
				if sqlText[i] == '\'' {
					if i+1 < len(sqlText) && sqlText[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case i+1 < len(sqlText) && sqlText[i] == '-' && sqlText[i+1] == '-':
			i += 2
			for i < len(sqlText) && sqlText[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		case i+1 < len(sqlText) && sqlText[i] == '/' && sqlText[i+1] == '*':
			i += 2
			for i+1 < len(sqlText) && !(sqlText[i] == '*' && sqlText[i+1] == '/') {
				i++
			}
			if i+1 < len(sqlText) {
				i += 2
			} else {
				i = len(sqlText)
			}
			b.WriteByte(' ')
		default:
			b.WriteByte(sqlText[i])
			i++
		}
	}
	return strings.ToUpper(strings.Join(strings.Fields(b.String()), " "))
}

func detectDestructiveDDL(sqlText string) []string {
	normalized := stripSQLCommentsAndStrings(sqlText)
	if normalized == "" {
		return nil
	}
	var hits []string
	for _, p := range destructiveDDLPatterns {
		if p.re.MatchString(normalized) {
			hits = append(hits, p.name)
		}
	}
	return hits
}

type discoveredMigration struct {
	key  string
	sql  string
	file string
	line int
}

func resolveStringExpr(expr ast.Expr, scopes ...map[string]string) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			s, err := strconv.Unquote(e.Value)
			return s, err == nil
		}
	case *ast.Ident:
		for _, sc := range scopes {
			if v, ok := sc[e.Name]; ok {
				return v, true
			}
		}
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			ls, lok := resolveStringExpr(e.X, scopes...)
			rs, rok := resolveStringExpr(e.Y, scopes...)
			if lok && rok {
				return ls + rs, true
			}
			// Preserve statically known SQL segments even when concatenated
			// with a helper call so destructive literals cannot slip past.
			if lok {
				return ls, true
			}
			if rok {
				return rs, true
			}
		}
	case *ast.ParenExpr:
		return resolveStringExpr(e.X, scopes...)
	}
	return "", false
}

func resolveIntExpr(expr ast.Expr, scopes ...map[string]int) (int, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.INT {
			v, err := strconv.Atoi(e.Value)
			return v, err == nil
		}
	case *ast.Ident:
		for _, sc := range scopes {
			if v, ok := sc[e.Name]; ok {
				return v, true
			}
		}
	case *ast.ParenExpr:
		return resolveIntExpr(e.X, scopes...)
	}
	return 0, false
}

func collectValueSpecs(decls []ast.Decl, strScope map[string]string, intScope map[string]int) {
	for pass := 0; pass < 3; pass++ {
		for _, d := range decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					if s, ok := resolveStringExpr(vs.Values[i], strScope); ok {
						strScope[name.Name] = s
					}
					if n, ok := resolveIntExpr(vs.Values[i], intScope); ok {
						intScope[name.Name] = n
					}
				}
			}
		}
	}
}

func collectLocalBindings(body *ast.BlockStmt, pkgStr map[string]string, pkgInt map[string]int) (map[string]string, map[string]int) {
	locStr := map[string]string{}
	locInt := map[string]int{}
	if body == nil {
		return locStr, locInt
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.DeclStmt:
			if gd, ok := stmt.Decl.(*ast.GenDecl); ok && (gd.Tok == token.CONST || gd.Tok == token.VAR) {
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, name := range vs.Names {
						if i >= len(vs.Values) {
							continue
						}
						if s, ok := resolveStringExpr(vs.Values[i], locStr, pkgStr); ok {
							locStr[name.Name] = s
						}
						if v, ok := resolveIntExpr(vs.Values[i], locInt, pkgInt); ok {
							locInt[name.Name] = v
						}
					}
				}
			}
		case *ast.AssignStmt:
			for i, lhs := range stmt.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok || i >= len(stmt.Rhs) {
					continue
				}
				if s, ok := resolveStringExpr(stmt.Rhs[i], locStr, pkgStr); ok {
					locStr[id.Name] = s
				}
				if v, ok := resolveIntExpr(stmt.Rhs[i], locInt, pkgInt); ok {
					locInt[id.Name] = v
				}
			}
		}
		return true
	})
	return locStr, locInt
}

func importAliases(f *ast.File) (storeAlias, frontendAlias string) {
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		alias := ""
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		switch path {
		case "github.com/braedonsaunders/ether/internal/store":
			if alias == "" {
				alias = "store"
			}
			storeAlias = alias
		case "github.com/braedonsaunders/ether/internal/frontend":
			if alias == "" {
				alias = "frontend"
			}
			frontendAlias = alias
		}
	}
	return storeAlias, frontendAlias
}

func scanRepoMigrations(t *testing.T, repoRoot string) []discoveredMigration {
	t.Helper()
	pkgFiles := map[string][]string{}
	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "web", "vendor", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		dir := filepath.Dir(path)
		pkgFiles[dir] = append(pkgFiles[dir], path)
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}

	var dirs []string
	for dir := range pkgFiles {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)

	fset := token.NewFileSet()
	var found []discoveredMigration
	for _, dir := range dirs {
		files := pkgFiles[dir]
		sort.Strings(files)
		parsed := make([]*ast.File, 0, len(files))
		var allDecls []ast.Decl
		for _, path := range files {
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			parsed = append(parsed, f)
			allDecls = append(allDecls, f.Decls...)
		}
		pkgStr := map[string]string{}
		pkgInt := map[string]int{}
		collectValueSpecs(allDecls, pkgStr, pkgInt)

		for _, f := range parsed {
			storeAlias, frontendAlias := importAliases(f)
			if storeAlias == "" && frontendAlias == "" {
				continue
			}
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				locStr, locInt := collectLocalBindings(fn.Body, pkgStr, pkgInt)
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					recv, ok := sel.X.(*ast.Ident)
					if !ok {
						return true
					}
					var sqlArg ast.Expr
					switch {
					case storeAlias != "" && recv.Name == storeAlias && sel.Sel.Name == "Register" && len(call.Args) == 3:
						sqlArg = call.Args[2]
					case storeAlias != "" && recv.Name == storeAlias && sel.Sel.Name == "RegisterDialect" && len(call.Args) == 4:
						sqlArg = call.Args[3]
					case frontendAlias != "" && recv.Name == frontendAlias && sel.Sel.Name == "RegisterMigration" && len(call.Args) == 3:
						sqlArg = call.Args[2]
					default:
						return true
					}
					comp, cok := resolveStringExpr(call.Args[0], locStr, pkgStr)
					ver, vok := resolveIntExpr(call.Args[1], locInt, pkgInt)
					sqlText, sok := resolveStringExpr(sqlArg, locStr, pkgStr)
					if !cok || !vok || !sok {
						return true
					}
					pos := fset.Position(call.Pos())
					rel, _ := filepath.Rel(repoRoot, pos.Filename)
					found = append(found, discoveredMigration{
						key:  fmt.Sprintf("%s/%d", comp, ver),
						sql:  sqlText,
						file: filepath.ToSlash(rel),
						line: pos.Line,
					})
					return true
				})
			}
		}
	}
	return found
}

func TestDestructiveDDLDetector(t *testing.T) {
	destructive := []struct {
		name string
		sql  string
		want string
	}{
		{"drop table", "DROP TABLE IF EXISTS old_items;", "DROP TABLE"},
		{"drop column", "ALTER TABLE catalog_titles DROP COLUMN obsolete;", "DROP COLUMN"},
		{"rename column", "ALTER TABLE catalog_titles RENAME COLUMN a TO b;", "RENAME COLUMN"},
		{"rename table", "ALTER TABLE old_name\n  RENAME TO new_name;", "ALTER TABLE ... RENAME TO"},
		{"alter column type", "ALTER TABLE catalog_titles ALTER COLUMN rank TYPE BIGINT;", "ALTER COLUMN ... TYPE"},
	}
	for _, tc := range destructive {
		t.Run(tc.name, func(t *testing.T) {
			hits := detectDestructiveDDL(tc.sql)
			if len(hits) == 0 || hits[0] != tc.want {
				t.Fatalf("detectDestructiveDDL(%q) = %v, want %q", tc.sql, hits, tc.want)
			}
		})
	}

	additive := []string{
		"CREATE TABLE foo (id INTEGER PRIMARY KEY, note TEXT DEFAULT 'DROP TABLE harmless');",
		"ALTER TABLE foo ADD COLUMN bar TEXT NOT NULL DEFAULT '';",
		"CREATE INDEX idx_foo ON foo(bar);",
		"-- DROP TABLE in comment\n/* ALTER TABLE foo DROP COLUMN bar; */\nALTER TABLE foo ADD COLUMN baz INTEGER DEFAULT 0;",
		"ALTER TABLE auth_users ALTER COLUMN plex_id DROP NOT NULL;",
	}
	for _, sqlText := range additive {
		if hits := detectDestructiveDDL(sqlText); len(hits) > 0 {
			t.Fatalf("additive SQL falsely flagged as destructive (%v): %q", hits, sqlText)
		}
	}
}

func TestAdditiveMigrationsGuard(t *testing.T) {
	// 1. Check migrations registered in the current process.
	for _, m := range registered() {
		key := fmt.Sprintf("%s/%d", m.component, m.version)
		if hits := detectDestructiveDDL(m.sql); len(hits) > 0 && !destructiveMigrationBaseline[key] {
			t.Errorf("registered migration %s uses destructive DDL (%s); use expand-and-contract additive migrations for rolling upgrade safety",
				key, strings.Join(hits, ", "))
		}
		for dialect, sqlText := range m.overrides {
			if hits := detectDestructiveDDL(sqlText); len(hits) > 0 && !destructiveMigrationBaseline[key] {
				t.Errorf("registered %s override for migration %s uses destructive DDL (%s); use expand-and-contract additive migrations",
					dialect, key, strings.Join(hits, ", "))
			}
		}
	}

	// 2. Scan all store.Register / store.RegisterDialect / frontend.RegisterMigration
	// calls across the repository so migrations in every package are guarded.
	repoRoot := filepath.Join("..", "..")
	discovered := scanRepoMigrations(t, repoRoot)
	if len(discovered) < 100 {
		t.Fatalf("expected to discover at least 100 repository migrations, got %d", len(discovered))
	}
	for _, m := range discovered {
		if hits := detectDestructiveDDL(m.sql); len(hits) > 0 && !destructiveMigrationBaseline[m.key] {
			t.Errorf("migration %s (%s:%d) uses destructive DDL (%s); new migrations must be additive (expand-and-contract) for rolling cluster upgrades",
				m.key, m.file, m.line, strings.Join(hits, ", "))
		}
	}
}
