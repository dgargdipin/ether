package plugins

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

var (
	errFetchCacheRangeFallback = errors.New("plugins: fetchToCache cannot use parallel ranges")
	errInvalidCacheRange       = errors.New("plugins: could not verify the file range")
)

func (h *host) fetchCacheConnections(ctx context.Context, req FetchCacheRequest) int {
	if req.Connections <= 1 || !h.allowsLongFetchToCache(ctx) {
		return 1
	}
	cap := DefaultMaxFetchPerHost
	if limiter := h.m.fetchHosts; limiter != nil && limiter.limit > 0 {
		cap = limiter.limit
	}
	return min(req.Connections, DefaultMaxFetchPerHost, cap)
}

// Leave enough work in each part to amortize connection setup.
const minCacheRangePartSize = 4 << 20

func cacheRangeParts(connections int, size int64) int {
	return int(min(int64(connections), size/minCacheRangePartSize))
}

func canFetchCacheRanges(resp *http.Response, meta blobcache.PartialMeta) bool {
	if resp.StatusCode != http.StatusOK || meta.ContentLength < 2 || resp.Request == nil || resp.Request.URL == nil {
		return false
	}
	acceptsBytes := false
	for _, value := range resp.Header.Values("Accept-Ranges") {
		for _, unit := range strings.Split(value, ",") {
			acceptsBytes = acceptsBytes || strings.EqualFold(strings.TrimSpace(unit), "bytes")
		}
	}
	header, validator := safefetch.RangeValidator(resp.Header)
	return acceptsBytes && validator != "" && validator == ifRangeHeaderValue(meta) &&
		(meta.ETag == "" || header == "ETag")
}

func fetchCacheRangeSource(resp *http.Response) string {
	if resp.Request == nil || resp.Request.URL == nil {
		return ""
	}
	// Store the resource identity without persisting a potentially signed URL.
	return fetchCacheURLSource(resp.Request.URL)
}

func fetchCacheURLSource(u *url.URL) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(u.String())))
}

func matchesFetchCacheRangeSource(meta blobcache.PartialMeta, source string, headers http.Header) bool {
	if source != "" && meta.RangeSource == source {
		return validatorsMatch(meta, headers)
	}
	// Replicas may have different modification dates. Across URLs, only a
	// matching strong ETag and total length (checked by the caller) suffice.
	return source != "" && meta.ETag != "" && ifRangeHeaderValue(meta) == meta.ETag &&
		strings.TrimSpace(headers.Get("ETag")) == meta.ETag
}

type fetchCacheRangeSpan struct {
	source string
	end    int64 // exclusive
	total  int64 // -1 when unknown
}

func (span fetchCacheRangeSpan) complete() bool {
	return span.end == span.total
}

func validateFetchCacheRange(resp *http.Response, meta blobcache.PartialMeta, start int64, requireTotal bool) (fetchCacheRangeSpan, bool) {
	cr, ok := parseContentRange(resp.Header.Get("Content-Range"))
	source := fetchCacheRangeSource(resp)
	if !ok || cr.start != start || isCompressedResponse(resp) ||
		!matchesFetchCacheRangeSource(meta, source, resp.Header) {
		return fetchCacheRangeSpan{}, false
	}
	end := cr.end + 1
	if resp.ContentLength >= 0 && resp.ContentLength != end-start {
		return fetchCacheRangeSpan{}, false
	}
	sameTotal := cr.total == meta.ContentLength
	// Parallel parts and ranges from a different source must confirm the total independently.
	if (requireTotal || source != meta.RangeSource) && (cr.total < 0 || !sameTotal) {
		return fetchCacheRangeSpan{}, false
	}
	total := cr.total
	if meta.ContentLength >= 0 {
		if end > meta.ContentLength || (cr.total >= 0 && !sameTotal) {
			return fetchCacheRangeSpan{}, false
		}
		total = meta.ContentLength
	}
	return fetchCacheRangeSpan{source: source, end: end, total: total}, true
}

func matchesFetchCacheRanges(saved, current blobcache.PartialMeta, headers http.Header) bool {
	return len(saved.RangeProgress) == 0 ||
		(saved.ContentLength == current.ContentLength && ifRangeHeaderValue(saved) == ifRangeHeaderValue(current) &&
			matchesFetchCacheRangeSource(saved, current.RangeSource, headers))
}

func (h *host) fetchCacheRanges(
	ctx context.Context, req FetchCacheRequest, attempt FetchRequest, partial *blobcache.Partial,
	current blobcache.PartialMeta, connections, parts int, first *http.Response, cancelFirst context.CancelFunc,
) (FetchCacheResult, int64, error) {
	closeFirst := sync.OnceFunc(func() { _ = first.Body.Close() })
	defer closeFirst()
	saved := partial.Meta()
	if len(saved.RangeProgress) == 0 {
		current.RangeProgress = make([]int64, parts)
		if err := partial.Reset(current); err != nil {
			return FetchCacheResult{}, 0, err
		}
		saved = current
	}
	useFirstBody := saved.RangeProgress[0] == 0
	// Start from the original URL for date validators. A strong ETag lets
	// us use the final URL and only the caller headers it actually received.
	rangeURL := first.Request.URL.String()
	validatorHeader, _ := safefetch.RangeValidator(first.Header)
	// Requests with a body still need the original redirect method/body rules.
	opts := fetchOptions{applyHostLimit: true}
	if validatorHeader == "ETag" && rangeURL != attempt.URL && len(attempt.Body) == 0 {
		origin, err := url.Parse(attempt.URL)
		if err != nil {
			return FetchCacheResult{}, 0, err
		}
		opts.redirectHeaderOrigin = origin
		headers := make(map[string]string, len(attempt.Headers))
		for key := range attempt.Headers {
			if value := first.Request.Header.Get(key); value != "" {
				headers[key] = value
			}
		}
		attempt.URL, attempt.Headers = rangeURL, headers
	}
	if !useFirstBody {
		closeFirst()
	}

	var firstPart func(context.Context, int64) (int64, error)
	if useFirstBody {
		firstPart = func(ctx context.Context, end int64) (int64, error) {
			defer closeFirst()
			return copyFirstCachePart(ctx, partial, first.Body, end)
		}
	}
	transferred, err := h.downloadCacheRanges(ctx, attempt, partial, current, 0, connections, req.Resume, opts, firstPart, cancelFirst)
	if err != nil {
		return FetchCacheResult{}, transferred, err
	}
	committed, err := partial.Commit(ctx, req.Name)
	if err != nil {
		return FetchCacheResult{}, transferred, err
	}
	return FetchCacheResult{
		Blob: committed.Ref.String(), Size: committed.Size, CRC32: committed.CRC32,
		MD5: committed.MD5, SHA1: committed.SHA1, Status: http.StatusOK,
	}, transferred, nil
}

// downloadCacheRanges writes ranges relative to the staged file while
// validating HTTP offsets and lengths against the remote resource.
func (h *host) downloadCacheRanges(
	ctx context.Context, attempt FetchRequest, partial *blobcache.Partial, current blobcache.PartialMeta,
	offset int64, connections int, resume bool, opts fetchOptions,
	firstPart func(context.Context, int64) (int64, error), cancelFirst context.CancelFunc,
) (int64, error) {
	// Charge the additional requests against the plugin HTTP fan-out budget.
	saved := partial.Meta()
	var pending int64
	for i, written := range saved.RangeProgress {
		start, end := saved.RangeBounds(i)
		if written < end-start && (i != 0 || firstPart == nil) {
			pending++
		}
	}
	if err := wasm.ChargeUnits(ctx, pending*wasm.FetchManyUnitsPerRequest); err != nil {
		return 0, err
	}
	if err := partial.Reserve(ctx, saved.ContentLength); err != nil {
		return 0, err
	}

	rangeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		bytes int64
		err   error
	}
	results := make([]result, len(saved.RangeProgress))
	workers := min(connections, len(results))
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wg.Go(func() {
			// Each worker gets a pool to reuse its HTTP/1.1 connection
			// while fetching any remaining parts.
			client, closeIdle := safefetch.CloneRangeHTTPClient(h.m.client, 1)
			workerOpts := opts
			workerOpts.client = client
			if closeIdle != nil {
				defer closeIdle()
			}
			for i := worker; i < len(results) && rangeCtx.Err() == nil; i += workers {
				start, end := saved.RangeBounds(i)
				start += saved.RangeProgress[i]
				if start == end {
					continue
				}
				var n int64
				var err error
				if i == 0 && firstPart != nil {
					n, err = firstPart(rangeCtx, end)
				} else {
					n, err = h.fetchCacheRange(rangeCtx, attempt, partial, current, i, start+offset, end+offset, workerOpts)
				}
				if resume && (err == nil || i == 0 && firstPart != nil) {
					syncErr := partial.Sync()
					if err == nil {
						err = syncErr
					}
				}
				results[i] = result{n, err}
				if errors.Is(err, errFetchCacheRangeFallback) {
					cancel()
					if cancelFirst != nil {
						cancelFirst()
					}
				}
			}
		})
	}
	wg.Wait()
	var transferred int64
	var firstErr error
	for _, r := range results {
		transferred += r.bytes
		if r.err != nil && (firstErr == nil || errors.Is(r.err, errFetchCacheRangeFallback)) {
			firstErr = r.err
		}
	}
	if firstErr != nil {
		return transferred, firstErr
	}
	return transferred, ctx.Err()
}

type cacheRangeWriter struct {
	ctx     context.Context
	partial *blobcache.Partial
	index   int
}

func (w cacheRangeWriter) Write(b []byte) (int, error) {
	return w.partial.WriteRange(w.ctx, w.index, b)
}

func copyFirstCachePart(ctx context.Context, partial *blobcache.Partial, body io.Reader, end int64) (int64, error) {
	reader := &boundedDataReader{ctx: ctx, r: body, left: end}
	n, err := io.CopyBuffer(cacheRangeWriter{ctx, partial, 0}, io.LimitReader(reader, end), make([]byte, 64<<10))
	if err == nil && n != end {
		err = io.ErrUnexpectedEOF
	}
	return reader.size, err
}

func (h *host) fetchCacheRange(
	ctx context.Context, req FetchRequest, partial *blobcache.Partial, meta blobcache.PartialMeta,
	index int, start, end int64, opts fetchOptions,
) (int64, error) {
	var writer io.Writer = partial.Writer(ctx)
	if index >= 0 {
		writer = cacheRangeWriter{ctx, partial, index}
	}
	buf := make([]byte, 64<<10)
	var transferred int64
	for {
		n, err := h.fetchCacheRangePart(ctx, req, writer, meta, start, end, opts, buf)
		transferred += n
		if err != nil || n == end-start {
			return transferred, err
		}
		start += n
		if err := wasm.ChargeUnits(ctx, wasm.FetchManyUnitsPerRequest); err != nil {
			return transferred, err
		}
	}
}

func (h *host) fetchCacheRangePart(
	ctx context.Context, req FetchRequest, writer io.Writer, meta blobcache.PartialMeta,
	start, end int64, opts fetchOptions, buf []byte,
) (int64, error) {
	headers := make(map[string]string, len(req.Headers)+2)
	for key, value := range req.Headers {
		if !strings.EqualFold(key, "Range") && !strings.EqualFold(key, "If-Range") {
			headers[key] = value
		}
	}
	headers["Range"] = fmt.Sprintf("bytes=%d-%d", start, end-1)
	headers["If-Range"] = ifRangeHeaderValue(meta)
	req.Headers = headers
	resp, err := h.openFetchWithOptions(ctx, req, opts)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
	case http.StatusOK, http.StatusPreconditionFailed, http.StatusRequestedRangeNotSatisfiable:
		return 0, errFetchCacheRangeFallback
	default:
		if opts.redirectHeaderOrigin != nil && (resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone) {
			// A signed storage URL may have expired. Restart from the original URL.
			return 0, errFetchCacheRangeFallback
		}
		return 0, fmt.Errorf("plugins: fetchToCache HTTP %d", resp.StatusCode)
	}
	// A redirect may answer each range from another mirror. The validation
	// accepts one only with the same strong ETag and total length.
	span, ok := validateFetchCacheRange(resp, meta, start, true)
	if !ok || span.end > end || span.total != meta.ContentLength ||
		(opts.rangeSource == "" && span.end != end) {
		return 0, errFetchCacheRangeFallback
	}
	n, err := copyFetchCacheRange(ctx, writer, resp.Body, span.end-start, buf)
	if errors.Is(err, errInvalidCacheRange) {
		err = errFetchCacheRangeFallback
	}
	return n, err
}

func cacheRangeRequest(req FetchRequest, span string) FetchRequest {
	headers := make(map[string]string, len(req.Headers)+3)
	for key, value := range req.Headers {
		if !strings.EqualFold(key, "Range") && !strings.EqualFold(key, "If-Range") && !strings.EqualFold(key, "Accept-Encoding") {
			headers[key] = value
		}
	}
	if span != "" {
		headers["Range"] = span
	}
	headers["Accept-Encoding"] = "identity"
	req.Headers = headers
	return req
}

func copyFetchCacheRange(ctx context.Context, writer io.Writer, body io.Reader, length int64, buf []byte) (int64, error) {
	// Hold back the final byte until EOF confirms the range is exact, so
	// even a concurrent checkpoint cannot record an unverified full range.
	reader := &boundedDataReader{ctx: ctx, r: body, left: length}
	n, err := io.CopyBuffer(writer, io.LimitReader(reader, length-1), buf)
	if err != nil {
		return reader.size, err
	}
	if n != length-1 {
		return reader.size, io.ErrUnexpectedEOF
	}
	tail, err := io.ReadAll(reader) // At most the final byte and one overflow byte.
	if errors.Is(err, errDataExceedsSizeLimit) {
		return reader.size, errInvalidCacheRange
	}
	if err != nil {
		return reader.size, err
	}
	if len(tail) != 1 {
		return reader.size, io.ErrUnexpectedEOF
	}
	_, err = writer.Write(tail)
	return reader.size, err
}
