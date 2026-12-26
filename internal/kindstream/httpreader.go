package kindstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

const (
	probeHeadBytes     = 512
	defaultHTTPTimeout = 30 * time.Second
	maxRangeRetries    = 2

	seqBufMinWindow = 32 << 10 // 32 KiB initial read-ahead window
	seqBufMaxWindow = 4 << 20  // 4 MiB max sequential read-ahead window
)

// defaultStreamingHTTPClient bounds connection setup and response headers to
// defaultHTTPTimeout without imposing a fixed deadline on response body reads,
// so streaming range reads and whole-volume downloads honour the request
// context rather than failing after 30 seconds.
func defaultStreamingHTTPClient() *http.Client {
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		tr := dt.Clone()
		tr.ResponseHeaderTimeout = defaultHTTPTimeout
		return &http.Client{Transport: tr}
	}
	return &http.Client{}
}

// errNoRangeSupport is returned by probe when an upstream server ignores Range
// and responds with 200 OK for the whole resource. When body is non-nil, the
// caller must close it (or stream it into blobcache when demoting to download).
type noRangeSupportError struct {
	resp                 *http.Response
	size                 int64
	head                 []byte
	closeIdleConnections func()
}

func (e *noRangeSupportError) Error() string {
	return "kindstream: upstream does not support byte ranges (returned 200 OK)"
}

func (e *noRangeSupportError) closeBody() {
	if e == nil {
		return
	}
	if e.resp != nil && e.resp.Body != nil {
		_ = e.resp.Body.Close()
	}
	if e.closeIdleConnections != nil {
		e.closeIdleConnections()
		e.closeIdleConnections = nil
	}
}

type httpReaderConfig struct {
	Connections           int
	Template              *URLTemplate
	Headers               map[string]string
	SecretHeaderKeys      []string
	KeepHeadersOnRedirect []safefetch.RedirectHeaderPattern
	ItemIndex             int
	KnownSize             int64
	Name                  string
	MIME                  string
	Client                *http.Client
	CloseIdleConnections  func()
	AllowHost             func(host string) bool
	AuthorizeURL          func(context.Context, *url.URL) (context.Context, error)
	Backoff               *HostBackoff
}

// HTTPReaderAt implements ByteSource (and io.ReaderAt) over an HTTP Range or
// range-templated URL source.
type HTTPReaderAt struct {
	connections           int
	validator             string
	validatorHeader       string
	resourceURL           string
	tmpl                  *URLTemplate
	headers               map[string]string
	secretHeaderKeys      []string
	keepHeadersOnRedirect []safefetch.RedirectHeaderPattern
	itemIndex             int
	size                  int64
	sizeVerified          bool // the range response independently reported the total
	name                  string
	mime                  string
	client                *http.Client
	closeIdleConnections  func()
	closeOnce             sync.Once
	allowHost             func(host string) bool
	authorizeURL          func(context.Context, *url.URL) (context.Context, error)
	backoff               *HostBackoff

	head            []byte      // first <=512 bytes captured during initial probe
	resourceHeaders http.Header // redirect-filtered headers for a strong-ETag final URL
}

func newHTTPReaderAt(ctx context.Context, cfg httpReaderConfig) (*HTTPReaderAt, error) {
	client := cfg.Client
	if client == nil {
		client = defaultStreamingHTTPClient()
	}
	backoff := cfg.Backoff
	if backoff == nil || backoff.tracker == nil {
		backoff = defaultBackoff
	}
	r := &HTTPReaderAt{
		connections:           cfg.Connections,
		tmpl:                  cfg.Template,
		headers:               cfg.Headers,
		secretHeaderKeys:      cfg.SecretHeaderKeys,
		keepHeadersOnRedirect: cfg.KeepHeadersOnRedirect,
		itemIndex:             cfg.ItemIndex,
		size:                  cfg.KnownSize,
		name:                  cfg.Name,
		mime:                  cfg.MIME,
		client:                client,
		closeIdleConnections:  cfg.CloseIdleConnections,
		allowHost:             cfg.AllowHost,
		authorizeURL:          cfg.AuthorizeURL,
		backoff:               backoff,
	}
	if err := r.probe(ctx); err != nil {
		var noRange *noRangeSupportError
		if errors.As(err, &noRange) {
			noRange.closeIdleConnections = r.closeIdleConnections
			r.closeIdleConnections = nil
		} else {
			_ = r.Close()
		}
		return nil, err
	}
	return r, nil
}

func (r *HTTPReaderAt) probe(ctx context.Context) error {
	probeEnd := int64(probeHeadBytes - 1)
	if r.size > 0 {
		probeEnd = min(probeEnd, r.size-1)
	}

	resp, targetURL, err := r.doRangeRequest(ctx, 0, probeEnd)
	if err != nil {
		return err
	}
	keepBody := false
	defer func() {
		if !keepBody {
			_ = resp.Body.Close()
		}
	}()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return &ProbeStatusError{Status: resp.StatusCode}
	}

	mode := r.responseMode()
	// A bounded template that returned the entire object can use the same
	// download fallback as a server that ignored the Range header.
	fullResponse := resp.StatusCode == http.StatusOK && (mode == headerRangeResponse ||
		(resp.Header.Get("Content-Range") == "" &&
			(mode == boundedRangeResponse && r.size > probeEnd+1 && resp.ContentLength == r.size ||
				mode == suffixRangeResponse && resp.ContentLength < 0)))
	if fullResponse {
		plan, err := planHTTPResponse(resp, r.size, 0, 0, completeResponse)
		if err != nil {
			return fmt.Errorf("kindstream: probe: %w", err)
		}
		head, err := io.ReadAll(io.LimitReader(resp.Body, probeHeadBytes))
		if err != nil {
			return fmt.Errorf("kindstream: read 200 probe head: %w", err)
		}
		keepBody = true
		return &noRangeSupportError{resp: resp, size: plan.size, head: head}
	}

	plan, err := planHTTPResponse(resp, r.size, 0, probeEnd, mode)
	if err != nil {
		return fmt.Errorf("kindstream: probe: %w", err)
	}
	head := make([]byte, min(probeEnd+1, plan.size))
	if _, err := plan.readRange(resp.Body, head, true); err != nil {
		return fmt.Errorf("kindstream: read probe body: %w", err)
	}
	r.size = plan.size
	_, total, hasTotal := strings.Cut(resp.Header.Get("Content-Range"), "/")
	r.sizeVerified = hasTotal && total != "*"
	r.head = head
	if !r.tmpl.UsesRangePlaceholders() {
		r.validatorHeader, r.validator = safefetch.RangeValidator(resp.Header)
		if resp.Request != nil && resp.Request.URL != nil {
			r.resourceURL = resp.Request.URL.String()
			if r.validatorHeader == "ETag" {
				r.resourceHeaders = resp.Request.Header.Clone()
				r.resourceHeaders.Del("Range")
				r.resourceHeaders.Del("If-Range")
			}
		}
	}
	if r.name == "" {
		r.name = defaultNameFromURL(targetURL)
	}
	return nil
}

// ProbeStatusError is an open probe that the source answered with an
// unexpected HTTP status.
type ProbeStatusError struct{ Status int }

func (e *ProbeStatusError) Error() string { return fmt.Sprintf("kindstream: probe HTTP %d", e.Status) }

func (r *HTTPReaderAt) doRangeRequest(ctx context.Context, start, end int64) (*http.Response, string, error) {
	targetURL, err := r.tmpl.Expand(TemplateVars{
		ItemIndex: r.itemIndex,
		ByteStart: start,
		ByteEnd:   end,
		HasRange:  true,
	}, r.allowHost)
	if err != nil {
		return nil, "", err
	}
	requestURL := targetURL
	useResourceHeaders := false
	if r.validatorHeader == "ETag" && r.resourceURL != "" {
		requestURL = r.resourceURL
		useResourceHeaders = true
	}

	var lastErr error
	for attempt := 0; attempt <= maxRangeRetries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
		if err != nil {
			return nil, targetURL, err
		}
		if useResourceHeaders {
			req.Header = r.resourceHeaders.Clone()
		} else {
			for k, v := range r.headers {
				req.Header.Set(k, v)
			}
		}
		if r.validator != "" {
			req.Header.Set("If-Range", r.validator)
		}
		stripKeys := r.secretHeaderKeys
		if !r.tmpl.HasByteStartOnly() && !r.tmpl.HasByteRange() {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
			if len(stripKeys) > 0 {
				filtered := make([]string, 0, len(stripKeys))
				for _, k := range stripKeys {
					if k != "Range" {
						filtered = append(filtered, k)
					}
				}
				stripKeys = filtered
			}
		}
		client := wrapRedirectClient(r.client, req.URL, req.Header, stripKeys, r.keepHeadersOnRedirect, r.allowHost, r.authorizeURL)
		if err := authorizeRequest(req, r.authorizeURL); err != nil {
			return nil, targetURL, err
		}
		host := strings.ToLower(req.URL.Hostname())
		stamp, err := r.backoff.tracker.Wait(req.Context(), host)
		if err != nil {
			return nil, targetURL, err
		}
		resp, err := client.Do(req)
		if err != nil {
			if errors.Is(err, ErrHostNotAllowed) || errors.Is(err, ErrInvalidTemplate) || errors.Is(err, safefetch.ErrBlocked) {
				return nil, targetURL, err
			}
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			r.backoff.pause(host, resp.Header.Get("Retry-After"))
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("kindstream: upstream HTTP %d", resp.StatusCode)
			continue
		}
		r.backoff.tracker.Success(host, stamp)
		return resp, targetURL, nil
	}
	return nil, targetURL, lastErr
}

// ReadAt reads len(p) bytes starting at byte offset off.
func (r *HTTPReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return r.readAtCtx(context.Background(), p, off, true)
}

// ReadAtContext reads len(p) bytes starting at byte offset off using ctx.
func (r *HTTPReaderAt) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	return r.readAtCtx(ctx, p, off, true)
}

// ReadAtConcurrentContext implements core.ConcurrentRangeReaderAt. HTTPReaderAt
// issues independent ranged GET requests with no shared seek epoch, so parallel
// direct-play range requests never cancel one another.
func (r *HTTPReaderAt) ReadAtConcurrentContext(ctx context.Context, p []byte, off int64) (int, error) {
	return r.readAtCtx(ctx, p, off, true)
}

func (r *HTTPReaderAt) readAtCtx(ctx context.Context, p []byte, off int64, parallel bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, fmt.Errorf("kindstream: negative read offset %d", off)
	}
	if off >= r.size {
		if len(p) == 0 {
			return 0, nil
		}
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}

	want := int64(len(p))
	hitEOF := false
	if rem := r.size - off; want > rem {
		want = rem
		hitEOF = true
	}

	// Serve directly from cached probe head when the read falls inside it.
	if off+want <= int64(len(r.head)) {
		n := copy(p[:want], r.head[off:off+want])
		if hitEOF {
			return n, io.EOF
		}
		return n, nil
	}

	if parallel && r.connections > 1 && r.validator != "" && want >= 256<<10 {
		// Split the adaptive read-ahead window. Workers fill disjoint slices, and
		// finish before returning, so a seek leaves no speculative fetches behind.
		g, groupCtx := errgroup.WithContext(ctx)
		count := min(int64(r.connections), want/(64<<10))
		for i := int64(0); i < count; i++ {
			lo, hi := want*i/count, want*(i+1)/count
			g.Go(func() error {
				_, err := r.readRange(groupCtx, p[lo:hi], off+lo)
				return err
			})
		}
		if err := g.Wait(); err != nil {
			return 0, err
		}
	} else {
		n, err := r.readRange(ctx, p[:want], off)
		if err != nil {
			return n, err
		}
	}
	if hitEOF {
		return int(want), io.EOF
	}
	return int(want), nil
}

type httpResponseMode uint8

const (
	completeResponse httpResponseMode = iota
	headerRangeResponse
	boundedRangeResponse
	suffixRangeResponse
)

type httpResponsePlan struct {
	size   int64 // size of the complete representation, or unknown for a download
	length int64 // expected response body length, or unknown for a download
}

func (r *HTTPReaderAt) responseMode() httpResponseMode {
	switch {
	case r.tmpl.HasByteStartOnly():
		return suffixRangeResponse
	case r.tmpl.HasByteRange():
		return boundedRangeResponse
	default:
		return headerRangeResponse
	}
}

// planHTTPResponse checks whether the response describes the bytes requested.
// A complete download may have an unknown length; its caller must check the
// actual body before publishing it. All range plans have a known interval.
func planHTTPResponse(resp *http.Response, knownSize, start, end int64, mode httpResponseMode) (httpResponsePlan, error) {
	badRange := errors.New("incorrect response interval, size, or encoding")
	if mode == headerRangeResponse {
		badRange = errors.New("incorrect range interval, size, or encoding")
	}
	header := resp.Header.Get("Content-Range")
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if header == "" {
			return httpResponsePlan{}, badRange
		}
	case http.StatusOK:
		if mode == headerRangeResponse {
			return httpResponsePlan{}, errors.New("upstream ignored the range request")
		}
	default:
		return httpResponsePlan{}, fmt.Errorf("unexpected HTTP %d", resp.StatusCode)
	}

	size := knownSize
	if mode == completeResponse && header == "" {
		if resp.ContentLength == 0 || (size > 0 && resp.ContentLength >= 0 && resp.ContentLength != size) {
			return httpResponsePlan{}, badRange
		}
		if size <= 0 {
			size = resp.ContentLength
		}
		return httpResponsePlan{size: size, length: size}, nil
	}

	encoding := resp.Header.Get("Content-Encoding")
	if resp.Uncompressed || (encoding != "" && !strings.EqualFold(encoding, "identity")) {
		return httpResponsePlan{}, badRange
	}

	var actualStart, actualEnd int64
	if header != "" {
		unit, value, hasUnit := strings.Cut(strings.TrimSpace(header), " ")
		interval, total, hasTotal := strings.Cut(value, "/")
		first, last, hasInterval := strings.Cut(interval, "-")
		var startErr, endErr error
		actualStart, startErr = strconv.ParseInt(first, 10, 64)
		actualEnd, endErr = strconv.ParseInt(last, 10, 64)
		if !hasUnit || !strings.EqualFold(unit, "bytes") || !hasTotal || !hasInterval || startErr != nil || endErr != nil {
			return httpResponsePlan{}, badRange
		}
		if total != "*" {
			reported, err := strconv.ParseInt(total, 10, 64)
			if err != nil || reported <= 0 || (size > 0 && reported != size) {
				return httpResponsePlan{}, badRange
			}
			size = reported
		}
	} else if mode == suffixRangeResponse && start == 0 && size <= 0 {
		size = resp.ContentLength
	}
	if size <= 0 {
		return httpResponsePlan{}, errors.New("range response requires a known source size")
	}

	expectedEnd := min(end, size-1)
	if mode == completeResponse || (mode == suffixRangeResponse && resp.StatusCode == http.StatusOK) {
		expectedEnd = size - 1
	}
	if header == "" {
		actualStart, actualEnd = start, expectedEnd
	}
	if actualStart != start || actualEnd >= size || actualEnd < expectedEnd ||
		(actualEnd != expectedEnd && mode != suffixRangeResponse) {
		return httpResponsePlan{}, badRange
	}
	length := actualEnd - actualStart + 1
	if length <= 0 || (resp.ContentLength >= 0 && resp.ContentLength != length) {
		return httpResponsePlan{}, badRange
	}
	// A bare 200 with an unknown suffix length cannot distinguish a seek
	// from a response starting at zero without consuming the entire suffix.
	if header == "" && mode == suffixRangeResponse && resp.ContentLength < 0 {
		return httpResponsePlan{}, badRange
	}
	return httpResponsePlan{size: size, length: length}, nil
}

func (plan httpResponsePlan) readRange(body io.Reader, p []byte, requireEOF bool) (int, error) {
	n, err := io.ReadFull(body, p)
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return n, err
	}
	if requireEOF && int64(n) == plan.length {
		var tail [1]byte
		if _, err := io.ReadFull(body, tail[:]); err != io.EOF {
			return 0, errors.New("kindstream: invalid range length")
		}
	}
	return n, nil
}

func (r *HTTPReaderAt) readRange(ctx context.Context, p []byte, start int64) (int, error) {
	want := int64(len(p))
	end := start + want - 1
	resp, _, err := r.doRangeRequest(ctx, start, end)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	plan, err := planHTTPResponse(resp, r.size, start, end, r.responseMode())
	if err != nil {
		return 0, fmt.Errorf("kindstream: %w", err)
	}
	if r.validator != "" {
		if strings.TrimSpace(resp.Header.Get(r.validatorHeader)) != r.validator {
			return 0, errors.New("kindstream: range validator changed")
		}
		// A matching strong ETag and exact range allow another replica of
		// the same source. A date validator is tied to the probed URL.
		if resp.Request == nil || resp.Request.URL == nil ||
			(r.validatorHeader != "ETag" && resp.Request.URL.String() != r.resourceURL) {
			return 0, errors.New("kindstream: range response URL could not be validated")
		}
	}
	return plan.readRange(resp.Body, p, resp.ContentLength < 0)
}

// SniffBytes returns up to the first 512 bytes captured during the initial probe.
func (r *HTTPReaderAt) SniffBytes() []byte {
	return r.head
}

// Size returns the total byte size of the resource.
func (r *HTTPReaderAt) Size() int64 { return r.size }

// Name returns the resource's filename.
func (r *HTTPReaderAt) Name() string { return r.name }

// MIME returns the resource's MIME type.
func (r *HTTPReaderAt) MIME() string { return r.mime }

// Close releases this source's idle range connections when it owns a cloned
// transport. In-flight reads remain governed by their request contexts.
func (r *HTTPReaderAt) Close() error {
	r.closeOnce.Do(func() {
		if r.closeIdleConnections != nil {
			r.closeIdleConnections()
		}
	})
	return nil
}

// seqBufferedReaderAt coalesces small sequential ReadAt calls (as issued by
// archive header walkers and deflate/LZMA/RAR decoders) into adaptive range
// reads while keeping random seeks cheap.
type seqBufferedReaderAt struct {
	ctx      context.Context
	r        io.ReaderAt
	hr       *HTTPReaderAt
	size     int64
	mu       sync.Mutex
	buf      []byte
	bufOff   int64
	bufShort bool
	window   int
	minWin   int // first and post-seek window; seqBufMinWindow unless raised
	maxWin   int // window growth cap; seqBufMaxWindow unless lowered
	prefetch *seqReadAhead
}

type seqReadAhead struct {
	off    int64
	window int
	buf    []byte
	done   chan seqReadAheadResult
	cancel context.CancelFunc
}

type seqReadAheadResult struct {
	n   int
	err error
}

// ReadAhead wraps r for one sequential consumer (one HTTP response): small
// sequential reads such as http.ServeContent's 32 KiB copies are coalesced
// into ranged reads that grow to 4 MiB, while a seek drops back to a small
// window. Create one per request; it is safe for concurrent calls (a mutex
// serializes them) but a shared reader has one buffer, so concurrent consumers
// at different offsets would thrash it.
func ReadAhead(ctx context.Context, r io.ReaderAt, size int64) io.ReaderAt {
	if _, ok := r.(*seqBufferedReaderAt); ok {
		return r
	}
	if size <= 0 {
		if ctx != nil {
			if _, ok := r.(core.ContextReaderAt); ok {
				return digestReaderAt{ReaderAt: r, ctx: ctx}
			}
		}
		return r
	}
	return newSeqBufferedReaderAt(ctx, r, size)
}

func newSeqBufferedReaderAt(ctx context.Context, r io.ReaderAt, size int64) io.ReaderAt {
	return newSeqBufferedReaderAtWindows(ctx, r, size, seqBufMinWindow, seqBufMaxWindow)
}

// newSeqBufferedReaderAtWindows is newSeqBufferedReaderAt with a larger first
// window and a lower growth cap, for consumers that pay a full round trip per
// request but must not over-fetch (metered sources).
func newSeqBufferedReaderAtWindows(ctx context.Context, r io.ReaderAt, size int64, minWin, maxWin int) io.ReaderAt {
	maxWin = min(max(maxWin, seqBufMinWindow), seqBufMaxWindow)
	minWin = min(max(minWin, seqBufMinWindow), maxWin)
	if ctx == nil {
		ctx = context.Background()
	}
	hr, _ := r.(*HTTPReaderAt)
	if verified, ok := r.(*verifyingHTTPSource); ok {
		hr = verified.http
	}
	return &seqBufferedReaderAt{
		ctx:    ctx,
		r:      r,
		hr:     hr,
		size:   size,
		bufOff: -1,
		window: minWin,
		minWin: minWin,
		maxWin: maxWin,
	}
}

func (b *seqBufferedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, fmt.Errorf("kindstream: negative read offset %d", off)
	}
	if off >= b.size {
		if len(p) == 0 {
			return 0, nil
		}
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if b.maxWin == seqBufMaxWindow && len(p) >= b.maxWin {
		b.mu.Lock()
		b.stopPrefetch()
		b.mu.Unlock()
		want := int(min(int64(len(p)), b.size-off))
		n, err := b.rawReadAtContext(b.ctx, p[:want], off)
		if err := readWindowError(n, want, want, err); err != nil {
			return n, err
		}
		if n < len(p) {
			return n, io.EOF
		}
		return n, nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	total := 0
	for total < len(p) && off < b.size {
		if err := b.ctx.Err(); err != nil {
			return total, err
		}
		if b.bufOff >= 0 && off >= b.bufOff && off < b.bufOff+int64(len(b.buf)) {
			start := int(off - b.bufOff)
			n := copy(p[total:], b.buf[start:])
			total += n
			off += int64(n)
			b.startPrefetch()
			continue
		}
		if b.prefetch != nil {
			if off == b.prefetch.off {
				pending := b.prefetch
				result := <-pending.done
				pending.cancel()
				b.prefetch = nil
				want := min(int64(len(p)-total), b.size-off)
				fetchLen := len(pending.buf)
				if result.n > 0 {
					b.buf = pending.buf[:result.n]
					b.bufShort = result.n < fetchLen
					b.bufOff = pending.off
					b.window = pending.window
					copied := copy(p[total:], b.buf)
					total += copied
					off += int64(copied)
				}
				if err := readWindowError(result.n, fetchLen, int(want), result.err); err != nil {
					return total, err
				}
				b.startPrefetch()
				continue
			}
			b.stopPrefetch()
		}

		sequential := b.bufOff >= 0 && off == b.bufOff+int64(len(b.buf))
		if sequential {
			b.window = min(b.window*4, b.maxWin)
		} else {
			b.window = b.minWin
		}

		fetchLen := max(b.window, len(p)-total)
		fetchLen = min(fetchLen, b.maxWin)
		if rem := b.size - off; int64(fetchLen) > rem {
			fetchLen = int(rem)
		}
		if cap(b.buf) < fetchLen {
			b.buf = make([]byte, fetchLen)
		} else {
			b.buf = b.buf[:fetchLen]
		}
		want := min(int64(len(p)-total), b.size-off)
		n, err := b.rawReadAtContext(b.ctx, b.buf, off)
		b.bufShort = n < fetchLen
		if n > 0 {
			b.buf = b.buf[:n]
			b.bufOff = off
			copied := copy(p[total:], b.buf)
			total += copied
			off += int64(copied)
		} else {
			b.buf = b.buf[:0]
			b.bufOff = -1
		}
		if err := readWindowError(n, fetchLen, int(want), err); err != nil {
			return total, err
		}
		if sequential {
			b.startPrefetch()
		}
	}
	if off >= b.size && total < len(p) {
		return total, io.EOF
	}
	return total, nil
}

// startPrefetch overlaps one bounded next window only for validated parallel
// HTTP sources. At most the current 4 MiB buffer plus one 4 MiB read-ahead
// buffer is retained, and a seek cancels the speculative request.
func (b *seqBufferedReaderAt) startPrefetch() {
	if b.prefetch != nil || b.hr == nil || b.hr.connections <= 1 || b.hr.validator == "" || len(b.buf) == 0 || b.bufShort {
		return
	}
	off := b.bufOff + int64(len(b.buf))
	if off >= b.size {
		return
	}
	window := min(b.window*4, b.maxWin)
	fetchLen := window
	if remaining := b.size - off; int64(fetchLen) > remaining {
		fetchLen = int(remaining)
	}
	ctx, cancel := context.WithCancel(b.ctx)
	pending := &seqReadAhead{
		off: off, window: window, buf: make([]byte, fetchLen),
		done: make(chan seqReadAheadResult, 1), cancel: cancel,
	}
	b.prefetch = pending
	go func() {
		n, err := b.rawReadAtContext(ctx, pending.buf, pending.off)
		pending.done <- seqReadAheadResult{n: n, err: err}
	}()
}

func (b *seqBufferedReaderAt) stopPrefetch() {
	if b.prefetch == nil {
		return
	}
	pending := b.prefetch
	pending.cancel()
	<-pending.done
	b.prefetch = nil
}

// readWindowError reports the first unavailable byte only when demand reaches
// it. A complete fetch can also end before the current request, which can then
// continue with another fetch.
func readWindowError(available, fetched, want int, err error) error {
	if available < fetched {
		if want <= available {
			return nil
		}
		if err == nil || errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF
		}
	} else if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func (b *seqBufferedReaderAt) rawReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if cr, ok := b.r.(core.ConcurrentRangeReaderAt); ok {
		return cr.ReadAtConcurrentContext(ctx, p, off)
	}
	if bs, ok := b.r.(ByteSource); ok {
		if ms := UnwrapMediaSource(bs); ms != nil {
			if cr, ok := ms.(core.ConcurrentRangeReaderAt); ok {
				return cr.ReadAtConcurrentContext(ctx, p, off)
			}
		}
	}
	if cr, ok := b.r.(core.ContextReaderAt); ok {
		return cr.ReadAtContext(ctx, p, off)
	}
	return b.r.ReadAt(p, off)
}

func defaultNameFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "stream"
	}
	base := path.Base(u.Path)
	if base == "" || base == "." || base == "/" {
		return "stream"
	}
	return base
}
