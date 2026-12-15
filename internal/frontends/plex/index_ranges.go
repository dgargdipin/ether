package plex

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const previewIndexImageBytes = frontend.TrickplayMaxJPEGBytes

// A fixed-sized image record keeps the byte ranges handed to a Plex client
// valid while the cache fills. JPEG readers stop at the end-of-image marker.
type previewIndex struct {
	header    []byte
	frames    map[int][]byte
	pos, size int64
}

func newPreviewIndex(duration, step time.Duration) *previewIndex {
	offer, ok := frontend.DescribeTrickplay(duration, step, frontend.TrickplayDefaultWidth)
	if !ok {
		return nil
	}
	header, size, err := frontend.PaddedBIFIndex(offer.Count, step, previewIndexImageBytes)
	if err != nil {
		return nil
	}
	return &previewIndex{header: header, frames: make(map[int][]byte), size: size}
}

func (idx *previewIndex) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += idx.pos
	case io.SeekEnd:
		offset += idx.size
	}
	if offset < 0 {
		return 0, fmt.Errorf("negative BIF offset")
	}
	idx.pos = offset
	return offset, nil
}

func (idx *previewIndex) Read(p []byte) (int, error) {
	if idx.pos >= idx.size {
		return 0, io.EOF
	}
	if idx.pos < int64(len(idx.header)) {
		n := copy(p, idx.header[idx.pos:])
		idx.pos += int64(n)
		return n, nil
	}
	off := int(idx.pos) - len(idx.header)
	slot, within := off/previewIndexImageBytes, off%previewIndexImageBytes
	raw, ok := idx.frames[slot]
	if !ok {
		return 0, io.ErrUnexpectedEOF
	}
	n := min(len(p), previewIndexImageBytes-within)
	clear(p[:n])
	if within < len(raw) {
		copy(p[:n], raw[within:])
	}
	idx.pos += int64(n)
	return n, nil
}

// previewIndexWindow finds which frames ServeContent might need. Until every
// requested image is cached, it only serves the header/table ranges.
func previewIndexWindow(value string, size int64) (int64, int64, bool) {
	if value == "" {
		return 0, size - 1, true
	}
	rangeValue, ok := strings.CutPrefix(value, "bytes=")
	if !ok {
		return 0, 0, false
	}
	left, right, ok := strings.Cut(rangeValue, "-")
	if !ok {
		return 0, 0, false
	}
	if left == "" {
		suffix, err := strconv.ParseInt(right, 10, 64)
		return max(0, size-suffix), size - 1, err == nil && suffix > 0
	}
	start, err := strconv.ParseInt(left, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end := size - 1
	if right != "" {
		end, err = strconv.ParseInt(right, 10, 64)
	}
	return start, min(end, size-1), err == nil && end >= start
}

func (s *Server) servePreviewIndex(w http.ResponseWriter, r *http.Request, key frontend.RatingKey, ps *frontend.PlaySession) {
	step := frontend.TrickplayCoarseInterval
	if raw := r.URL.Query().Get("interval"); raw != "" {
		ms, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || ms < 10_000 || ms > int64(frontend.TrickplayMaxDuration/time.Millisecond) {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		if requested := time.Duration(ms) * time.Millisecond; requested > step {
			step = ((requested + frontend.TrickplayCoarseInterval - 1) / frontend.TrickplayCoarseInterval) * frontend.TrickplayCoarseInterval
		}
	}
	idx := newPreviewIndex(ps.Info.Duration, step)
	if idx == nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	cacheKey := frontend.TrickplayCacheKey(ps)
	layout := sha256.Sum256(idx.header)
	etag := fmt.Sprintf(`"bif-v1-%s-%x"`, cacheKey, layout[:16])
	w.Header().Set("ETag", etag)
	rangeHeader := r.Header.Get("Range")
	if validator := r.Header.Get("If-Range"); validator != "" && validator != etag {
		rangeHeader = ""
	}
	start, end, valid := previewIndexWindow(rangeHeader, idx.size)
	if !valid {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", idx.size))
		writeHTTPError(w, http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if end >= int64(len(idx.header)) && r.Method != http.MethodHead {
		first := max(0, start-int64(len(idx.header))) / previewIndexImageBytes
		last := (end - int64(len(idx.header))) / previewIndexImageBytes
		for i := first; i <= last; i++ {
			at := time.Duration(i) * step
			jpeg, ok := s.trickplayFrame(cacheKey, at)
			if !ok || len(jpeg) > previewIndexImageBytes {
				if first == last {
					if s.previewSource(r.Context(), ps, true, &at) {
						if frame, ready := s.trickplayFrame(cacheKey, at); ready && len(frame) <= previewIndexImageBytes {
							idx.frames[int(i)] = frame
							continue
						}
						// A frame range may be an optional JPEG-size probe.
						// A missing image must not invalidate the BIF offer.
						w.Header().Set("Cache-Control", "no-store")
						w.Header().Set("Retry-After", "1")
					}
					writeHTTPError(w, http.StatusNotFound)
					return
				}
				if s.previewSource(r.Context(), ps, true, nil) ||
					(rangeHeader != "" && s.previewSource(r.Context(), ps, true, &at)) {
					previewPending(w)
				} else {
					writeHTTPError(w, http.StatusNotFound)
				}
				return
			}
			idx.frames[int(i)] = jpeg
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, fmt.Sprintf("%s.bif", key), time.Time{}, idx)
}
