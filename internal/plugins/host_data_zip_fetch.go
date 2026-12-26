package plugins

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

const zipEndRecordSize = 22

// remoteZIPReader fetches metadata on demand, using the same pinned resource
// for every read. The end record probe is reused by the directory parser.
type remoteZIPReader struct {
	ctx       context.Context
	host      *host
	req       FetchRequest
	meta      blobcache.PartialMeta
	endRecord []byte
	left      int64
}

// zipReadWriter writes into the caller's buffer and tracks bytes delivered
// separately from bytes consumed while validating the range body.
type zipReadWriter struct {
	dst     []byte
	written int
}

func (w *zipReadWriter) Write(p []byte) (int, error) {
	n := copy(w.dst[w.written:], p)
	w.written += n
	if n < len(p) {
		return n, io.ErrShortWrite
	}
	return n, nil
}

func (r *remoteZIPReader) ReadAt(p []byte, offset int64) (int, error) {
	total := r.meta.ContentLength
	if offset < 0 || offset > total || int64(len(p)) > total-offset {
		return 0, io.ErrUnexpectedEOF
	}
	tailOffset := total - int64(len(r.endRecord))
	if offset >= tailOffset {
		return copy(p, r.endRecord[offset-tailOffset:]), nil
	}
	prefix := int(min(int64(len(p)), tailOffset-offset))
	if int64(prefix) > r.left {
		return 0, errDataExceedsSizeLimit
	}
	out := zipReadWriter{dst: p[:prefix]}
	opts := fetchOptions{applyHostLimit: true, rangeValidator: ifRangeHeaderValue(r.meta), rangeSource: r.meta.RangeSource}
	for out.written < prefix {
		if err := wasm.ChargeUnits(r.ctx, wasm.FetchManyUnitsPerRequest); err != nil {
			return out.written, err
		}
		n, err := r.host.fetchCacheRangePart(r.ctx, r.req, &out, r.meta, offset+int64(out.written), offset+int64(prefix), opts, make([]byte, 64<<10))
		r.left -= n
		r.host.noteFetchTraffic(r.req, n)
		if errors.Is(err, errFetchCacheRangeFallback) {
			return out.written, errInvalidCacheRange
		}
		if err != nil {
			return out.written, err
		}
	}
	return prefix + copy(p[prefix:], r.endRecord), nil
}

func (h *host) openRemoteZIP(ctx context.Context, req FetchRequest, limit int64) (*remoteZIPReader, error) {
	if limit < zipEndRecordSize {
		return nil, errDataExceedsSizeLimit
	}
	probe := cacheRangeRequest(req, fmt.Sprintf("bytes=-%d", zipEndRecordSize))
	resp, err := h.openFetchWithOptions(ctx, probe, fetchOptions{applyHostLimit: true})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	cr, valid := parseContentRange(resp.Header.Get("Content-Range"))
	meta, pinned := pinnedCacheRange(resp, cr.total)
	if resp.StatusCode != http.StatusPartialContent || !valid || cr.total < zipEndRecordSize ||
		cr.start != cr.total-zipEndRecordSize || cr.end != cr.total-1 || !pinned ||
		(resp.ContentLength >= 0 && resp.ContentLength != zipEndRecordSize) {
		return nil, fmt.Errorf("plugins: ZIP downloads need byte ranges and a strong ETag or Last-Modified date")
	}
	var tail bytes.Buffer
	n, err := copyFetchCacheRange(ctx, &tail, resp.Body, zipEndRecordSize, make([]byte, zipEndRecordSize))
	h.noteFetchTraffic(req, n)
	if err != nil {
		return nil, err
	}
	return &remoteZIPReader{
		ctx: ctx, host: h, req: cacheRangeRequest(req, ""), meta: meta,
		endRecord: tail.Bytes(), left: limit - n,
	}, nil
}

func (h *host) fetchCacheZIPMember(ctx context.Context, req FetchCacheRequest, limits RuntimeLimits, cacheQuota int64, connections int) (FetchCacheResult, error) {
	remote, err := h.openRemoteZIP(ctx, req.FetchRequest, limits.FetchBytes)
	if err != nil {
		return FetchCacheResult{}, err
	}
	total := remote.meta.ContentLength
	tailSize := int64(zipEndRecordSize)
	if binary.LittleEndian.Uint32(remote.endRecord) != 0x06054b50 || binary.LittleEndian.Uint16(remote.endRecord[20:]) != 0 {
		tailSize = min(total, 65557)
	}
	reader := &zipDirectoryReader{source: remote}
	z, err := parseDataZIPDirectory(reader, limits, total, tailSize)
	if err != nil {
		return FetchCacheResult{}, err
	}

	var member *zip.File
	for _, f := range z.File {
		if f.Name == req.Member {
			if member != nil {
				return FetchCacheResult{}, fmt.Errorf("plugins: ZIP member name matches more than one entry")
			}
			member = f
		}
	}
	if member == nil {
		return FetchCacheResult{}, fmt.Errorf("plugins: ZIP member not found")
	}
	if !member.Mode().IsRegular() || strings.HasSuffix(member.Name, "/") || member.Flags&1 != 0 ||
		!archive.ZIPMethodSupported(member.Method) {
		return FetchCacheResult{}, fmt.Errorf("plugins: ZIP member must be an unencrypted file with a supported compression method")
	}
	packed, expanded := member.CompressedSize64, member.UncompressedSize64
	if packed > uint64(min(limits.FetchBytes, cacheQuota)) || expanded > uint64(min(limits.FetchBytes, cacheQuota)) {
		return FetchCacheResult{}, fetchSizeLimitError(int64(min(max(packed, expanded), uint64(1<<63-1))), limits.FetchBytes, cacheQuota)
	}
	if expanded > uint64(min(limits.ArchiveMemberBytes, limits.ArchiveExpandedBytes)) ||
		(expanded > 0 && (packed == 0 || (packed <= ^uint64(0)/maxArchiveRatio && expanded > packed*maxArchiveRatio))) {
		return FetchCacheResult{}, fmt.Errorf("plugins: ZIP member exceeds size or compression-ratio limit")
	}
	if member.Method == zip.Store && packed != expanded {
		return FetchCacheResult{}, fmt.Errorf("plugins: stored ZIP member has different packed and unpacked sizes")
	}
	offset, err := member.DataOffset()
	if err != nil {
		return FetchCacheResult{}, err
	}
	if offset < 30 || offset > reader.offset || packed > uint64(reader.offset-offset) {
		return FetchCacheResult{}, fmt.Errorf("plugins: ZIP member falls outside the file data")
	}
	if packed > uint64(remote.left) {
		return FetchCacheResult{}, errDataExceedsSizeLimit
	}
	if packed == 0 {
		if member.Method != zip.Store {
			return FetchCacheResult{}, io.ErrUnexpectedEOF
		}
		return h.storeZIPMember(ctx, req, member, strings.NewReader(""))
	}
	return h.withStagedCacheRange(ctx, req, cacheByteSpan{offset, offset + int64(packed)}, remote.meta, connections, func(partial *blobcache.Partial) (FetchCacheResult, error) {
		src, err := partial.CompletedReader()
		if err != nil {
			return FetchCacheResult{}, err
		}
		if member.Method == zip.Store {
			crc := crc32.NewIEEE()
			n, err := io.Copy(crc, &boundedDataReader{ctx: ctx, r: src, left: int64(expanded)})
			if err != nil {
				return FetchCacheResult{}, err
			}
			if n != int64(expanded) {
				return FetchCacheResult{}, io.ErrUnexpectedEOF
			}
			if crc.Sum32() != member.CRC32 {
				return FetchCacheResult{}, zip.ErrChecksum
			}
			committed, err := partial.Commit(ctx, req.Name)
			if err != nil {
				return FetchCacheResult{}, err
			}
			return FetchCacheResult{
				Blob: committed.Ref.String(), Size: committed.Size, CRC32: committed.CRC32,
				MD5: committed.MD5, SHA1: committed.SHA1, Status: http.StatusPartialContent,
			}, nil
		}

		if member.Method == archive.ZIPMethodZstd {
			decoded, err := archive.NewZIPZstdReader(src, uint64(archiveMemory(limits)/4))
			if err != nil {
				return FetchCacheResult{}, err
			}
			defer decoded.Close()
			return h.storeZIPMember(ctx, req, member, decoded)
		}

		raw := bufio.NewReader(src)
		inflated := flate.NewReader(raw)
		defer inflated.Close()
		return h.storeZIPMember(ctx, req, member, zipDeflateReader{inflated, raw})
	})
}

// zipDeflateReader checks that the deflate stream consumes the entire packed span.
type zipDeflateReader struct {
	io.Reader
	raw *bufio.Reader
}

func (r zipDeflateReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		_, readErr := r.raw.ReadByte()
		if readErr == nil {
			return n, zip.ErrFormat
		}
		if readErr != io.EOF {
			return n, readErr
		}
	}
	return n, err
}

type zipMemberReader struct {
	io.Reader
	crc  hash.Hash32
	want uint32
}

func (r *zipMemberReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	_, _ = r.crc.Write(p[:n])
	if err == io.EOF && r.crc.Sum32() != r.want {
		return n, zip.ErrChecksum
	}
	return n, err
}

func (h *host) storeZIPMember(ctx context.Context, req FetchCacheRequest, member *zip.File, src io.Reader) (FetchCacheResult, error) {
	size := int64(member.UncompressedSize64)
	crc, m, s := crc32.NewIEEE(), md5.New(), sha1.New()
	bounded := &archiveExtractReader{ctx: ctx, r: src, expected: size, memberLimit: size, cacheLimit: size}
	verified := &zipMemberReader{Reader: bounded, crc: crc, want: member.CRC32}
	input := sizedCacheInput{io.TeeReader(verified, io.MultiWriter(m, s)), size}
	ref, err := h.CachePut(ctx, req.LibraryKey, req.Name, input)
	if err != nil {
		return FetchCacheResult{}, err
	}
	return FetchCacheResult{
		Blob: ref, Size: size, CRC32: fmt.Sprintf("%08x", crc.Sum32()),
		MD5: fmt.Sprintf("%x", m.Sum(nil)), SHA1: fmt.Sprintf("%x", s.Sum(nil)), Status: http.StatusPartialContent,
	}, nil
}
