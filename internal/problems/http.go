package problems

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// ServeHTTP serves the owner routes the console registers under
// /ether/api/problems (see admin.routes). It dispatches on the matched
// route pattern, so every route stays declared where the console declares
// its routes.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	pattern := r.Pattern
	if _, path, ok := strings.Cut(pattern, " "); ok {
		pattern = path
	}
	id := r.PathValue("id")
	ctx := r.Context()
	switch pattern {
	case "/api/problems":
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		page, err := s.List(ctx, Query{
			Status: q.Get("status"), Q: q.Get("q"), Type: q.Get("type"), Limit: limit, Cursor: q.Get("cursor"),
			Severity: q.Get("severity"), Area: q.Get("area"),
		})
		if errors.Is(err, errProblemStatus) || errors.Is(err, errProblemCursor) {
			writeError(w, http.StatusBadRequest, "Something went wrong. Try again.")
			return
		}
		if s.fail(w, err) {
			return
		}
		writeJSON(w, http.StatusOK, page)
	case "/api/problems/summary":
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, s.Summary(ctx))
	case "/api/problems/resolve-all":
		q := r.URL.Query()
		query := Query{Q: q.Get("q"), Type: q.Get("type"), Severity: q.Get("severity"), Area: q.Get("area")}
		// A JSON body naming ids resolves the owner's selection. No body
		// keeps the filter form.
		var body struct {
			IDs *[]string `json:"ids"`
		}
		if r.Body != nil && r.Body != http.NoBody {
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
			dec.DisallowUnknownFields()
			var extra json.RawMessage
			if err := dec.Decode(&body); err != nil || body.IDs == nil || dec.Decode(&extra) != io.EOF || len(*body.IDs) > MaxResolveIDs {
				writeError(w, http.StatusBadRequest, "Something went wrong. Try again.")
				return
			}
			for _, id := range *body.IDs {
				if id == "" {
					writeError(w, http.StatusBadRequest, "Something went wrong. Try again.")
					return
				}
			}
			query.IDs = append([]string{}, *body.IDs...)
		}
		n, err := s.ResolveAll(ctx, query)
		if s.fail(w, err) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]int{"resolved": n})
	case "/api/problems/{id}":
		p, err := s.Get(ctx, id)
		if s.fail(w, err) {
			return
		}
		writeJSON(w, http.StatusOK, p)
	case "/api/problems/{id}/resolve", "/api/problems/{id}/reopen", "/api/problems/{id}/mute":
		var err error
		switch pattern[strings.LastIndexByte(pattern, '/')+1:] {
		case "resolve":
			err = s.Resolve(ctx, id)
		case "reopen":
			err = s.Reopen(ctx, id)
		default:
			err = s.Mute(ctx, id)
		}
		if s.fail(w, err) {
			return
		}
		p, err := s.Get(ctx, id)
		if s.fail(w, err) {
			return
		}
		writeJSON(w, http.StatusOK, p)
	case "/api/problems/{id}/actions/{action}":
		err := s.RunAction(ctx, id, r.PathValue("action"))
		if errors.Is(err, errUnknownAction) {
			writeError(w, http.StatusNotFound, "This fix isn't available for this problem.")
			return
		}
		if s.fail(w, err) {
			return
		}
		p, err := s.Get(ctx, id)
		if s.fail(w, err) {
			return
		}
		writeJSON(w, http.StatusAccepted, p)
	case "/api/problems/{id}/ask":
		prompt, err := s.AskPrompt(ctx, id)
		if s.fail(w, err) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]string{"prompt": prompt})
	case "/api/problems/{id}/bundle":
		var buf bytes.Buffer
		if s.fail(w, s.WriteBundle(ctx, id, &buf)) {
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="ether-problem-`+safeName(id)+`.zip"`)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(buf.Bytes())
	default:
		writeError(w, http.StatusNotFound, "Not found")
	}
}

func (s *Service) fail(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "Problem not found")
	default:
		s.log.Warn("problems: request failed", "err", err)
		writeError(w, http.StatusInternalServerError, "Something went wrong. Try again.")
	}
	return true
}

func safeName(id string) string {
	return strings.Map(func(r rune) rune {
		if r == '_' || r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, id)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError uses the console's error shape.
func writeError(w http.ResponseWriter, status int, msg string) {
	code := map[int]string{http.StatusBadRequest: "bad_request", http.StatusNotFound: "not_found"}[status]
	if code == "" {
		code = "internal"
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}})
}
