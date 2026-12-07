package clientlaunch

import (
	"compress/gzip"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func (s *Service) serveAsset(w http.ResponseWriter, r *http.Request, file Resource) {
	h := w.Header()
	h.Set("Content-Type", file.MIME)
	if file.Digest == "" {
		// Owner-granted source files are mutable and keep their no-store policy.
		http.ServeContent(w, r, file.Name, time.Time{}, file.Reader)
		return
	}

	h.Set("Cache-Control", "private, no-cache")
	tag := "sha256-" + file.Digest
	if compressibleAsset(file.MIME) {
		h.Add("Vary", "Accept-Encoding")
		if r.Header.Get("Range") == "" && acceptsGzip(r.Header.Values("Accept-Encoding")) {
			// The encoded representation has its own strong validator. A Go
			// upgrade can change the compressor's byte output.
			h.Set("ETag", `"`+tag+"-gzip-best-speed-"+runtime.Version()+`"`)
			h.Set("Content-Encoding", "gzip")
			encoded := &gzipAssetWriter{ResponseWriter: w, head: r.Method == http.MethodHead}
			http.ServeContent(encoded, r, file.Name, time.Time{}, file.Reader)
			if encoded.gzip != nil {
				_ = encoded.gzip.Close()
			}
			return
		}
	}
	h.Set("ETag", `"`+tag+`"`)
	http.ServeContent(w, r, file.Name, time.Time{}, file.Reader)
}

func compressibleAsset(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	switch mediaType {
	case "application/wasm", "application/javascript", "application/json", "application/octet-stream":
		return true
	default:
		return strings.HasPrefix(mediaType, "text/")
	}
}

func acceptsGzip(values []string) bool {
	wildcard := false
	for _, value := range values {
		for coding := range strings.SplitSeq(value, ",") {
			name, params, _ := strings.Cut(coding, ";")
			name = strings.TrimSpace(name)
			if !strings.EqualFold(name, "gzip") && name != "*" {
				continue
			}
			accepted := true
			if params != "" {
				key, raw, ok := strings.Cut(strings.TrimSpace(params), "=")
				quality, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
				accepted = ok && strings.EqualFold(key, "q") && err == nil && quality > 0 && quality <= 1
			}
			if strings.EqualFold(name, "gzip") {
				return accepted
			}
			wildcard = accepted
		}
	}
	return wildcard
}

// ServeContent owns conditional request handling. Start compressing only when
// it writes a successful full body, preserving HEAD, 304 and error responses.
type gzipAssetWriter struct {
	http.ResponseWriter
	gzip *gzip.Writer
	head bool
}

func (w *gzipAssetWriter) WriteHeader(status int) {
	if status != http.StatusOK {
		w.Header().Del("Content-Encoding")
	} else if !w.head {
		w.gzip, _ = gzip.NewWriterLevel(w.ResponseWriter, gzip.BestSpeed)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *gzipAssetWriter) Write(body []byte) (int, error) {
	if w.gzip != nil {
		return w.gzip.Write(body)
	}
	return w.ResponseWriter.Write(body)
}
