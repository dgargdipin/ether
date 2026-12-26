// Package route provides an enumerable case-insensitive protocol router.
package route

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/conform"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

type Route = conform.Route
type registered struct {
	route   Route
	parts   []string
	handler http.Handler
}
type Router struct {
	mu         sync.RWMutex
	routes     []registered
	ordered    []registered
	unmatched  func(*http.Request, int)
	fallback   func(http.ResponseWriter, *http.Request, int)
	middleware func(Route, http.Handler) http.Handler
}

// SetMiddleware wraps each matched route after its path parameters are set.
func (r *Router) SetMiddleware(m func(Route, http.Handler) http.Handler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.middleware = m
}

// SetUnmatched installs an optional observer for 404 and 405 responses. The
// observer is called without the router lock and must redact and rate-limit
// any request information it records.
func (r *Router) SetUnmatched(observer func(*http.Request, int)) {
	r.mu.Lock()
	r.unmatched = observer
	r.mu.Unlock()
}

// SetFallback customizes unmatched responses for protocols with structured errors.
func (r *Router) SetFallback(handler func(http.ResponseWriter, *http.Request, int)) {
	r.mu.Lock()
	r.fallback = handler
	r.mu.Unlock()
}

// Handle registers a literal/parameter route. Parameters use {name}; a final
// {name...} captures the remaining path. Duplicate patterns are rejected.
func (r *Router) Handle(method, pattern string, h http.Handler) error {
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" || !strings.HasPrefix(pattern, "/") || h == nil {
		return fmt.Errorf("invalid route")
	}
	parts := strings.Split(strings.TrimPrefix(pattern, "/"), "/")
	seen := map[string]bool{}
	for i, p := range parts {
		if strings.ContainsAny(p, "{}") {
			if !strings.HasPrefix(p, "{") || !strings.HasSuffix(p, "}") {
				return fmt.Errorf("invalid parameter")
			}
			name := p[1 : len(p)-1]
			tail := strings.HasSuffix(name, "...")
			name = strings.TrimSuffix(name, "...")
			if name == "" || strings.ContainsAny(name, "{}") || seen[name] || (tail && i != len(parts)-1) {
				return fmt.Errorf("invalid parameter")
			}
			seen[name] = true
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.routes {
		if e.route.Method == method && strings.EqualFold(e.route.Pattern, pattern) {
			return fmt.Errorf("duplicate route")
		}
	}
	r.routes = append(r.routes, registered{Route{Method: method, Pattern: pattern}, parts, h})
	r.ordered = append([]registered(nil), r.routes...)
	sort.SliceStable(r.ordered, func(i, j int) bool { return moreSpecific(r.ordered[i].parts, r.ordered[j].parts) })
	return nil
}

// moreSpecific ranks literals ahead of parameters and tail captures. An
// exact end outranks a tail capture that could match an empty remainder.
// Registration order breaks ties; Routes retains registration order.
func moreSpecific(a, b []string) bool {
	rank := func(part string) int {
		if !strings.HasPrefix(part, "{") {
			return 3
		}
		if strings.HasSuffix(part, "...}") {
			return 1
		}
		return 2
	}
	for i := 0; i < len(a) && i < len(b); i++ {
		if ar, br := rank(a[i]), rank(b[i]); ar != br {
			return ar > br
		}
	}
	return len(a) < len(b)
}
func (r *Router) Routes() []Route {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Route, len(r.routes))
	for i, e := range r.routes {
		out[i] = e.route
	}
	return out
}
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.RLock()
	entries := append([]registered(nil), r.ordered...)
	unmatched := r.unmatched
	fallback := r.fallback
	middleware := r.middleware
	r.mu.RUnlock()
	served, methodMismatch := r.serve(w, req, entries, middleware)
	// Like the ASP.NET servers these frontends emulate, a trailing slash
	// is ignored when the exact path matches nothing (Jellyfin for Roku
	// asks for /items/, #421). Paths that match today are untouched.
	if !served && !methodMismatch && len(req.URL.Path) > 1 && strings.HasSuffix(req.URL.Path, "/") {
		req.URL.Path = strings.TrimRight(req.URL.Path, "/")
		req.URL.RawPath = ""
		served, methodMismatch = r.serve(w, req, entries, middleware)
	}
	if served {
		return
	}
	if methodMismatch {
		if unmatched != nil {
			unmatched(req, http.StatusMethodNotAllowed)
		}
		if fallback != nil {
			fallback(w, req, http.StatusMethodNotAllowed)
			return
		}
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if unmatched != nil {
		unmatched(req, http.StatusNotFound)
	}
	if fallback != nil {
		fallback(w, req, http.StatusNotFound)
		return
	}
	http.NotFound(w, req)
}

// serve runs the first route matching req's path and method. It reports
// whether one ran, and whether a route matched the path under another method.
func (r *Router) serve(w http.ResponseWriter, req *http.Request, entries []registered, middleware func(Route, http.Handler) http.Handler) (served, methodMismatch bool) {
	parts := strings.Split(strings.TrimPrefix(req.URL.Path, "/"), "/")
	for _, e := range entries {
		values := map[string]string{}
		matched := true
		j := 0
		for i, p := range e.parts {
			if strings.HasPrefix(p, "{") {
				name := p[1 : len(p)-1]
				if strings.HasSuffix(name, "...") {
					name = strings.TrimSuffix(name, "...")
					values[name] = strings.Join(parts[j:], "/")
					j = len(parts)
					break
				}
				if j >= len(parts) || parts[j] == "" {
					matched = false
					break
				}
				values[name] = parts[j]
			} else if j >= len(parts) || !strings.EqualFold(p, parts[j]) {
				matched = false
				break
			}
			j++
			_ = i
		}
		if !matched || j != len(parts) {
			continue
		}
		if e.route.Method != req.Method {
			methodMismatch = true
			continue
		}
		for k, v := range values {
			req.SetPathValue(k, v)
		}
		h := e.handler
		if middleware != nil {
			h = middleware(e.route, h)
		}
		perftrace.Route(req, e.route.Method, e.route.Pattern)
		h.ServeHTTP(w, req)
		return true, methodMismatch
	}
	return false, methodMismatch
}

// Query returns all values for keys matching name case-insensitively.
func Query(values url.Values, name string) []string {
	var result []string
	for k, v := range values {
		if strings.EqualFold(k, name) {
			result = append(result, v...)
		}
	}
	return result
}

// SingleQuery returns the only value for name, or a valid empty result when it
// is absent. A present empty value is left for the caller to validate.
func SingleQuery(values url.Values, name string) (value string, present, valid bool) {
	switch matches := Query(values, name); len(matches) {
	case 0:
		return "", false, true
	case 1:
		return matches[0], true, true
	default:
		return "", true, false
	}
}
