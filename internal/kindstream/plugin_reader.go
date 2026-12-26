package kindstream

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
)

// Only the in-process transport sees this URL. Reusing the HTTP range reader
// keeps its probing, concurrent reads and read-ahead behavior.
const pluginRangeURL = "https://byte-source.invalid/file"
const pluginReadChunk = 128 << 10

func openPluginSource(ctx context.Context, src core.PlayableSource, digests expectedDigests, deps Deps) (ByteSource, error) {
	if deps.OpenPlugin == nil {
		return nil, core.ErrSourceUnavailable
	}
	if src.Size <= 0 || src.SizeApproximate || src.ByteSourceRef == "" || src.URL != "" || src.BlobRef != "" ||
		src.Path != "" || len(src.Headers) != 0 || src.Container != nil || src.Release != nil ||
		(src.Connections != 0 && (src.Connections < 2 || src.Connections > 4)) {
		return nil, fmt.Errorf("%w: invalid plugin byte source", ErrPluginAnswer)
	}
	read, close, err := deps.OpenPlugin(ctx, src.ByteSourceRef, src.Size)
	if err != nil {
		return nil, err
	}
	tmpl, err := ParseURLTemplate(pluginRangeURL, nil)
	if err != nil {
		close()
		return nil, err
	}
	connections := src.Connections
	if connections == 0 {
		connections = 2
	}
	transport := &pluginRangeTransport{size: src.Size, read: read, slots: make(chan struct{}, connections)}
	reader, err := newHTTPReaderAt(ctx, httpReaderConfig{
		Template: tmpl, Client: &http.Client{Transport: transport}, KnownSize: src.Size,
		Name: path.Base(strings.ReplaceAll(src.ByteSourceName, "\\", "/")), MIME: src.MIME,
		Connections: connections, CloseIdleConnections: close,
	})
	if err != nil {
		close()
		return nil, err
	}
	mime, err := verifyAndResolveMIME(reader.SniffBytes(), src.MIME, reader.Name())
	if err != nil {
		_ = reader.Close()
		return nil, err
	}
	reader.mime = mime
	bs, err := applyDigests(ctx, reader, digests, src.MaxBytes, downloadCacheKey("plugin:"+src.ByteSourceRef, deps.ItemIndex), deps)
	if err != nil || bs != reader {
		return bs, err
	}
	return startRangeAudio(ctx, reader, src), nil
}

type pluginRangeTransport struct {
	size  int64
	read  func(context.Context, int64, int) ([]byte, error)
	slots chan struct{}
}

func (t *pluginRangeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	header, _ := strings.CutPrefix(req.Header.Get("Range"), "bytes=")
	first, last, ok := strings.Cut(header, "-")
	start, firstErr := strconv.ParseInt(first, 10, 64)
	end, lastErr := strconv.ParseInt(last, 10, 64)
	if req.Method != "GET" || req.URL.String() != pluginRangeURL || !ok ||
		firstErr != nil || lastErr != nil || start < 0 || start > end || end >= t.size {
		return nil, fmt.Errorf("invalid internal plugin byte range")
	}
	ctx := req.Context()
	select {
	case t.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	bodyCtx, cancel := context.WithCancel(ctx)
	return &http.Response{
		StatusCode: http.StatusPartialContent, Request: req,
		Header:        http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", start, end, t.size)}},
		ContentLength: end - start + 1,
		Body:          &pluginRangeBody{ctx: bodyCtx, cancel: cancel, transport: t, offset: start, end: end + 1},
	}, nil
}

type pluginRangeBody struct {
	ctx         context.Context
	cancel      context.CancelFunc
	transport   *pluginRangeTransport
	offset, end int64
	closed      atomic.Bool
}

func (b *pluginRangeBody) Read(p []byte) (int, error) {
	if b.closed.Load() || b.offset == b.end {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	length := int(min(int64(len(p)), pluginReadChunk, b.end-b.offset))
	data, err := b.transport.read(b.ctx, b.offset, length)
	if err != nil {
		return 0, err
	}
	if len(data) != length {
		return 0, io.ErrUnexpectedEOF
	}
	b.offset += int64(length)
	return copy(p, data), nil
}

func (b *pluginRangeBody) Close() error {
	if b.closed.CompareAndSwap(false, true) {
		b.cancel()
		<-b.transport.slots
	}
	return nil
}
