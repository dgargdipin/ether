package rangefile

import (
	"net/http"
	"strings"
)

// OnMediaBytes calls received after a GET writes its first successful media
// bytes. A multipart range response starts with a boundary and part headers.
func OnMediaBytes(w http.ResponseWriter, r *http.Request, received func()) http.ResponseWriter {
	if r.Method != http.MethodGet {
		return w
	}
	return &receiptWriter{ResponseWriter: w, received: received}
}

type receiptWriter struct {
	http.ResponseWriter
	status          int
	received        func()
	multipartPrefix string
}

func (w *receiptWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *receiptWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *receiptWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n == 0 || w.received == nil {
		return n, err
	}
	if w.status != 0 && w.status != http.StatusOK && w.status != http.StatusPartialContent {
		return n, err
	}
	if strings.HasPrefix(w.Header().Get("Content-Type"), "multipart/byteranges") {
		const separator = "\r\n\r\n"
		prefix := w.multipartPrefix + string(p[:n])
		end := strings.Index(prefix, separator)
		if end < 0 {
			w.multipartPrefix = prefix[max(0, len(prefix)-len(separator)+1):]
			return n, err
		}
		if end+len(separator) == len(prefix) {
			w.multipartPrefix = separator
			return n, err
		}
	}
	received := w.received
	w.received = nil
	received()
	return n, err
}
