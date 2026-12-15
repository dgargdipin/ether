package route

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
)

// Mux is a ServeMux whose registrations can also be enumerated. Register
// routes during construction, before publishing the handler.
type Mux struct {
	mux    http.ServeMux
	routes []Route
}

// Mount defers a request's route gate to the mounted router.
func Mount(h http.Handler) http.Handler {
	return mounted{h}
}

type mounted struct{ http.Handler }

func (m *Mux) Handle(pattern string, handler http.Handler) {
	method, path, hasMethod := strings.Cut(pattern, " ")
	if !hasMethod {
		method, path = "*", pattern
	}
	rt := Route{Method: method, Pattern: path}
	_, mount := handler.(mounted)
	handler = decorate(rt, handler)
	if !mount {
		handler = gated(handler)
	}
	m.mux.Handle(pattern, handler)
	m.routes = append(m.routes, rt)
}

func (m *Mux) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	m.Handle(pattern, http.HandlerFunc(handler))
}

func (m *Mux) ServeHTTP(w http.ResponseWriter, r *http.Request) { m.mux.ServeHTTP(w, r) }

func (m *Mux) Routes() []Route { return append([]Route(nil), m.routes...) }

// GuardMux applies a route gate to a standard ServeMux using its own matcher.
// The mux is immutable once mounted. It still sets its normal path values
// when serving the request and handles redirects and method mismatches.
func GuardMux(m *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, gatedRequest := r.Context().Value(gateKey{}).(routeGate); gatedRequest {
			_, pattern := m.Handler(r)
			r.Pattern = pattern
			gated(m).ServeHTTP(w, r)
			return
		}
		m.ServeHTTP(w, r)
	})
}

// OpaqueChi returns Opaque(h) for a chi router and h otherwise. chi
// records patterns without methods, so its subtree gets one identity.
func OpaqueChi(h http.Handler) http.Handler {
	if router, ok := h.(chi.Routes); ok {
		return OpaqueChiWith(router, h)
	}
	return h
}

// OpaqueChiWith retains the existing subtree identity for console requests
// and uses the chi router's method and leaf pattern for a route gate. h may
// wrap router for response handling but must serve the request unchanged.
func OpaqueChiWith(router chi.Routes, h http.Handler) *Switch {
	s := Opaque(h)
	s.chiRouter = router
	return s
}

func serveGatedChi(router chi.Routes, h http.Handler, w http.ResponseWriter, r *http.Request) {
	if gate, ok := r.Context().Value(gateKey{}).(routeGate); ok {
		path := r.URL.Path
		if r.URL.RawPath != "" {
			path = r.URL.RawPath
		}
		ctx := chi.NewRouteContext()
		pattern := router.Find(ctx, r.Method, path)
		rt := Route{}
		if pattern != "" {
			cur, _ := currentSelection(r)
			rt = Route{Method: r.Method, Pattern: joinPattern(cur.prefix, pattern)}
		}
		if !gate(w, r, rt) {
			return
		}
	}
	h.ServeHTTP(w, r)
}

// Registered returns the inventory of a handler that exposes its registrations.
func Registered(h http.Handler) ([]Route, bool) {
	if h, ok := h.(wrapped); ok {
		return Registered(h.inner)
	}
	if source, ok := h.(interface{ Routes() []Route }); ok {
		return source.Routes(), true
	}
	if router, ok := h.(chi.Routes); ok {
		var routes []Route
		err := chi.Walk(router, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			routes = append(routes, Route{Method: method, Pattern: pattern})
			return nil
		})
		return routes, err == nil
	}
	return nil, false
}

// Operations enumerates HTTP registrations for documentation. Unlike
// Selected, it can look inside a router with an opaque authorization identity.
// A leaf without enumerable methods retains its method-less registration.
func Operations(h http.Handler) []Route {
	switch h := h.(type) {
	case wrapped:
		return Operations(h.inner)
	case *Switch:
		var routes []Route
		for _, branch := range h.branches {
			if branch.pinned {
				if inner := Operations(branch.handler); len(inner) > 0 {
					routes = append(routes, inner...)
					continue
				}
			}
			routes = append(routes, branch.route)
		}
		return append(routes, Operations(h.next)...)
	default:
		routes, _ := Registered(h)
		return routes
	}
}
