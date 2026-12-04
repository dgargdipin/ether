package trackprefs

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

// Handler serves /{userID} and /{userID}/shows/{showID} (DELETE).
// Mount behind the admin owner's authentication and CSRF middleware.
func (s *Service) Handler() http.Handler {
	// The user is checked before anything else: an invalid one is a 400 on
	// every path, and the JSON content type is set once it is valid.
	h := route.NewSwitch(route.TrimmedSegments, http.HandlerFunc(serveNoRoute))
	user := func(r *http.Request) (*http.Request, bool) {
		_, ok := parseUser(r.PathValue("user"))
		return r, ok
	}
	h.HandleWhen(http.MethodGet, "/{user}/shows", user, http.HandlerFunc(s.serveMemory))
	h.HandleWhen(http.MethodDelete, "/{user}/shows/{show}", user, http.HandlerFunc(s.serveForget))
	h.HandleWhen(http.MethodGet, "/{user}", user, http.HandlerFunc(s.serveGetRules))
	h.HandleWhen(http.MethodPut, "/{user}", user, http.HandlerFunc(s.servePutRules))
	h.HandleWhen(http.MethodDelete, "/{user}", user, http.HandlerFunc(s.serveDeleteRules))
	h.HandleWhen("*", "/{user}", user, http.HandlerFunc(serveRulesMethodNotAllowed))
	return h
}

// serveNoRoute answers a path that names no route, after checking the user.
func serveNoRoute(w http.ResponseWriter, r *http.Request) {
	first, _, _ := strings.Cut(strings.Trim(r.URL.Path, "/"), "/")
	if _, ok := parseUser(first); !ok {
		http.Error(w, "invalid user", 400)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	http.NotFound(w, r)
}

func serveRulesMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	jsonUser(w, r)
	w.Header().Set("Allow", "GET, PUT, DELETE")
	w.WriteHeader(405)
}

func parseUser(s string) (int64, bool) {
	user, err := strconv.ParseInt(s, 10, 64)
	return user, err == nil && user >= 0
}

// jsonUser returns the user the route's guard accepted and sets the JSON
// content type every answer for a valid user carries.
func jsonUser(w http.ResponseWriter, r *http.Request) int64 {
	user, _ := parseUser(r.PathValue("user"))
	w.Header().Set("Content-Type", "application/json")
	return user
}

func (s *Service) serveMemory(w http.ResponseWriter, r *http.Request) {
	user := jsonUser(w, r)
	memory, err := s.Memory(r.Context(), user)
	if err != nil {
		http.Error(w, "storage unavailable", 500)
		return
	}
	json.NewEncoder(w).Encode(memory)
}

func (s *Service) serveForget(w http.ResponseWriter, r *http.Request) {
	user := jsonUser(w, r)
	show, err := strconv.ParseInt(r.PathValue("show"), 10, 64)
	if err != nil || show <= 0 {
		http.Error(w, "invalid show", 400)
		return
	}
	if err = s.Forget(r.Context(), user, show); err != nil {
		http.Error(w, "storage unavailable", 500)
		return
	}
	w.WriteHeader(204)
}

func (s *Service) serveGetRules(w http.ResponseWriter, r *http.Request) {
	user := jsonUser(w, r)
	rule, err := s.GetRules(r.Context(), user)
	if err != nil {
		http.Error(w, "storage unavailable", 500)
		return
	}
	json.NewEncoder(w).Encode(rule)
}

func (s *Service) servePutRules(w http.ResponseWriter, r *http.Request) {
	user := jsonUser(w, r)
	var rule Rules
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rule); err != nil {
		http.Error(w, "invalid rules", 400)
		return
	}
	if err := rule.Validate(); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if err := s.PutRules(r.Context(), user, rule); err != nil {
		http.Error(w, "storage unavailable", 500)
		return
	}
	json.NewEncoder(w).Encode(rule)
}

func (s *Service) serveDeleteRules(w http.ResponseWriter, r *http.Request) {
	user := jsonUser(w, r)
	if err := s.DeleteRules(r.Context(), user); err != nil {
		http.Error(w, "storage unavailable", 500)
		return
	}
	w.WriteHeader(204)
}
