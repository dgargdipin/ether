package plex

import (
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const (
	previewIndexImageBytes = frontend.TrickplayMaxJPEGBytes
	previewIndexHeader     = 64
	previewIndexEntry      = 8
)

// A fixed-sized image record keeps the byte ranges handed to a Plex client
// valid while the cache fills. JPEG readers stop at the end-of-image marker.
type previewIndex struct {
	header    []byte
	frames    map[int][]byte
	pos, size int64
}

func newPreviewIndex(duration, step time.Duration) *previewIndex {
	count := int((duration + step - 1) / step)
	images := previewIndexHeader + (count+1)*previewIndexEntry
	idx := &previewIndex{
		header: make([]byte, images), frames: make(map[int][]byte),
		size: int64(images + count*previewIndexImageBytes),
	}
	copy(idx.header, "\x89BIF\r\n\x1a\n")
	binary.LittleEndian.PutUint32(idx.header[12:], uint32(count))
	binary.LittleEndian.PutUint32(idx.header[16:], 1000)
	for i := 0; i <= count; i++ {
		at := uint32(i * int(step/time.Second))
		if i == count {
			at = 0xffffffff
		}
		entry := idx.header[previewIndexHeader+i*previewIndexEntry:]
		binary.LittleEndian.PutUint32(entry, at)
		binary.LittleEndian.PutUint32(entry[4:], uint32(images+i*previewIndexImageBytes))
	}
	return idx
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
		if err != nil || ms < 10_000 || ms > int64((24*time.Hour)/time.Millisecond) {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		if requested := time.Duration(ms) * time.Millisecond; requested > step {
			step = ((requested + frontend.TrickplayCoarseInterval - 1) / frontend.TrickplayCoarseInterval) * frontend.TrickplayCoarseInterval
		}
	}
	idx := newPreviewIndex(ps.Info.Duration, step)
	cacheKey := frontend.TrickplayCacheKey(ps)
	etag := fmt.Sprintf(`"%s-%d"`, cacheKey, step)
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
						// A frame range may be an optional JPEG-size probe.
						// A missing image must not invalidate the BIF offer.
						w.Header().Set("Cache-Control", "no-store")
						w.Header().Set("Retry-After", "1")
					}
					writeHTTPError(w, http.StatusNotFound)
				} else {
					s.previewSource(r.Context(), ps, true, nil)
					previewPending(w)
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
