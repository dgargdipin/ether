package auditlog

import (
	"net/http"
	"strings"
	"unicode"
)

// ConsoleRequest is what the console recorder knows about one owner request.
// It never carries the body.
type ConsoleRequest struct {
	Method string
	// Pattern is the matched route ("PUT /api/config/{key}" or the subtree
	// "/api/plugins/").
	Pattern string
	// Path is the request path, starting at /api/.
	Path      string
	Status    int
	ActorID   int64
	Operation ConsoleOperation
}

// ConsoleOperation is the intent declared when registering a console route.
type ConsoleOperation uint8

const (
	ConsoleDefault ConsoleOperation = iota
	ConsoleMutation
	ConsoleDiagnostic
	ConsolePreview
)

// IsConsoleChangeMethod reports whether a method can make an owner change.
func IsConsoleChangeMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// readLike are the last path segments of POST routes that only read or try
// something; they change nothing, so they stay out of the log.
var readLike = map[string]bool{
	"preview": true, "search": true, "check": true, "simulate": true, "poll": true,
	"list": true, "lookup": true, "test": true, "validate": true, "query": true,
	"resolve": true, "suggest": true, "explain": true, "stream": true, "probe": true,
	"estimate": true, "count": true, "heartbeat": true, "ping": true,
}

// skipPrefixes are console areas that are sign-in plumbing or the log itself.
var skipPrefixes = []string{"/api/auth/", "/api/me/", "/api/audit-log", "/api/session"}

// ConsoleEntry turns an owner request into a log entry. It reports false for
// reads, failed requests and plumbing.
func ConsoleEntry(req ConsoleRequest) (Entry, bool) {
	if !IsConsoleChangeMethod(req.Method) || req.Operation == ConsoleDiagnostic || req.Operation == ConsolePreview {
		return Entry{}, false
	}
	if req.Status >= 400 || !strings.HasPrefix(req.Path, "/api/") {
		return Entry{}, false
	}
	for _, prefix := range skipPrefixes {
		if strings.HasPrefix(req.Path, prefix) || req.Path == strings.TrimSuffix(prefix, "/") {
			return Entry{}, false
		}
	}
	route := req.Pattern
	if _, rest, ok := strings.Cut(route, " "); ok {
		route = rest
	}
	if !strings.HasPrefix(route, "/api/") {
		return Entry{}, false
	}
	var resource []string
	for _, seg := range splitPath(route) {
		if !strings.HasPrefix(seg, "{") {
			resource = append(resource, seg)
		}
	}
	if req.Operation == ConsoleDefault && len(resource) > 0 && req.Method == http.MethodPost && readLike[resource[len(resource)-1]] {
		return Entry{}, false
	}
	label := humanize(resource)
	if route == "/api/viewers/{id}/directory-account" {
		label = "Linked a directory account"
		if req.Method == http.MethodDelete {
			label = "Unlinked a directory account"
		}
	}
	if label == "" {
		return Entry{}, false
	}
	actor := "owner"
	return Entry{
		Category: CategoryConsole,
		Action:   req.Method + " " + strings.Join(resource, "/"),
		Label:    label,
		Actor:    actor,
		ActorID:  req.ActorID,
		Status:   req.Status,
	}, true
}

func splitPath(p string) []string {
	p = strings.TrimPrefix(p, "/api/")
	var out []string
	for _, seg := range strings.Split(p, "/") {
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func humanize(resource []string) string {
	parts := make([]string, 0, len(resource))
	for _, seg := range resource {
		seg = strings.NewReplacer("-", " ", "_", " ").Replace(seg)
		if seg != "" {
			parts = append(parts, seg)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	parts[0] = upperFirst(parts[0])
	return strings.Join(parts, " › ")
}

func upperFirst(s string) string {
	for i, r := range s {
		return string(unicode.ToUpper(r)) + s[i+len(string(r)):]
	}
	return s
}
