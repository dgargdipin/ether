package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/auditlog"
)

type auditlogKey struct{}

type auditNote struct {
	operation auditlog.ConsoleOperation
	target    string
	details   json.RawMessage
}

func setAuditNote(r *http.Request, target string, details any) {
	note, _ := r.Context().Value(auditlogKey{}).(*auditNote)
	if note == nil {
		return
	}
	note.target = target
	if details != nil {
		if raw, err := json.Marshal(details); err == nil {
			note.details = raw
		}
	}
}

// withAuditOperation declares the handler's intent at route registration.
func withAuditOperation(operation auditlog.ConsoleOperation, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if note, _ := r.Context().Value(auditlogKey{}).(*auditNote); note != nil {
			note.operation = operation
		}
		next(w, r)
	}
}

// recordConsoleChange stores one owner change in the audit log. Bodies are
// never read. Only the registered pattern, explicit safe metadata, and result are kept.
func (h *Handler) recordConsoleChange(r *http.Request, status int, note *auditNote) {
	if status == 0 {
		status = http.StatusOK
	}
	access, _ := RequestAccess(r.Context())
	var operation auditlog.ConsoleOperation
	if note != nil {
		operation = note.operation
	}
	entry, ok := auditlog.ConsoleEntry(auditlog.ConsoleRequest{
		Method:    r.Method,
		Pattern:   r.Pattern,
		Path:      r.URL.Path,
		Status:    status,
		ActorID:   access.OwnerID,
		Operation: operation,
	})
	if !ok {
		return
	}
	if access.Admins {
		entry.Actor = access.AdminsName
		entry.ActorID = access.AdministratorID
	}
	if access.OwnerAPIScope != "" {
		entry.Actor = "owner API token"
	}
	if note != nil {
		if note.target != "" {
			entry.Target = note.target
		}
		if len(note.details) > 0 {
			entry.Details = note.details
		}
	}
	h.deps.AuditLog.Record(entry)
}

// auditCategories reads category=a,b and repeated category params.
func auditCategories(values []string) []string {
	var out []string
	for _, v := range values {
		out = append(out, strings.Split(v, ",")...)
	}
	return out
}

// handleAuditLog serves GET /api/audit-log?q=&category=a,b&cursor=&before=&limit=.
func (h *Handler) handleAuditLog(w http.ResponseWriter, r *http.Request) {
	if h.deps.AuditLog == nil {
		writeJSON(w, http.StatusOK, auditlog.Page{Entries: []auditlog.Entry{}, Categories: []auditlog.CategoryCount{}})
		return
	}
	q := r.URL.Query()
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	page, err := h.deps.AuditLog.List(r.Context(), auditlog.Query{
		Q:          q.Get("q"),
		Categories: auditCategories(q["category"]),
		Cursor:     q.Get("cursor"),
		Before:     before,
		Limit:      limit,
	})
	if err != nil {
		h.log.WarnContext(r.Context(), "auditlog: list", "err", err)
		writeError(w, http.StatusInternalServerError, "auditlog_unavailable", "The audit log couldn't be read.")
		return
	}
	for i := range page.Entries {
		page.Entries[i].Details = browserAuditDetails(page.Entries[i].Details)
	}
	writeJSON(w, http.StatusOK, page)
}

// browserAuditDetails sends large integer fields as decimal strings so the
// browser can display their exact value after parsing the JSON response.
func browserAuditDetails(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var fields map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&fields); err != nil {
		return raw
	}
	const maxSafeInteger = 1<<53 - 1
	changed := false
	for key, value := range fields {
		number, ok := value.(json.Number)
		if !ok || strings.ContainsAny(number.String(), ".eE") {
			continue
		}
		integer, err := number.Int64()
		if err != nil || integer < -maxSafeInteger || integer > maxSafeInteger {
			fields[key] = number.String()
			changed = true
		}
	}
	if changed {
		if encoded, err := json.Marshal(fields); err == nil {
			return encoded
		}
	}
	return raw
}

// problems hands the Problems routes to the problems service.
func (h *Handler) problems(w http.ResponseWriter, r *http.Request) {
	if h.deps.Problems != nil {
		h.deps.Problems.ServeHTTP(w, r)
		return
	}
	switch r.Pattern {
	case "GET /api/problems":
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}, "counts": map[string]int{"open": 0, "resolved": 0}})
	case "GET /api/problems/summary":
		writeJSON(w, http.StatusOK, map[string]int{"open": 0, "critical": 0})
	default:
		writeError(w, http.StatusNotFound, "not_found", "Problem not found")
	}
}
