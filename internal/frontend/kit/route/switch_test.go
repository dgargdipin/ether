package route

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// answer serves its name and what Selected reports for the request.
func answer(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rt, ok := Selected(r)
		w.Header().Set("X-Selected", rt.Method+" "+rt.Pattern)
		if !ok {
			w.Header().Set("X-Selected", "none")
		}
		_, _ = w.Write([]byte(name))
	})
}

func serve(h http.Handler, method, path string) (body, selected string) {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w.Body.String(), w.Header().Get("X-Selected")
}

func TestSwitchSelectsFirstMatchingBranch(t *testing.T) {
	s := NewSwitch(TrimmedSegments, answer("next"))
	s.Handle(http.MethodGet, "/", answer("root"))
	s.Handle(http.MethodPost, "/validate", answer("validate"))
	s.Handle("*", "/validate", answer("validate 405"))
	s.Handle(http.MethodGet, "/{id}", answer("get"))
	s.Handle(http.MethodGet, "/{id}/files/{path...}", answer("files"))
	s.HandleWhen(http.MethodGet, "/{id}/calls", NonEmpty("id"), answer("calls"))
	s.Handle("*", "/{id}/calls", answer("calls fallback"))
	for _, tc := range []struct{ method, path, body, selected string }{
		{"GET", "/", "root", "GET /"},
		{"HEAD", "/", "next", "none"}, // no implicit HEAD
		{"POST", "/validate", "validate", "POST /validate"},
		{"GET", "/validate", "validate 405", "* /validate"},
		{"GET", "/x", "get", "GET /{id}"},
		{"GET", "/x/", "get", "GET /{id}"},
		{"GET", "/x/files", "next", "none"}, // {path...} needs a segment
		{"GET", "/x/files/a/b", "files", "GET /{id}/files/{path...}"},
		{"GET", "/x/calls", "calls", "GET /{id}/calls"},
		{"GET", "/x/y/z", "next", "none"},
	} {
		body, selected := serve(s, tc.method, tc.path)
		if body != tc.body || selected != tc.selected {
			t.Errorf("%s %s = %q %q, want %q %q", tc.method, tc.path, body, selected, tc.body, tc.selected)
		}
	}
}

func TestLeafPreservesInheritedPathValue(t *testing.T) {
	h := Leaf(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.PathValue("path")))
	}))
	r := httptest.NewRequest(http.MethodGet, "/tail", nil)
	r.SetPathValue("path", "from parent")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if got := w.Body.String(); got != "from parent" {
		t.Fatalf("path value = %q, want inherited value", got)
	}
}

func TestSwitchSetsPathValuesAndGuardRequest(t *testing.T) {
	type key struct{}
	s := NewSwitch(Segments, http.NotFoundHandler())
	s.HandleWhen(http.MethodGet, "/{id}/files/{path...}", func(r *http.Request) (*http.Request, bool) {
		if r.PathValue("id") == "skip" {
			return r, false
		}
		return r.WithContext(context.WithValue(r.Context(), key{}, "looked up "+r.PathValue("id"))), true
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.PathValue("id") + "|" + r.PathValue("path") + "|" + r.Context().Value(key{}).(string)))
	}))
	s.HandleFunc("*", "/{id}/files/{path...}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("unguarded " + r.PathValue("id")))
	})
	if body, _ := serve(s, "GET", "/a/files/b/c/"); body != "a|b/c/|looked up a" {
		t.Fatalf("body = %q", body)
	}
	if body, _ := serve(s, "GET", "/skip/files/b"); body != "unguarded skip" {
		t.Fatalf("refused guard: body = %q", body)
	}
}

func TestFallbackCarriesNoIdentity(t *testing.T) {
	inner := NewSwitch(TrimmedSegments, answer("inner next"))
	inner.Handle(http.MethodGet, "/a", answer("a"))
	outer := NewSwitch(TrimmedSegments, answer("outer next"))
	outer.Handle("*", "/{x...}", inner)
	if body, selected := serve(outer, "GET", "/a"); body != "a" || selected != "GET /a" {
		t.Fatalf("got %q %q", body, selected)
	}
	if body, selected := serve(outer, "GET", "/b"); body != "inner next" || selected != "none" {
		t.Fatalf("fallback got %q %q", body, selected)
	}
}

func TestSelectedJoinsStrippedPrefixesWithSwitchAndMux(t *testing.T) {
	mgr := new(Mux)
	mgr.Handle("GET /{id}/calls", answer("mux calls"))
	s := NewSwitch(TrimmedSegments, mgr)
	s.Handle(http.MethodGet, "/{draft}/views", answer("draft views"))
	top := new(Mux)
	top.Handle("/api/plugins/", StripPrefix("/api/plugins", s))
	top.Handle("GET /api/status", answer("status"))
	for _, tc := range []struct{ method, path, body, selected string }{
		{"GET", "/api/status", "status", "GET /api/status"},
		{"HEAD", "/api/status", "status", "GET /api/status"},
		{"GET", "/api/plugins/x/views", "draft views", "GET /api/plugins/{draft}/views"},
		{"GET", "/api/plugins/x/calls", "mux calls", "GET /api/plugins/{id}/calls"},
	} {
		body, selected := serve(top, tc.method, tc.path)
		if body != tc.body || selected != tc.selected {
			t.Errorf("%s %s = %q %q, want %q %q", tc.method, tc.path, body, selected, tc.body, tc.selected)
		}
	}
	w := httptest.NewRecorder()
	top.ServeHTTP(w, httptest.NewRequest("GET", "/api/plugins/x/nope", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unmatched = %d", w.Code)
	}
}

func TestLeafServesEveryPath(t *testing.T) {
	l := Leaf(answer("leaf"))
	for _, path := range []string{"/", "/a", "/a/b/"} {
		if body, selected := serve(l, "DELETE", path); body != "leaf" || selected != "* /{path...}" {
			t.Errorf("%s = %q %q", path, body, selected)
		}
	}
}

func TestSwitchRejectsDuplicateAndInvalidRoutes(t *testing.T) {
	next := new(Mux)
	next.Handle("GET /{id}/calls", answer("mux"))
	for name, add := range map[string]func(*Switch){
		"duplicate":      func(s *Switch) { s.Handle("GET", "/a", answer("")); s.Handle("GET", "/a", answer("")) },
		"duplicate next": func(s *Switch) { s.Handle("GET", "/{id}/calls", answer("")) },
		"tail not last":  func(s *Switch) { s.Handle("GET", "/{a...}/b", answer("")) },
		"relative":       func(s *Switch) { s.Handle("GET", "a", answer("")) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			add(NewSwitch(TrimmedSegments, next))
		}()
	}
}

func TestFallbackReportsNext(t *testing.T) {
	next := new(Mux)
	s := NewSwitch(TrimmedSegments, next)
	if got, ok := Fallback(Wrap(s, func(h http.Handler) http.Handler { return h })); !ok || got != http.Handler(next) {
		t.Fatalf("Fallback = %v %v", got, ok)
	}
	if _, ok := Fallback(next); ok {
		t.Fatal("a Mux has no fallback")
	}
	if got, ok := Fallback(NewSwitch(TrimmedSegments, nil)); !ok || got != nil {
		t.Fatalf("nil next: %v %v", got, ok)
	}
}

func TestSelectsListsBranchesThenNext(t *testing.T) {
	next := new(Mux)
	next.Handle("GET /{id}", answer(""))
	s := NewSwitch(TrimmedSegments, next)
	s.Handle("*", "/a", answer(""))
	routes, ok := Selects(s)
	var got []string
	for _, rt := range routes {
		got = append(got, rt.Method+" "+rt.Pattern)
	}
	if !ok || strings.Join(got, ",") != "* /a,GET /{id}" {
		t.Fatalf("Selects = %v %v", got, ok)
	}
	if _, ok := Registered(s); ok {
		t.Fatal("a Switch is not part of the Routes inventory")
	}
}

func TestDecorateLeavesWrapsRegisteredHandlers(t *testing.T) {
	var seen []string
	restore := DecorateLeaves(func(rt Route, h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, _ := Selected(r)
			seen = append(seen, rt.Method+" "+rt.Pattern+" => "+got.Method+" "+got.Pattern)
			h.ServeHTTP(w, r)
		})
	})
	s := NewSwitch(TrimmedSegments, http.NotFoundHandler())
	s.Handle(http.MethodGet, "/{id}", answer("get"))
	m := new(Mux)
	m.Handle("/api/", StripPrefix("/api", s))
	restore()
	undecorated := NewSwitch(TrimmedSegments, http.NotFoundHandler())
	undecorated.Handle(http.MethodGet, "/{id}", answer("get"))
	serve(m, "GET", "/api/x")
	serve(undecorated, "GET", "/x")
	if strings.Join(seen, ";") != "* /api/ => * /api/;GET /{id} => GET /api/{id}" {
		t.Fatalf("seen %q", seen)
	}
}

func TestRefusedGuardLeavesCallerPathValues(t *testing.T) {
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(r.PathValue("draft"))) })
	s := NewSwitch(TrimmedSegments, echo)
	s.HandleWhen(http.MethodGet, "/{draft}/calls", func(r *http.Request) (*http.Request, bool) { return r, false }, answer("draft"))
	r := httptest.NewRequest(http.MethodGet, "/missing/calls", nil)
	r.SetPathValue("draft", "seeded")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Body.String() != "seeded" || r.PathValue("draft") != "seeded" {
		t.Fatalf("fallback saw %q, caller has %q", w.Body.String(), r.PathValue("draft"))
	}
}

func TestFallbackUnderServeMuxCarriesNoIdentity(t *testing.T) {
	s := NewSwitch(TrimmedSegments, answer("next"))
	s.Handle(http.MethodGet, "/a", answer("a"))
	top := new(Mux)
	top.Handle("/api/x/", s) // mounted without StripPrefix
	if body, selected := serve(top, "GET", "/api/x/b"); body != "next" || selected != "none" {
		t.Fatalf("fallback got %q %q", body, selected)
	}
	// A Switch below a ServeMux route that a parent Switch's branch holds.
	s2 := NewSwitch(TrimmedSegments, answer("next"))
	s2.Handle(http.MethodGet, "/api/y/a", answer("a"))
	inner := http.NewServeMux()
	inner.Handle("/api/y/", s2)
	outer := NewSwitch(TrimmedSegments, answer("outer next"))
	outer.Handle("*", "/{rest...}", inner)
	if body, selected := serve(outer, "GET", "/api/y/b"); body != "next" || selected != "none" {
		t.Fatalf("inner fallback got %q %q", body, selected)
	}
	if body, selected := serve(outer, "GET", "/api/y/a"); body != "a" || selected != "GET /api/y/a" {
		t.Fatalf("inner branch got %q %q", body, selected)
	}
}

func TestDecorateLeavesScopes(t *testing.T) {
	var got []string
	mark := func(tag string) func(Route, http.Handler) http.Handler {
		return func(rt Route, h http.Handler) http.Handler { got = append(got, tag+" "+rt.Pattern); return h }
	}
	outer := DecorateLeaves(mark("outer"))
	inner := DecorateLeaves(mark("inner"))
	NewSwitch(TrimmedSegments, http.NotFoundHandler()).Handle("GET", "/a", answer(""))
	inner()
	inner() // a second restore changes nothing
	NewSwitch(TrimmedSegments, http.NotFoundHandler()).Handle("GET", "/b", answer(""))
	nothing := DecorateLeaves(nil)
	NewSwitch(TrimmedSegments, http.NotFoundHandler()).Handle("GET", "/c", answer(""))
	nothing()
	outer()
	NewSwitch(TrimmedSegments, http.NotFoundHandler()).Handle("GET", "/d", answer(""))
	if strings.Join(got, ",") != "inner /a,outer /b" {
		t.Fatalf("decorated %q", got)
	}
}

func TestInnerServeMuxWithTheSamePatternIsSeen(t *testing.T) {
	// A Switch branch between two ServeMux routes with the same pattern.
	inner := http.NewServeMux()
	inner.Handle("/x/", answer("inner"))
	s := NewSwitch(TrimmedSegments, answer("next"))
	s.Handle("*", "/{rest...}", inner)
	top := http.NewServeMux()
	top.Handle("/x/", s)
	if body, selected := serve(top, "GET", "/x/a"); body != "inner" || selected != "* /x/" {
		t.Fatalf("through a branch got %q %q", body, selected)
	}
	// A Switch fallback between them.
	innerRoot := http.NewServeMux()
	innerRoot.Handle("/", answer("inner root"))
	miss := NewSwitch(TrimmedSegments, innerRoot)
	miss.Handle(http.MethodPost, "/only", answer("only"))
	root := http.NewServeMux()
	root.Handle("/", miss)
	if body, selected := serve(root, "GET", "/a"); body != "inner root" || selected != "* /" {
		t.Fatalf("through a fallback got %q %q", body, selected)
	}
	// StripPrefix between them.
	stripped := http.NewServeMux()
	stripped.Handle("/x/", StripPrefix("/x", inner))
	if body, selected := serve(stripped, "GET", "/x/x/a"); body != "inner" || selected != "* /x/x/" {
		t.Fatalf("through StripPrefix got %q %q", body, selected)
	}
}

func TestGuardReturningANewRequestKeepsTheIdentity(t *testing.T) {
	s := NewSwitch(TrimmedSegments, answer("next"))
	s.HandleWhen(http.MethodGet, "/a", func(r *http.Request) (*http.Request, bool) {
		return httptest.NewRequest(http.MethodGet, "/a", nil), true
	}, answer("a"))
	top := new(Mux)
	top.Handle("/api/", StripPrefix("/api", s))
	if body, selected := serve(top, "GET", "/api/a"); body != "a" || selected != "GET /api/a" {
		t.Fatalf("got %q %q", body, selected)
	}
}

func TestOpaqueGivesAChiSubtreeOneIdentity(t *testing.T) {
	c := chi.NewRouter()
	c.Method(http.MethodGet, "/settings", answer("get"))
	c.Method(http.MethodPut, "/settings", answer("put"))
	c.NotFound(answer("chi 404").ServeHTTP)
	s := NewSwitch(Segments, Opaque(c))
	s.Handle(http.MethodPost, "/translate", answer("translate"))
	top := new(Mux)
	top.Handle("/api/d/", StripPrefix("/api/d", s))
	top.Handle("/api/c/", StripPrefix("/api/c", OpaqueChi(c)))
	if _, ok := OpaqueChi(http.NotFoundHandler()).(*Switch); ok {
		t.Fatal("OpaqueChi wrapped a handler that is not chi")
	}
	for _, tc := range []struct{ method, path, body, selected string }{
		{"GET", "/api/d/settings", "get", "* /api/d/{path...}"},
		{"PUT", "/api/d/settings", "put", "* /api/d/{path...}"},
		{"GET", "/api/d/nope", "chi 404", "* /api/d/{path...}"},
		{"POST", "/api/d/translate", "translate", "POST /api/d/translate"},
		{"GET", "/api/c/settings", "get", "* /api/c/{path...}"},
	} {
		body, selected := serve(top, tc.method, tc.path)
		if body != tc.body || selected != tc.selected {
			t.Errorf("%s %s = %q %q, want %q %q", tc.method, tc.path, body, selected, tc.body, tc.selected)
		}
	}
}
