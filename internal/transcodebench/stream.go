package transcodebench

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
	"net/http"
	"net/url"

	"github.com/braedonsaunders/ether/internal/hlstest"
)

// streamWriter is a bounded-memory http.ResponseWriter: the body is
// streamed to zero or more sinks (retained file, per-segment file, hash)
// and counted, never buffered whole. Only a small snippet is kept, and
// only so a non-200 response can be reported.
type streamWriter struct {
	header      http.Header
	status      int
	wroteHeader bool
	sinks       []io.Writer
	hash        hash.Hash
	count       int64
	err         error // first sink write error
	snippet     []byte
}

func newStreamWriter(sinks ...io.Writer) *streamWriter {
	h := sha256.New()
	all := append([]io.Writer{h}, sinks...)
	return &streamWriter{header: make(http.Header), status: http.StatusOK, sinks: all, hash: h}
}

func (w *streamWriter) Header() http.Header { return w.header }

func (w *streamWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		w.status = code
	}
}

func (w *streamWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	if w.status != http.StatusOK {
		if room := 512 - len(w.snippet); room > 0 {
			w.snippet = append(w.snippet, p[:min(room, len(p))]...)
		}
		return len(p), nil
	}
	for _, s := range w.sinks {
		n, err := s.Write(p)
		if err == nil && n != len(p) {
			err = io.ErrShortWrite
		}
		if err != nil && w.err == nil {
			w.err = err
		}
	}
	w.count += int64(len(p))
	if w.err != nil {
		return len(p), w.err
	}
	return len(p), nil
}

func (w *streamWriter) sum() string {
	if w.hash == nil {
		return ""
	}
	return hex.EncodeToString(w.hash.Sum(nil))
}

// parsePlaylistDurations returns the EXTINF duration (seconds) of each
// media segment in an HLS playlist, in order. Pure; unit-tested.
func parsePlaylistDurations(body []byte) []float64 {
	p, _ := hlstest.ParsePlaylist(&url.URL{Scheme: "http", Host: "example.com"}, body)
	out := make([]float64, 0, len(p.Segments))
	for _, segment := range p.Segments {
		out = append(out, segment.Duration.Seconds())
	}
	return out
}

// deliveredSeconds sums the actual playlist durations of the first n
// segments. When the playlist has no entry for a segment it falls back to
// the nominal segment duration, capped at the requested total — it never
// invents more media than was requested or than the playlist describes
// for a shortened final segment.
func deliveredSeconds(durs []float64, n int, segDur float64, requested float64) float64 {
	var total float64
	for i := 0; i < n; i++ {
		if i < len(durs) {
			total += durs[i]
		} else {
			total += segDur
		}
	}
	if requested > 0 && total > requested {
		total = requested
	}
	return total
}
