package rangefile

import (
	"io"
	"net/http"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// ServeExtra uses the growing MP4 for playback from the beginning. Requests
// for explicit byte positions or validators use the finished representation.
func ServeExtra(w http.ResponseWriter, r *http.Request, streams frontend.ProgressiveExtraStreams, key core.RatingKey, identityPrefix string) error {
	rangeHeader := r.Header.Get("Range")
	progressive := r.Method == http.MethodGet && (rangeHeader == "" || rangeHeader == "bytes=0-") &&
		r.Header.Get("If-Range") == "" && r.Header.Get("If-Match") == "" && r.Header.Get("If-None-Match") == "" &&
		r.Header.Get("If-Modified-Since") == "" && r.Header.Get("If-Unmodified-Since") == ""
	file, live, err := streams.OpenExtraStream(r.Context(), key, progressive)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "video/mp4")
	if file != nil {
		defer file.Close()
		return ServeFile(w, r, "extra.mp4", identityPrefix+filepath.Base(file.Name()), time.Time{}, file)
	}
	defer live.Close()
	w.Header().Set("Accept-Ranges", "none")
	w.Header().Set("Cache-Control", "private, no-store, no-transform")
	out := flushingExtra{w: w, rc: http.NewResponseController(w)}
	defer func() { _ = out.rc.SetWriteDeadline(time.Time{}) }()
	if _, err := io.Copy(&out, live); err != nil {
		if out.started {
			panic(http.ErrAbortHandler)
		}
		return err
	}
	return nil
}

type flushingExtra struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	started bool
}

func (f *flushingExtra) Write(p []byte) (int, error) {
	f.started = true
	_ = f.rc.SetWriteDeadline(time.Now().Add(15 * time.Second))
	n, err := f.w.Write(p)
	if err == nil {
		_ = f.rc.Flush()
	}
	return n, err
}
