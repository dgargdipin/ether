package admin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
)

const maxBodyBytes = 4 << 20 // 4 MiB: config documents are small

// writeJSON encodes before writing the status, so a value that cannot be
// encoded is a logged 500 with an error body, never an empty 200.
func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(true)
	if err := enc.Encode(v); err != nil {
		slog.Error("encode response", "component", "admin", "err", err)
		buf.Reset()
		_ = json.NewEncoder(&buf).Encode(map[string]any{"error": map[string]any{"code": "encode_failed", "message": "the server could not encode this response"}})
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// writeError emits the uniform API error shape:
//
//	{"error":{"code":"...","message":"...","fields":[{"field","message"}]}}
func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}})
}

func writeValidationError(w http.ResponseWriter, fields []FieldError) {
	writeJSON(w, http.StatusBadRequest, map[string]any{
		"error": map[string]any{
			"code": "validation", "message": "configuration is invalid", "fields": fields,
		},
	})
}

var errBadJSON = errors.New("invalid JSON body")

// decodeJSON reads one JSON document, rejecting unknown fields so typos in
// the UI surface as errors instead of being silently dropped.
func decodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return errBadJSON
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: %s", errBadJSON, err)
	}
	// Reject trailing documents.
	if dec.More() {
		return errBadJSON
	}
	return nil
}

// decodeLoginJSON consumes the entire bounded body before authentication. This
// prevents a valid prefix followed by a stalled body from escaping the deadline.
func decodeLoginJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return errBadJSON
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		return errBadJSON
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errBadJSON
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errBadJSON
	}
	return nil
}

// decodeJSONLenient is decodeJSON without unknown-field rejection, for
// test payloads that may carry extra client-side bookkeeping fields.
func decodeJSONLenient(r *http.Request, dst any) error {
	if r.Body == nil {
		return errBadJSON
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes+1))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: %s", errBadJSON, err)
	}
	return nil
}

func requireCSRF(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !csrfOK(r) {
			writeError(w, http.StatusForbidden, "csrf", "mutating requests require the X-Ether-Request: 1 header and a JSON content type")
			return
		}
		next(w, r)
	}
}

func isMutating(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

func pluginPackageUpload(path string) bool {
	if path == "/api/plugins/install" {
		return true
	}
	rest, ok := strings.CutPrefix(path, "/api/plugins/")
	if !ok {
		return false
	}
	id, action, ok := strings.Cut(rest, "/")
	return ok && id != "" && action == "update"
}

// binaryUploads are the endpoints that take a raw file body
// (application/octet-stream) instead of JSON.
var binaryUploads = map[string]bool{
	"/api/provider-import/preview":  true,
	"/api/adoption/backups/restore": true,
	"/api/frontends/vela/wordmark":  true,
	"/api/frontends/vela/icon":      true,
	"/api/plugins/install":          true,
	"/api/plugins/install/preview":  true,
	"/api/vela/skins":               true,
}

// csvUploads are the endpoints that take a CSV file body (text/csv or
// application/octet-stream) instead of JSON.
var csvUploads = map[string]bool{
	"/api/adoption/migration/csv/preview": true,
}

// csrfOK guards mutating requests: state changes require the custom
// X-Ether-Request header (which cross-site forms cannot set) and, when a
// body is present, a JSON content type, or for file-upload endpoints a
// permitted file content type from a same-origin page. Owner authentication
// uses explicit headers. The first-run setup cookie also relies on this
// CSRF check and is limited to setup.
func csrfOK(r *http.Request) bool {
	if !isMutating(r) {
		return true
	}
	if r.Header.Get("X-Ether-Request") != "1" {
		return false
	}
	ct := r.Header.Get("Content-Type")
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	ct = strings.TrimSpace(ct)
	if strings.EqualFold(ct, "application/json") {
		return true
	}
	if r.Method == http.MethodPost && sameOrigin(r) {
		if binaryUpload(r.URL.Path) && strings.EqualFold(ct, "application/octet-stream") {
			return true
		}
		if csvUploads[r.URL.Path] && (strings.EqualFold(ct, "text/csv") || strings.EqualFold(ct, "application/octet-stream")) {
			return true
		}
		// Console file uploads can post multipart from a same-origin page.
		if (prerollVideoUpload(r.URL.Path) || onairUpload(r.URL.Path) || r.URL.Path == "/api/cache/vault/import" || pluginPackageUpload(r.URL.Path) || manualArtworkUpload(r.URL.Path) || r.URL.Path == "/api/releases/nzb" || r.URL.Path == "/api/vela/skins" || r.URL.Path == "/api/frontends/vela/wordmark" || r.URL.Path == "/api/frontends/vela/icon") && strings.EqualFold(ct, "multipart/form-data") {
			return true
		}
	}
	return EmptyRequestBody(r)
}

type bufferedRequestBody struct {
	*bufio.Reader
	io.Closer
}

// EmptyRequestBody reports whether the request has no body. When a
// reverse proxy leaves the length unknown, only EOF confirms an empty
// stream. Keep any bytes read ahead available and preserve Close.
func EmptyRequestBody(r *http.Request) bool {
	if r.ContentLength > 0 {
		return false
	}
	if r.Body == nil || r.Body == http.NoBody {
		return true
	}
	body := &bufferedRequestBody{Reader: bufio.NewReaderSize(r.Body, 16), Closer: r.Body}
	r.Body = body
	_, err := body.Peek(1)
	return err == io.EOF
}

// binaryUpload reports whether path accepts a raw file body. Live TV
// playlist and guide uploads carry the source id in the path, so they
// cannot be listed as a single map key.
func binaryUpload(path string) bool {
	if binaryUploads[path] || manualArtworkUpload(path) {
		return true
	}
	rest, ok := strings.CutPrefix(path, "/api/livetv/sources/")
	if !ok {
		return false
	}
	id, part, ok := strings.Cut(rest, "/")
	return ok && id != "" && !strings.Contains(part, "/") && (part == "playlist" || part == "guide")
}

// sameOrigin reports whether a browser request's Origin, when it sent
// one, is this server as the browser addressed it.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
}

// onairUpload grants multipart only to the two owner upload endpoints.
func onairUpload(path string) bool {
	if path == "/api/onair/assets" {
		return true
	}
	if rest, ok := strings.CutPrefix(path, "/api/onair/assets/"); ok {
		id, tail, ok := strings.Cut(rest, "/")
		return ok && id != "" && tail == "replace"
	}
	rest, ok := strings.CutPrefix(path, "/api/onair/reels/")
	if !ok {
		return false
	}
	id, tail, ok := strings.Cut(rest, "/")
	return ok && id != "" && tail == "clips"
}
