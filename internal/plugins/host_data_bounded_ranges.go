package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// cacheByteSpan offsets are relative to the remote resource. The end is exclusive.
type cacheByteSpan struct {
	start int64
	end   int64
}

func fetchCacheHeader(headers map[string]string, name string) string {
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			return value
		}
	}
	return ""
}

func requestedCacheSpan(header string, total int64) (cacheByteSpan, bool) {
	unit, bounds, ok := strings.Cut(strings.TrimSpace(header), "=")
	if !ok || !strings.EqualFold(unit, "bytes") || total <= 0 {
		return cacheByteSpan{}, false
	}
	first, last, ok := strings.Cut(bounds, "-")
	if !ok {
		return cacheByteSpan{}, false
	}
	if first == "" {
		suffix, err := strconv.ParseInt(last, 10, 64)
		if err != nil || suffix <= 0 {
			return cacheByteSpan{}, false
		}
		return cacheByteSpan{max(0, total-suffix), total}, true
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 || start >= total {
		return cacheByteSpan{}, false
	}
	if last == "" {
		return cacheByteSpan{start, total}, true
	}
	end, err := strconv.ParseInt(last, 10, 64)
	return cacheByteSpan{start, min(end, total-1) + 1}, err == nil && end >= start
}

func pinnedCacheRange(resp *http.Response, total int64) (blobcache.PartialMeta, bool) {
	meta := partialMetaFromResponse(resp, total)
	header, validator := safefetch.RangeValidator(resp.Header)
	if header == "Last-Modified" {
		// When the date is the strong validator, a weak entity tag cannot
		// substitute for it in If-Range.
		meta.ETag = ""
	}
	return meta, validator != "" && meta.RangeSource != "" && ifRangeHeaderValue(meta) == validator
}

func (h *host) fetchCacheExplicitRange(ctx context.Context, req FetchCacheRequest, rawRange string, connections int, fetchLimit, cacheQuota int64) (FetchCacheResult, error) {
	resp, err := h.openFetchWithOptions(ctx, req.FetchRequest, fetchOptions{applyHostLimit: connections > 1})
	if err != nil {
		return FetchCacheResult{}, err
	}
	defer resp.Body.Close()
	cr, valid := parseContentRange(resp.Header.Get("Content-Range"))
	span, resolved := requestedCacheSpan(rawRange, cr.total)
	meta, pinned := pinnedCacheRange(resp, cr.total)
	parts := cacheRangeParts(connections, span.end-span.start)
	if h.m.kindBackends().CachePartial == nil || resp.StatusCode != http.StatusPartialContent ||
		!valid || !resolved || !pinned || cr.start != span.start || cr.end >= span.end ||
		(resp.ContentLength >= 0 && resp.ContentLength != cr.end+1-cr.start) ||
		(!req.Resume && parts < 2 && cr.end+1 == span.end) {
		// Keep the original single-request behavior for servers that decline
		// the range or cannot safely support assembling several responses.
		return h.storeFetchCacheResponse(ctx, req, resp, fetchLimit, cacheQuota)
	}
	if size := span.end - span.start; size > min(fetchLimit, cacheQuota) {
		return FetchCacheResult{}, fetchSizeLimitError(size, fetchLimit, cacheQuota)
	}

	_ = resp.Body.Close()
	result, err := h.withStagedCacheRange(ctx, req, span, meta, connections, func(partial *blobcache.Partial) (FetchCacheResult, error) {
		committed, err := partial.Commit(ctx, req.Name)
		if err != nil {
			return FetchCacheResult{}, err
		}
		return FetchCacheResult{
			Blob: committed.Ref.String(), Size: committed.Size, CRC32: committed.CRC32,
			MD5: committed.MD5, SHA1: committed.SHA1, Status: http.StatusPartialContent,
		}, nil
	})
	return result, wrapFetchCacheError(ctx, req.URL, err)
}

// withStagedCacheRange uses cache quota and the ordinary range checkpoints for
// the selected span. The caller decides whether to publish it or decode it.
func (h *host) withStagedCacheRange(
	ctx context.Context, req FetchCacheRequest, span cacheByteSpan, remote blobcache.PartialMeta, connections int,
	finish func(*blobcache.Partial) (FetchCacheResult, error),
) (FetchCacheResult, error) {
	openPartial := h.m.kindBackends().CachePartial
	if openPartial == nil {
		return FetchCacheResult{}, ErrUnavailable
	}
	key, err := json.Marshal([]any{req.URL, req.Name, req.Member, span.start, span.end, remote.ContentLength, req.Resume})
	if err != nil {
		return FetchCacheResult{}, err
	}
	partial, err := openPartial(ctx, h.plugin, req.LibraryKey, "fetch-span:"+string(key))
	if err != nil {
		return FetchCacheResult{}, err
	}
	defer partial.Close()
	if !req.Resume || req.Member != "" {
		defer func() {
			if !req.Resume || partial.Size() == span.end-span.start {
				_ = partial.Discard()
			}
		}()
	}

	local := remote
	local.ContentLength = span.end - span.start
	saved := partial.Meta()
	if !req.Resume || partial.Size() == 0 || saved.ContentLength != local.ContentLength ||
		saved.RangeSource != local.RangeSource || saved.ETag != local.ETag ||
		saved.LastModified != local.LastModified {
		if parts := cacheRangeParts(connections, local.ContentLength); parts > 1 {
			local.RangeProgress = make([]int64, parts)
		}
		if err := partial.Reset(local); err != nil {
			return FetchCacheResult{}, err
		}
		saved = local
	}

	opts := fetchOptions{
		applyHostLimit: true,
		rangeValidator: ifRangeHeaderValue(remote),
		rangeSource:    remote.RangeSource,
	}
	attempt := cacheRangeRequest(req.FetchRequest, "")
	var transferred int64
	switch {
	case len(saved.RangeProgress) > 0:
		transferred, err = h.downloadCacheRanges(ctx, attempt, partial, remote, span.start, connections, req.Resume, opts, nil, nil)
	case partial.Size() < local.ContentLength:
		if err = wasm.ChargeUnits(ctx, wasm.FetchManyUnitsPerRequest); err == nil {
			err = partial.Reserve(ctx, local.ContentLength)
		}
		if err == nil {
			transferred, err = h.fetchCacheRange(ctx, attempt, partial, remote, -1, span.start+partial.Size(), span.end, opts)
		}
	}
	h.noteFetchTraffic(req.FetchRequest, transferred)
	if errors.Is(err, errFetchCacheRangeFallback) {
		_ = partial.Discard()
		return FetchCacheResult{}, errInvalidCacheRange
	}
	if err != nil {
		return FetchCacheResult{}, err
	}
	return finish(partial)
}
