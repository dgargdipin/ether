package lane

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

// siteHomes is where each site decides today: the package directory, the
// file, the function (Type.Method for a method) and, when it is not one,
// how many reports the function makes itself. The function must
// report the site to Shadow, directly or through a helper in its package.
var siteHomes = map[Site]string{
	SiteCallAdd:           "debrid/provider.go call",
	SitePacedAdd:          "debrid/pacing.go pacedCall",
	SiteAcquireAdd:        "debrid/service.go Service.acquireOn",
	SiteAcquireCached:     "debrid/service.go Service.acquireOn",
	SiteAcquireReadd:      "debrid/service.go Service.acquireOn",
	SiteADAcquire:         "debrid/alldebrid.go allDebrid.acquire",
	SiteRDFindOther:       "debrid/realdebrid.go realDebrid.findOther",
	SiteRDFind:            "debrid/realdebrid.go realDebrid.Find 2", // known miss, then the foreground read
	SiteRDFindSince:       "debrid/realdebrid.go realDebrid.reconcileAdd",
	SiteADFind:            "debrid/alldebrid.go allDebrid.Find",
	SiteFindBackground:    "debrid/service.go Service.acquireOn",
	SiteQueue:             "debrid/service.go Service.QueueDownload",
	SiteAcquireCachedOnly: "debrid/service.go Service.acquireOn",
	SiteEntryAcquire:      "debrid/service.go entry.acquire",
	SiteReserve:           "debrid/pacing.go accountPacer.reserve",
	SiteRemembered:        "debrid/answers.go accountPacer.lockHash",
	SiteOnDemandOpen:      "debrid/direct.go Service.directPayload",
	SiteOnDemandRenew:     "debrid/engine.go remoteFile.renewExpiredLink",
	SiteListWarm:          "debrid/indexer.go Indexer.warmAccountLists",
	SiteSeasonPack:        "debrid/indexer.go Indexer.SearchWith",
	SiteHintsPlay:         "debrid/cache_hints.go Indexer.askCacheHints",
	SiteHintsSearch:       "debrid/indexer.go Indexer.FinishSearch",
	SiteShare:             "newznab/api_limits.go Client.speculativeRoom",
	SiteCeiling:           "newznab/store.go Client.reserve",
	SitePace:              "newznab/pacer.go paceClassFor",
	SiteCacheOnly:         "newznab/client.go Client.Search",
	SiteRescueClient:      "newznab/client.go Client.SearchRescue",
	SiteRescueManager:     "newznab/manager.go Manager.SearchRescueWith",
	SiteGrab:              "newznab/client.go Client.fetchNZB",
	SiteBurst:             "cardigann/search.go Runner.Search",
}

type parsedPackage struct {
	files map[string]*ast.File
	funcs map[string]*ast.FuncDecl // by Type.Method or name
}

func funcKey(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	t := fd.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	switch x := t.(type) {
	case *ast.IndexExpr:
		t = x.X
	case *ast.IndexListExpr:
		t = x.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}

func parsePackage(t *testing.T, dir string) parsedPackage {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join("..", dir))
	if err != nil {
		t.Fatal(err)
	}
	p := parsedPackage{files: map[string]*ast.File{}, funcs: map[string]*ast.FuncDecl{}}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join("..", dir, name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		p.files[name] = f
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				p.funcs[funcKey(fd)] = fd
			}
		}
	}
	return p
}

// laneSel reports whether e is lane.<name>, returning the name.
func laneSel(e ast.Expr) (string, bool) {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	id, ok := sel.X.(*ast.Ident)
	return sel.Sel.Name, ok && id.Name == "lane"
}

// reporters finds the package's helpers that hand a site parameter to
// lane.Shadow, directly or through another helper: name -> the index of
// that parameter.
func reporters(p parsedPackage) map[string]int {
	out := map[string]int{}
	for changed := true; changed; {
		changed = false
		for name, fd := range p.funcs {
			if _, ok := out[name]; ok || fd.Recv != nil {
				continue
			}
			idx, params := 0, map[string]int{}
			for _, f := range fd.Type.Params.List {
				for _, n := range f.Names {
					if s, ok := laneSel(f.Type); ok && s == "Site" {
						params[n.Name] = idx
					}
					idx++
				}
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				pos, ok := siteArg(call, out)
				if !ok || pos >= len(call.Args) {
					return true
				}
				if id, ok := call.Args[pos].(*ast.Ident); ok {
					if i, ok := params[id.Name]; ok {
						out[name], changed = i, true
					}
				}
				return true
			})
		}
	}
	return out
}

// siteArg is the position of the site argument when call reports a site:
// lane.Shadow, or a reporter helper.
func siteArg(call *ast.CallExpr, rep map[string]int) (int, bool) {
	if s, ok := laneSel(call.Fun); ok && s == "Shadow" {
		return 0, true
	}
	if id, ok := call.Fun.(*ast.Ident); ok {
		i, ok := rep[id.Name]
		return i, ok
	}
	return 0, false
}

// reported lists the sites fd reports (a lane.Site constant in the site
// position of a reporting call), the lane.Site constants it names anywhere
// else, and the package functions it calls.
func reported(fd *ast.FuncDecl, rep map[string]int) (sites map[string]int, stray, calls map[string]bool) {
	sites, stray, calls = map[string]int{}, map[string]bool{}, map[string]bool{}
	inSite := map[ast.Expr]bool{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			if pos, ok := siteArg(x, rep); ok && pos < len(x.Args) {
				if s, ok := laneSel(x.Args[pos]); ok && strings.HasPrefix(s, "Site") {
					sites[s]++
					inSite[x.Args[pos]] = true
				}
			}
			if id, ok := x.Fun.(*ast.Ident); ok {
				calls[id.Name] = true
			}
		case *ast.SelectorExpr:
			if s, ok := laneSel(x); ok && strings.HasPrefix(s, "Site") && s != "Site" && !inSite[x] {
				stray[s] = true
			}
		}
		return true
	})
	return sites, stray, calls
}

// TestEverySiteCallsShadow parses the gate packages: each site's function
// passes its Site constant to lane.Shadow, or to a helper that hands it on,
// itself or in a site-specific helper it calls; no Site constant is used
// anywhere but as that argument, and only at its own site.
func TestEverySiteCallsShadow(t *testing.T) {
	if len(siteHomes) != int(numSites) {
		t.Fatalf("siteHomes lists %d sites, there are %d", len(siteHomes), numSites)
	}
	type where struct{ dir, fn string }
	reportedIn := map[string][]where{}
	pkgs := map[string]parsedPackage{}
	reps := map[string]map[string]int{}
	for _, dir := range []string{"debrid", "newznab", "cardigann"} {
		p := parsePackage(t, dir)
		pkgs[dir], reps[dir] = p, reporters(p)
		for key, fd := range p.funcs {
			sites, stray, _ := reported(fd, reps[dir])
			for s := range stray {
				t.Errorf("%s %s names %s outside a report", dir, key, s)
			}
			for s := range sites {
				reportedIn[s] = append(reportedIn[s], where{dir, key})
			}
		}
	}
	for s, home := range siteHomes {
		name := siteConstName(s)
		f := strings.Fields(home)
		path, fn, want := f[0], f[1], 1
		if len(f) > 2 {
			want, _ = strconv.Atoi(f[2])
		}
		dir, file, _ := strings.Cut(path, "/")
		p := pkgs[dir]
		fd := p.funcs[fn]
		if fd == nil {
			t.Errorf("%s: %s has no function %s", s, dir, fn)
			continue
		}
		if f := p.files[file]; f == nil || fd.Pos() < f.Pos() || fd.Pos() > f.End() {
			t.Errorf("%s: %s is not in %s", s, fn, file)
		}
		sites, _, calls := reported(fd, reps[dir])
		if n := sites[name]; n > 0 && n != want {
			t.Errorf("%s: %s reports %s %d times, want %d", s, home, name, n, want)
		}
		ok := sites[name] > 0
		for _, w := range reportedIn[name] {
			if w.dir != dir || w.fn != fn && !calls[w.fn] {
				t.Errorf("%s is reported in %s %s, not at its site %s", name, w.dir, w.fn, home)
			}
			ok = ok || w.dir == dir && calls[w.fn]
		}
		if !ok {
			t.Errorf("%s: %s does not report %s to lane.Shadow", s, home, name)
		}
	}
}

// siteConstName maps a Site to its constant's name, from this file's
// sibling shadow.go.
func siteConstName(s Site) string {
	f, err := parser.ParseFile(token.NewFileSet(), "shadow.go", nil, 0)
	if err != nil {
		panic(err)
	}
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		i := 0
		for _, spec := range g.Specs {
			vs := spec.(*ast.ValueSpec)
			for _, n := range vs.Names {
				if strings.HasPrefix(n.Name, "Site") {
					if Site(i) == s {
						return n.Name
					}
					i++
				}
			}
		}
	}
	return ""
}
