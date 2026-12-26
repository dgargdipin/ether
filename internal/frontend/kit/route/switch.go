package route

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/go-chi/chi/v5"
)

// Switch is an ordered dispatcher for routes that a ServeMux pattern cannot
// express. The first branch whose method, pattern and guard accept the
// request serves it, and that branch's route becomes the request's Selected
// identity, so the identity and the handler are chosen by the same match.
//
// Patterns are matched against the segments returned by the Switch's split
// function, so each dispatcher keeps its own path normalisation. "/" is no
// segments, a literal matches one segment exactly, {name} matches any one
// segment (which may be empty), and a final {name...} matches the remaining
// segments, one or more, joined with "/". Captures are set as path values.
// Method "*" matches any method; there is no implicit HEAD for GET.
// A request that no branch accepts goes to next with no identity; a nil next
// is allowed for callers that never fall through.
type Switch struct {
	split     func(*http.Request) []string
	branches  []branch
	next      http.Handler
	chiRouter chi.Routes
}

type branch struct {
	route   Route
	parts   []string
	guard   func(*http.Request) (*http.Request, bool)
	handler http.Handler
	pinned  bool // Opaque: patterns recorded below do not replace the route
}

// NewSwitch returns an empty Switch. split turns a request into the path
// segments the patterns are matched against; next serves requests that no
// branch accepts.
func NewSwitch(split func(*http.Request) []string, next http.Handler) *Switch {
	if split == nil {
		panic("route: switch needs a split function")
	}
	return &Switch{split: split, next: next}
}

// Handle adds a branch. Branches are tried in the order they are added.
func (s *Switch) Handle(method, pattern string, h http.Handler) {
	s.HandleWhen(method, pattern, nil, h)
}

// HandleFunc adds a branch served by a function.
func (s *Switch) HandleFunc(method, pattern string, h func(http.ResponseWriter, *http.Request)) {
	s.HandleWhen(method, pattern, nil, http.HandlerFunc(h))
}

// HandleWhen adds a branch that also requires guard to accept the request.
// The guard sees the request with the branch's path values set; it returns
// the request the handler should get (for example with a looked-up record
// in its context), so a lookup made to decide is the one the handler uses.
// A refused request continues with the next branch, unchanged.
func (s *Switch) HandleWhen(method, pattern string, guard func(*http.Request) (*http.Request, bool), h http.Handler) {
	rt := Route{Method: method, Pattern: pattern}
	parts, err := patternParts(pattern)
	if err != nil || method == "" || h == nil {
		panic(fmt.Sprintf("route: invalid branch %s %s", method, pattern))
	}
	existing, _ := Selects(s)
	for _, other := range existing {
		if other == rt {
			panic(fmt.Sprintf("route: duplicate route %s %s", method, pattern))
		}
	}
	s.branches = append(s.branches, branch{route: rt, parts: parts, guard: guard, handler: decorate(rt, h)})
}

func patternParts(pattern string) ([]string, error) {
	if !strings.HasPrefix(pattern, "/") {
		return nil, fmt.Errorf("pattern must start with /")
	}
	if pattern == "/" {
		return nil, nil
	}
	parts := strings.Split(pattern[1:], "/")
	for i, p := range parts {
		if strings.ContainsAny(p, "{}") {
			if !strings.HasPrefix(p, "{") || !strings.HasSuffix(p, "}") || len(p) < 3 {
				return nil, fmt.Errorf("invalid parameter %q", p)
			}
			if strings.HasSuffix(p, "...}") && i != len(parts)-1 {
				return nil, fmt.Errorf("%q must be last", p)
			}
		}
	}
	return parts, nil
}

// match reports whether segs fit the branch pattern and returns its
// captures as name, value pairs.
func (b *branch) match(segs []string) ([]string, bool) {
	var values []string
	for i, p := range b.parts {
		if strings.HasPrefix(p, "{") {
			name := p[1 : len(p)-1]
			if rest, ok := strings.CutSuffix(name, "..."); ok {
				if i >= len(segs) {
					return nil, false
				}
				return append(values, rest, strings.Join(segs[i:], "/")), true
			}
			if i >= len(segs) {
				return nil, false
			}
			values = append(values, name, segs[i])
			continue
		}
		if i >= len(segs) || segs[i] != p {
			return nil, false
		}
	}
	return values, len(segs) == len(b.parts)
}

func (s *Switch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	segs := s.split(r)
	cur, _ := currentSelection(r)
	for i := range s.branches {
		b := &s.branches[i]
		if b.route.Method != "*" && b.route.Method != r.Method {
			continue
		}
		values, ok := b.match(segs)
		if !ok {
			continue
		}
		// Path values live in storage a shallow copy shares with r, so a
		// request that gets captures is cloned: a refused guard must leave
		// the caller's values as they were.
		selected := r
		if len(values) > 0 {
			selected = clonePathValues(r)
		}
		for j := 0; j < len(values); j += 2 {
			selected.SetPathValue(values[j], values[j+1])
		}
		if b.guard != nil {
			if selected, ok = b.guard(selected); !ok {
				continue
			}
		}
		// The identity goes on the request the guard returned.
		rt := Route{Method: b.route.Method, Pattern: joinPattern(cur.prefix, b.route.Pattern)}
		selected = withSelection(selected, cur.then(selection{prefix: cur.prefix, route: rt, ok: true, pinned: b.pinned}))
		if s.chiRouter != nil {
			serveGatedChi(s.chiRouter, b.handler, w, selected)
		} else {
			perftrace.Route(selected, rt.Method, rt.Pattern)
			gated(b.handler).ServeHTTP(w, selected)
		}
		return
	}
	// A fallback never answers under an identity a parent selected.
	r = withSelection(r, cur.then(selection{prefix: cur.prefix}))
	if mux, ok := s.next.(*http.ServeMux); ok {
		GuardMux(mux).ServeHTTP(w, r)
		return
	}
	if _, ok := Selects(s.next); ok {
		s.next.ServeHTTP(w, r)
		return
	}
	if s.next != nil {
		gated(s.next).ServeHTTP(w, r)
	}
}

type gateKey struct{}
type routeGate func(http.ResponseWriter, *http.Request, Route) bool

// WithGate checks the route that will serve a request before its handler runs.
func WithGate(r *http.Request, gate func(http.ResponseWriter, *http.Request, Route) bool) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), gateKey{}, routeGate(gate)))
}

func gated(h http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if gate, ok := r.Context().Value(gateKey{}).(routeGate); ok {
			rt, _ := Selected(r)
			if !gate(w, r, rt) {
				return
			}
		}
		h.ServeHTTP(w, r)
	}
}

// Clone is the public way to isolate the standard library's path values.
// Leave the request data shared, as with WithContext, so matching does not
// copy arbitrarily large headers, trailers or parsed forms.
func clonePathValues(r *http.Request) *http.Request {
	pathRequest := *r
	pathRequest.URL = nil
	pathRequest.Header, pathRequest.Trailer, pathRequest.TransferEncoding = nil, nil, nil
	pathRequest.Form, pathRequest.PostForm, pathRequest.MultipartForm = nil, nil, nil
	cloned := pathRequest.Clone(r.Context())
	cloned.URL = r.URL
	cloned.Header, cloned.Trailer, cloned.TransferEncoding = r.Header, r.Trailer, r.TransferEncoding
	cloned.Form, cloned.PostForm, cloned.MultipartForm = r.Form, r.PostForm, r.MultipartForm
	return cloned
}

// Selects lists the routes a Switch can select, followed by those of the
// Switch or Mux it falls through to; it sees through Wrap. The second
// result is false for any other handler.
func Selects(h http.Handler) ([]Route, bool) {
	switch h := h.(type) {
	case *Switch:
		routes := make([]Route, 0, len(h.branches))
		for _, b := range h.branches {
			routes = append(routes, b.route)
		}
		next, _ := Selects(h.next)
		return append(routes, next...), true
	case *Mux:
		return h.Routes(), true
	case wrapped:
		return Selects(h.inner)
	}
	return nil, false
}

// Fallback returns the handler a Switch passes unaccepted requests to,
// seeing through Wrap. The second result is false for any other handler.
func Fallback(h http.Handler) (http.Handler, bool) {
	switch h := h.(type) {
	case *Switch:
		return h.next, true
	case wrapped:
		return Fallback(h.inner)
	}
	return nil, false
}

// Opaque gives a router whose own patterns are not route identities, such
// as chi (which records patterns without methods), one identity for its
// whole subtree: "* /{path...}" at its mount, like Leaf. Patterns the router
// records below do not replace it, and neither does a Switch or StripPrefix
// inside it.
func Opaque(h http.Handler) *Switch {
	s := Leaf(h)
	s.branches[0].pinned = true
	return s
}

// Leaf gives a single handler serving a whole mount the identity
// "* /{path...}" at that mount, without changing what it serves.
func Leaf(h http.Handler) *Switch {
	s := NewSwitch(func(*http.Request) []string { return nil }, http.NotFoundHandler())
	rt := Route{Method: "*", Pattern: "/{path...}"}
	s.branches = []branch{{route: rt, handler: decorate(rt, h)}}
	return s
}

type selectionKey struct{}

// selection is the identity a Switch chose for a request, with the prefixes
// StripPrefix removed on the way. Requests carrying one have Pattern
// cleared, so any ServeMux that matches below sets a pattern that is seen,
// even one equal to a pattern matched above.
type selection struct {
	prefix string
	route  Route
	ok     bool
	pinned bool
}

func currentSelection(r *http.Request) (selection, bool) {
	s, ok := r.Context().Value(selectionKey{}).(selection)
	return s, ok
}

// then returns next unless the current identity is pinned by Opaque.
func (cur selection) then(next selection) selection {
	if cur.pinned {
		return cur
	}
	return next
}

// withSelection returns a copy of r carrying sel, with Pattern cleared.
func withSelection(r *http.Request, sel selection) *http.Request {
	r = r.WithContext(context.WithValue(r.Context(), selectionKey{}, sel))
	r.Pattern = ""
	return r
}

func joinPattern(prefix, pattern string) string {
	if prefix == "" {
		return pattern
	}
	if pattern == "/" {
		return prefix + "/"
	}
	return prefix + pattern
}

// Selected returns the identity of the route serving r: the Switch branch or
// ServeMux pattern that matched most recently, joined with the prefixes
// removed by StripPrefix on the way, or the one identity of an Opaque
// subtree. It reports false when nothing selected a route, as in a fallback.
// A ServeMux held by a branch answers its own misses under the branch.
func Selected(r *http.Request) (Route, bool) {
	cur, _ := currentSelection(r)
	if cur.pinned || r.Pattern == "" {
		return cur.route, cur.ok
	}
	method, path, hasMethod := strings.Cut(r.Pattern, " ")
	if !hasMethod {
		method, path = "*", r.Pattern
	}
	if i := strings.IndexByte(path, '/'); i > 0 {
		path = path[i:] // drop a host
	}
	return Route{Method: method, Pattern: joinPattern(cur.prefix, path)}, true
}

// StripPrefix is http.StripPrefix that also records prefix, so routes
// selected below it are reported with their full path. The identity that
// selected the mount does not carry over.
func StripPrefix(prefix string, h http.Handler) http.Handler {
	strip := http.StripPrefix(prefix, h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur, _ := currentSelection(r)
		strip.ServeHTTP(w, withSelection(r, cur.then(selection{prefix: cur.prefix + prefix})))
	})
}

var leafDecorator atomic.Pointer[func(Route, http.Handler) http.Handler]

// DecorateLeaves wraps the handler of every Switch branch and Mux route
// registered until restore is called with f, which gets the route as
// registered (without mount prefixes); a nil f decorates nothing. Tests use
// it to watch which handler serves a request while they assemble a server;
// nothing in the server sets it. It is process-wide, so a test using it must
// not run in parallel with another that builds handlers. Scopes nest:
// restore puts back the decorator that was in place before, once.
func DecorateLeaves(f func(Route, http.Handler) http.Handler) (restore func()) {
	var p *func(Route, http.Handler) http.Handler
	if f != nil {
		p = &f
	}
	prev := leafDecorator.Swap(p)
	var once sync.Once
	return func() { once.Do(func() { leafDecorator.Store(prev) }) }
}

func decorate(rt Route, h http.Handler) http.Handler {
	if f := leafDecorator.Load(); f != nil {
		return (*f)(rt, h)
	}
	return h
}

// Segments splits the request path after its leading slash: "/" is one
// empty segment and a trailing slash adds an empty last segment.
func Segments(r *http.Request) []string {
	return strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
}

// TrimmedSegments splits the request path with leading and trailing slashes
// removed; the root is no segments.
func TrimmedSegments(r *http.Request) []string {
	p := strings.Trim(r.URL.Path, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// NonEmpty is a guard accepting requests whose named path values are all
// non-empty.
func NonEmpty(names ...string) func(*http.Request) (*http.Request, bool) {
	return func(r *http.Request) (*http.Request, bool) {
		for _, name := range names {
			if r.PathValue(name) == "" {
				return r, false
			}
		}
		return r, true
	}
}

// Wrap applies middleware that does not choose routes, such as an access
// gate, to h, and keeps h's routes visible to Selects.
func Wrap(h http.Handler, middleware func(http.Handler) http.Handler) http.Handler {
	return wrapped{Handler: middleware(h), inner: h}
}

type wrapped struct {
	http.Handler
	inner http.Handler
}
