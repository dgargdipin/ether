package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// byteRange is one satisfiable range of a representation.
type byteRange struct {
	start, length int64
}

func (r byteRange) contentRange(size int64) string {
	return fmt.Sprintf("bytes %d-%d/%d", r.start, r.start+r.length-1, size)
}

var (
	// errRangeInvalid means the Range header is malformed; RFC 9110 says to
	// ignore it and serve the full representation.
	errRangeInvalid = errors.New("invalid range")
	// errRangeUnsatisfiable means no range overlaps the representation.
	errRangeUnsatisfiable = errors.New("range not satisfiable")
)

// maxRanges bounds multi-range requests; more than this is treated as
// malformed (and the full body is served) to avoid amplification.
const maxRanges = 16

// parseRange parses a Range header value against a representation of size
// bytes. It returns nil, nil when the header is empty.
func parseRange(h string, size int64) ([]byteRange, error) {
	h = strings.TrimSpace(h)
	if h == "" {
		return nil, nil
	}
	unit, set, ok := strings.Cut(h, "=")
	if !ok || !strings.EqualFold(strings.TrimSpace(unit), "bytes") {
		return nil, errRangeInvalid
	}
	var out []byteRange
	specs := 0
	for _, spec := range strings.Split(set, ",") {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}
		specs++
		if specs > maxRanges {
			return nil, errRangeInvalid
		}
		first, last, ok := strings.Cut(spec, "-")
		if !ok {
			return nil, errRangeInvalid
		}
		first, last = strings.TrimSpace(first), strings.TrimSpace(last)
		if first == "" {
			// Suffix range: the last N bytes.
			suffix, err := rangeDigits(last)
			if err != nil {
				return nil, errRangeInvalid
			}
			n := min(rangeOffset(suffix), size)
			if n == 0 {
				continue // unsatisfiable on its own
			}
			out = append(out, byteRange{size - n, n})
			continue
		}
		first, err := rangeDigits(first)
		if err != nil {
			return nil, errRangeInvalid
		}
		end := size - 1
		if last != "" {
			last, err = rangeDigits(last)
			if err != nil || decimalLess(last, first) {
				return nil, errRangeInvalid
			}
			end = min(end, rangeOffset(last))
		}
		start := rangeOffset(first)
		if start >= size {
			continue // unsatisfiable on its own
		}
		out = append(out, byteRange{start, end - start + 1})
	}
	if specs == 0 {
		return nil, errRangeInvalid
	}
	if len(out) == 0 {
		return nil, errRangeUnsatisfiable
	}
	return out, nil
}

// Normalize decimal offsets before comparing them. They can be larger than
// int64, and even two out-of-bounds offsets must still be in ascending order.
func rangeDigits(s string) (string, error) {
	if s == "" {
		return "", errRangeInvalid
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return "", errRangeInvalid
		}
	}
	return strings.TrimLeft(s, "0"), nil
}

func decimalLess(a, b string) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

// Saturating past MaxInt64 is enough for sizing a range. Even a
// MaxInt64-sized representation ends at byte MaxInt64-1.
func rangeOffset(digits string) int64 {
	if digits == "" {
		return 0
	}
	offset, _ := strconv.ParseInt(digits, 10, 64)
	return offset
}

// An absent If-Range allows Range. A present validator must be a single
// strong tag or a date that exactly matches Last-Modified.
func ifRangeMatches(values []string, etag string, modTime time.Time) bool {
	if len(values) == 0 {
		return true
	}
	if len(values) != 1 {
		return false
	}
	v := strings.TrimSpace(values[0])
	switch {
	case strings.HasPrefix(v, "W/"):
		return false // weak tags never match for ranges
	case strings.HasPrefix(v, `"`):
		return etag != "" && v == etag
	}
	t, err := http.ParseTime(v)
	if err != nil || modTime.IsZero() {
		return false
	}
	return t.Equal(modTime.UTC().Truncate(time.Second))
}

// representation describes a byte stream served with range support.
type representation struct {
	size                  int64
	etag                  string
	modTime               time.Time
	contentType           string
	deferStatusOnZeroRead bool
	// body writes length bytes starting at start. An error ends the response
	// early (the client sees a short body and re-requests).
	body func(w io.Writer, start, length int64) error
}

type lazyHeaderWriter struct {
	w      http.ResponseWriter
	status int
	wrote  bool
}

// Flush forwards copyRange's flush after its first write. Before any
// write it does nothing: a zero-byte failure may still change the status.
func (l *lazyHeaderWriter) Flush() {
	if f, ok := l.w.(http.Flusher); ok && l.wrote {
		f.Flush()
	}
}

func (l *lazyHeaderWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !l.wrote {
		l.wrote = true
		l.w.WriteHeader(l.status)
	}
	return l.w.Write(p)
}

func serveSingleRangeBody(w http.ResponseWriter, r *http.Request, status int, start, length int64, deferStatusOnZeroRead bool, body func(w io.Writer, start, length int64) error) error {
	if r.Method == http.MethodHead || length == 0 {
		w.WriteHeader(status)
		return nil
	}
	if !deferStatusOnZeroRead {
		w.WriteHeader(status)
		return body(w, start, length)
	}
	lw := &lazyHeaderWriter{w: w, status: status}
	err := body(lw, start, length)
	if lw.wrote || err == nil || errors.Is(err, context.Canceled) && r.Context().Err() == nil {
		if !lw.wrote {
			// A superseded single read ends the advertised representation early.
			w.WriteHeader(status)
		}
		return err
	}
	writeUncommittedRangeError(w, r, err)
	return err
}

type scopedSubtitleResponseKey struct{}

func writeUncommittedRangeError(w http.ResponseWriter, r *http.Request, err error) {
	h := w.Header()
	h.Del("Content-Range")
	h.Del("Content-Length")
	h.Del("Content-Type")
	h.Set("Cache-Control", "no-store")
	if r.Context().Err() != nil {
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		return
	}
	language := r.Header.Get("Accept-Language")
	if code, status, message := frontend.PlaybackSourceProblem(err, language); code == frontend.PlaybackCapacityCode {
		h.Set("X-Ether-Media-Error", code)
		h.Set("Retry-After", "5")
		http.Error(w, message, status)
		return
	}
	if until := core.SourceRetryAt(err); until.After(time.Now()) {
		seconds := (time.Until(until) + time.Second - 1) / time.Second
		h.Set("Retry-After", strconv.FormatInt(int64(seconds), 10))
		if r.Context().Value(scopedSubtitleResponseKey{}) == true && errors.Is(err, debrid.ErrRateLimited) {
			// FFmpeg reconnects to loopback for 5xx, but a provider pause
			// needs a new source or an owner retry after the cooldown.
			http.Error(w, frontend.PlaybackSourceProblemText(err, language), http.StatusTooManyRequests)
			return
		}
		if !frontend.WritePlaybackSourceProblem(w, err, language) {
			http.Error(w, frontend.PlaybackUnavailableMessage(language), http.StatusServiceUnavailable)
		}
		return
	}
	switch {
	case errors.Is(err, errStartupSourceUnavailable):
		http.Error(w, errStartupSourceUnavailable.Error(), http.StatusBadGateway)
	case errors.Is(err, errEndResponse):
		h.Del("ETag")
		h.Del("Last-Modified")
		http.Error(w, "source changed; restart playback", http.StatusConflict)
	case errors.Is(err, core.ErrOriginalLost):
		h.Set("X-Ether-Playback-Error", "original_lost")
		w.WriteHeader(http.StatusConflict)
	default:
		h.Set("Retry-After", "2")
		http.Error(w, "media source temporarily unavailable", http.StatusServiceUnavailable)
	}
}

// multipartRangeWriter starts a MIME part only when media is ready to write.
type multipartRangeWriter struct {
	multipart *multipart.Writer
	header    textproto.MIMEHeader
	part      io.Writer
	remaining int64
}

func (p *multipartRangeWriter) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	if p.part == nil {
		part, err := p.multipart.CreatePart(p.header)
		if err != nil {
			return 0, err
		}
		p.part = part
	}
	n, err := p.part.Write(b)
	p.remaining -= int64(n)
	return n, err
}

// serveRepresentation answers GET and HEAD with full Range and If-Range
// semantics, including multipart/byteranges for multi-range requests. It
// never reads outside the requested ranges.
func serveRepresentation(w http.ResponseWriter, r *http.Request, rep representation) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil
	}
	h := w.Header()
	h.Set("Accept-Ranges", "bytes")
	if rep.etag != "" {
		h.Set("ETag", rep.etag)
	}
	if !rep.modTime.IsZero() {
		h.Set("Last-Modified", rep.modTime.UTC().Format(http.TimeFormat))
	}
	ctype := rep.contentType
	if ctype == "" {
		ctype = "application/octet-stream"
	}

	policy, _ := core.RangeResponseFrom(r.Context())
	var ranges []byteRange
	if rh := r.Header.Get("Range"); rh != "" && !ifRangeMatches(r.Header.Values("If-Range"), rep.etag, rep.modTime) {
		if policy.StrictRanges {
			http.Error(w, "source validator changed", http.StatusPreconditionFailed)
			return nil
		}
	} else if rh != "" {
		rs, err := parseRange(rh, rep.size)
		switch {
		case errors.Is(err, errRangeUnsatisfiable) || (policy.StrictRanges && err != nil):
			h.Set("Content-Range", fmt.Sprintf("bytes */%d", rep.size))
			http.Error(w, "requested range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
			return nil
		case err == nil:
			ranges = rs
		}
		// errRangeInvalid: ignore the header and serve the full body.
	}

	switch len(ranges) {
	case 0:
		h.Set("Content-Type", ctype)
		h.Set("Content-Length", strconv.FormatInt(rep.size, 10))
		return serveSingleRangeBody(w, r, http.StatusOK, 0, rep.size, rep.deferStatusOnZeroRead, rep.body)
	case 1:
		br := ranges[0]
		h.Set("Content-Type", ctype)
		h.Set("Content-Range", br.contentRange(rep.size))
		h.Set("Content-Length", strconv.FormatInt(br.length, 10))
		return serveSingleRangeBody(w, r, http.StatusPartialContent, br.start, br.length, rep.deferStatusOnZeroRead, rep.body)
	}

	lw := &lazyHeaderWriter{w: w, status: http.StatusPartialContent}
	mw := multipart.NewWriter(lw)
	h.Set("Content-Type", "multipart/byteranges; boundary="+mw.Boundary())
	h.Del("Content-Length")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusPartialContent)
		return nil
	}
	for _, br := range ranges {
		part := &multipartRangeWriter{
			multipart: mw,
			header: textproto.MIMEHeader{
				"Content-Type":  {ctype},
				"Content-Range": {br.contentRange(rep.size)},
			},
			remaining: br.length,
		}
		err := rep.body(part, br.start, br.length)
		if err == nil && part.remaining != 0 {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			if lw.wrote {
				panic(http.ErrAbortHandler)
			}
			writeUncommittedRangeError(w, r, err)
			return err
		}
	}
	if err := mw.Close(); err != nil {
		panic(http.ErrAbortHandler)
	}
	return nil
}

// sourceMIME returns a MediaSource's declared MIME type when it implements
// core.MIMESource and declares a specific (non-octet-stream) media type.
func sourceMIME(src core.MediaSource) string {
	ms, ok := src.(core.MIMESource)
	if !ok || ms == nil {
		return ""
	}
	return normalizeSpecificMIME(ms.MIME())
}

func normalizeSpecificMIME(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	mt, _, err := mime.ParseMediaType(raw)
	if err != nil {
		mt = strings.ToLower(strings.TrimSpace(strings.Split(raw, ";")[0]))
	} else {
		mt = strings.ToLower(strings.TrimSpace(mt))
	}
	if mt == "" || mt == "application/octet-stream" || !strings.Contains(mt, "/") {
		return ""
	}
	return mt
}

// contentTypeForInfo picks a Content-Type from the probed MediaInfo (handling
// audio-only MP4/WebM/Matroska accurately), file extension, and source MIME.
func contentTypeForInfo(info core.MediaInfo, name, declaredMIME string) string {
	audioOnly := info.Video() == nil && info.HasPlayableMedia()
	if ct := contentTypeForContainer(info.Container, audioOnly); ct != "" {
		return ct
	}
	if ct := contentTypeForExt(name); ct != "" {
		return ct
	}
	if ct := normalizeSpecificMIME(declaredMIME); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

// contentTypeFor picks a MIME type from the container name or file extension.
func contentTypeFor(container, name string) string {
	if ct := contentTypeForContainer(container, false); ct != "" {
		return ct
	}
	if ct := contentTypeForExt(name); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

func contentTypeForContainer(container string, audioOnly bool) string {
	switch strings.ToLower(strings.TrimSpace(container)) {
	case "mkv", "matroska":
		if audioOnly {
			return "audio/x-matroska"
		}
		return "video/x-matroska"
	case "mka":
		return "audio/x-matroska"
	case "webm":
		if audioOnly {
			return "audio/webm"
		}
		return "video/webm"
	case "weba":
		return "audio/webm"
	case "mp4", "mov":
		if audioOnly {
			return "audio/mp4"
		}
		return "video/mp4"
	case "m4v":
		return "video/mp4"
	case "m4a", "m4b":
		return "audio/mp4"
	case "mpegts", "ts", "m2ts":
		return "video/mp2t"
	case "avi":
		return "video/x-msvideo"
	case "flac":
		return "audio/flac"
	case "mp3":
		return "audio/mpeg"
	case "aac", "adts":
		return "audio/aac"
	case "ogg", "oga", "opus":
		return "audio/ogg"
	case "wav":
		return "audio/wav"
	case "aif", "aiff":
		return "audio/aiff"
	case "wmv":
		if audioOnly {
			return "audio/x-ms-wma"
		}
		return "video/x-ms-wmv"
	case "wma":
		return "audio/x-ms-wma"
	case "epub":
		return "application/epub+zip"
	case "pdf":
		return "application/pdf"
	case "cbz":
		return "application/vnd.comicbook+zip"
	}
	return ""
}

func contentTypeForExt(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".mkv":
		return "video/x-matroska"
	case ".mka":
		return "audio/x-matroska"
	case ".webm":
		return "video/webm"
	case ".weba":
		return "audio/webm"
	case ".mp4", ".m4v", ".mov":
		return "video/mp4"
	case ".m4a", ".m4b":
		return "audio/mp4"
	case ".ts", ".m2ts", ".mts":
		return "video/mp2t"
	case ".avi":
		return "video/x-msvideo"
	case ".mpg", ".mpeg":
		return "video/mpeg"
	case ".flac":
		return "audio/flac"
	case ".mp3":
		return "audio/mpeg"
	case ".aac", ".adts":
		return "audio/aac"
	case ".ogg", ".oga", ".opus":
		return "audio/ogg"
	case ".wav":
		return "audio/wav"
	case ".aif", ".aiff":
		return "audio/aiff"
	case ".wma":
		return "audio/x-ms-wma"
	case ".epub":
		return "application/epub+zip"
	case ".pdf":
		return "application/pdf"
	case ".cbz":
		return "application/vnd.comicbook+zip"
	}
	return ""
}

// isNonAVDocumentSource reports whether src is a book or document (EPUB, PDF,
// CBZ) that must never be passed to A/V container probing / ffprobe.
func isNonAVDocumentSource(src core.MediaSource) bool {
	if src == nil {
		return false
	}
	sm := sourceMIME(src)
	switch sm {
	case "application/epub+zip", "application/pdf", "application/vnd.comicbook+zip", "application/x-cbz":
		return true
	}
	extCT := contentTypeForExt(src.Name())
	switch extCT {
	case "application/epub+zip", "application/pdf", "application/vnd.comicbook+zip":
		return true
	}
	if sm == "" && extCT == "" && src.Size() >= 5 {
		var hdr [64]byte
		n, _ := src.ReadAt(hdr[:], 0)
		b := hdr[:n]
		if bytes.HasPrefix(b, []byte("%PDF-")) {
			return true
		}
		if bytes.HasPrefix(b, []byte("PK\x03\x04")) && bytes.Contains(b, []byte("application/epub+zip")) {
			return true
		}
	}
	return false
}

// isTransportStream recognizes MPEG-TS containers and their BDAV variants.
func isTransportStream(container, name string) bool {
	switch strings.ToLower(container) {
	case "mpegts", "ts", "m2ts":
		return true
	case "":
		switch strings.ToLower(path.Ext(name)) {
		case ".ts", ".m2ts", ".mts":
			return true
		}
	}
	return false
}
