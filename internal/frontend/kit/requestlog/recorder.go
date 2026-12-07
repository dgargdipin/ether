package requestlog

import (
	"bufio"
	"errors"
	"net"
	"net/http"
)

// Recorder measures an HTTP response and optionally samples its body for support.
type Recorder struct {
	http.ResponseWriter
	Status       int
	Bytes        int64
	ContentRange string
	WriteFailed  bool
	Sampling     bool
	Sample       []byte
	Truncated    bool
}

func (r *Recorder) commit(code int) {
	if r.Status == 0 && (code >= 200 || code == http.StatusSwitchingProtocols) {
		r.Status = code
		r.ContentRange = r.Header().Get("Content-Range")
	}
}

func (r *Recorder) WriteHeader(code int) {
	r.commit(code)
	r.ResponseWriter.WriteHeader(code)
}

func (r *Recorder) Write(p []byte) (int, error) {
	r.commit(http.StatusOK)
	n, err := r.ResponseWriter.Write(p)
	r.Bytes += int64(n)
	r.WriteFailed = r.WriteFailed || err != nil || n != len(p)
	if r.Sampling {
		const maxSample = 1 << 20
		remaining := min(maxSample-len(r.Sample), n)
		r.Truncated = r.Truncated || remaining < n
		r.Sample = append(r.Sample, p[:remaining]...)
	}
	return n, err
}

func (r *Recorder) Flush() { _ = r.FlushError() }

func (r *Recorder) FlushError() error {
	err := http.NewResponseController(r.ResponseWriter).Flush()
	if !errors.Is(err, http.ErrNotSupported) {
		r.commit(http.StatusOK)
		r.WriteFailed = r.WriteFailed || err != nil
	}
	return err
}

func (r *Recorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(r.ResponseWriter).Hijack()
}

func (r *Recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
