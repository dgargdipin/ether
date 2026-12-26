package arrdownload

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/braedonsaunders/ether/internal/articleprefix"
	"github.com/braedonsaunders/ether/internal/core"
)

type prefixResponse struct {
	http.ResponseWriter
	ctx     context.Context
	content *io.SectionReader
	source  core.ProvisionalReaderAt
}

// ReadFrom intercepts ServeContent's single-body copy after it resolves
// headers, conditional requests, and the range. MIME sniffing and multipart
// reads still use the ordinary reader.
func (w *prefixResponse) ReadFrom(r io.Reader) (int64, error) {
	body, ok := r.(*io.LimitedReader)
	if !ok || body.R != w.content || body.N <= 0 {
		return io.Copy(w.ResponseWriter, r)
	}
	off, err := w.content.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	var buf [32 << 10]byte
	n, confirm, readErr := articleprefix.Read(w.ctx, w.source, buf[:], off, body.N)
	if confirm != nil {
		defer confirm.Cancel(w.ctx)
	}
	written, err := w.writeBody(body, buf[:n])
	if err != nil {
		return written, err
	}
	if readErr != nil {
		// ServeContent discards copy errors. This also covers a failed
		// confirmation when the prefix would have completed the range.
		panic(http.ErrAbortHandler)
	}
	if confirm != nil {
		if err := http.NewResponseController(w.ResponseWriter).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return written, err
		}
		rest, err := confirm.Wait(w.ctx)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		n, err := w.writeBody(body, rest[:min(int64(len(rest)), body.N)])
		written += n
		if err != nil {
			return written, err
		}
	}
	n64, err := io.Copy(w.ResponseWriter, body)
	return written + n64, err
}

func (w *prefixResponse) writeBody(body *io.LimitedReader, p []byte) (int64, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		return int64(n), err
	}
	if n != len(p) {
		return int64(n), io.ErrShortWrite
	}
	_, err = w.content.Seek(int64(n), io.SeekCurrent)
	body.N -= int64(n)
	return int64(n), err
}
