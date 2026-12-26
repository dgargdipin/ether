package plugins

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
)

const (
	testRemoteZIPHost = "data.example.test"
	testRemoteZIPURL  = "https://" + testRemoteZIPHost + "/archive.zip"
	testRemoteZIPTag  = `"archive-v1"`
)

func remoteZIPTestResponse(req *http.Request, data []byte, span cacheByteSpan) *http.Response {
	h := make(http.Header)
	h.Set("ETag", testRemoteZIPTag)
	h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", span.start, span.end-1, len(data)))
	return &http.Response{
		StatusCode: http.StatusPartialContent, Header: h, Request: req,
		ContentLength: span.end - span.start,
		Body:          io.NopCloser(bytes.NewReader(data[span.start:span.end])),
	}
}

type cancelAfterZIPRead struct {
	*bytes.Reader
	cancel context.CancelFunc
}

func (r cancelAfterZIPRead) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if r.Len() == 0 {
		r.cancel()
	}
	return n, err
}

func TestRemoteZIPReaderReadAt(t *testing.T) {
	const large = 128<<10 + 123
	data := dataZIP(t, "member.bin", zip.Store, bytes.Repeat([]byte("0123456789abcdef"), large/16+10))
	total := int64(len(data))
	tail := total - zipEndRecordSize
	for _, tc := range []struct {
		name        string
		offset      int64
		length      int
		firstPart   int
		bodyDelta   int
		fallback    bool
		changedTag  bool
		cancel      bool
		requests    int
		written     int
		transferred int64
		wantErr     error
	}{
		{name: "local_header", offset: 0, length: 30, requests: 1, written: 30, transferred: 30},
		{name: "large_range", offset: 30, length: large, requests: 1, written: large, transferred: large},
		{name: "cross_cached_end_with_split_range", offset: tail - 30, length: 40, firstPart: 11, requests: 2, written: 40, transferred: 30},
		{name: "cached_end_only", offset: tail + 5, length: 17, written: 17},
		{name: "short_body", offset: tail - 30, length: 40, bodyDelta: -21, requests: 1, written: 9, transferred: 9, wantErr: io.ErrUnexpectedEOF},
		{name: "missing_final_byte", offset: tail - 30, length: 40, bodyDelta: -1, requests: 1, written: 29, transferred: 29, wantErr: io.ErrUnexpectedEOF},
		{name: "overlong_body", offset: tail - 30, length: 40, bodyDelta: 1, requests: 1, written: 29, transferred: 31, wantErr: errInvalidCacheRange},
		{name: "fallback_after_split_range", offset: tail - 30, length: 40, firstPart: 11, fallback: true, requests: 2, written: 11, transferred: 11, wantErr: errInvalidCacheRange},
		{name: "changed_validator", offset: tail - 30, length: 40, changedTag: true, requests: 1, wantErr: errInvalidCacheRange},
		{name: "canceled_during_final_byte_check", offset: tail - 30, length: 40, cancel: true, requests: 1, written: 29, transferred: 30, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			requests := 0
			_, _, h := setupFetchManyTestHost(t, []string{testRemoteZIPHost}, dataRoundTripper(func(req *http.Request) (*http.Response, error) {
				rangeHeader := req.Header.Get("Range")
				if requests == 0 {
					requests++
					if rangeHeader != "bytes=-22" || req.Header.Get("If-Range") != "" || req.Header.Get("Accept-Encoding") != "identity" {
						t.Fatalf("ZIP suffix request headers = %v", req.Header)
					}
					return remoteZIPTestResponse(req, data, cacheByteSpan{tail, total}), nil
				}

				start, end := tc.offset, min(tail, tc.offset+int64(tc.length))
				if requests == 2 {
					start += int64(tc.firstPart)
				}
				wantRange := fmt.Sprintf("bytes=%d-%d", start, end-1)
				if requests > tc.requests || rangeHeader != wantRange || req.Header.Get("If-Range") != testRemoteZIPTag || req.Header.Get("Accept-Encoding") != "identity" {
					t.Fatalf("ZIP range request %d headers = %v, want range %s and pinned validator", requests, req.Header, wantRange)
				}
				if requests == 1 && tc.firstPart > 0 {
					end = start + int64(tc.firstPart)
				}
				requests++
				resp := remoteZIPTestResponse(req, data, cacheByteSpan{start, end})
				switch {
				case tc.fallback && requests == 3:
					resp.StatusCode = http.StatusOK
				case tc.changedTag:
					resp.Header.Set("ETag", `"archive-v2"`)
				case tc.bodyDelta != 0:
					resp.ContentLength = -1
					resp.Body = io.NopCloser(bytes.NewReader(data[start : end+int64(tc.bodyDelta)]))
				case tc.cancel:
					resp.Body = io.NopCloser(cancelAfterZIPRead{bytes.NewReader(data[start:end]), cancel})
				}
				return resp, nil
			}))
			remote, err := h.openRemoteZIP(ctx, FetchRequest{URL: testRemoteZIPURL}, total)
			if err != nil {
				t.Fatal(err)
			}
			// Include guard bytes outside the slice and sentinel bytes after any short read.
			got := bytes.Repeat([]byte{0xa5}, tc.length+2)
			want := bytes.Clone(got)
			copy(want[1:1+tc.written], data[tc.offset:tc.offset+int64(tc.written)])
			n, err := remote.ReadAt(got[1:1+tc.length], tc.offset)
			if n != tc.written || !errors.Is(err, tc.wantErr) {
				t.Fatalf("ReadAt = (%d, %v), want (%d, %v)", n, err, tc.written, tc.wantErr)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("ReadAt did not write exactly the %d reported bytes into the caller's buffer", n)
			}
			if used := total - remote.left; used != zipEndRecordSize+tc.transferred || requests != 1+tc.requests {
				t.Fatalf("requests/bytes = %d/%d, want %d/%d", requests, used, 1+tc.requests, zipEndRecordSize+tc.transferred)
			}
		})
	}
}

func TestFetchToCacheRemoteZIPMember(t *testing.T) {
	const member = "member.bin"
	payload := []byte("member content from a ranged ZIP")
	for _, tc := range []struct {
		name    string
		method  uint16
		corrupt bool
	}{
		{name: "stored_with_comment", method: zip.Store},
		{name: "deflated_zip64", method: zip.Deflate},
		{name: "zstd", method: archive.ZIPMethodZstd},
		{name: "zstd_bad_zip_crc", method: archive.ZIPMethodZstd, corrupt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := dataZIP(t, member, tc.method, payload)
			end := len(data) - zipEndRecordSize
			eocd := data[end:]
			if tc.method == zip.Store {
				comment := bytes.Repeat([]byte("archive comment "), 100)
				binary.LittleEndian.PutUint16(eocd[20:], uint16(len(comment)))
				data = append(data, comment...)
			} else if tc.method == zip.Deflate {
				// Add a ZIP64 end record and locator to a small single-member ZIP.
				var extra [56 + 20]byte
				record, locator := extra[:56], extra[56:]
				binary.LittleEndian.PutUint32(record, 0x06064b50)
				binary.LittleEndian.PutUint64(record[4:], 44)
				binary.LittleEndian.PutUint64(record[24:], 1)
				binary.LittleEndian.PutUint64(record[32:], 1)
				binary.LittleEndian.PutUint64(record[40:], uint64(binary.LittleEndian.Uint32(eocd[12:])))
				binary.LittleEndian.PutUint64(record[48:], uint64(binary.LittleEndian.Uint32(eocd[16:])))
				binary.LittleEndian.PutUint32(locator, 0x07064b50)
				binary.LittleEndian.PutUint64(locator[8:], uint64(end))
				binary.LittleEndian.PutUint32(locator[16:], 1)
				binary.LittleEndian.PutUint16(eocd[8:], 0xffff)
				binary.LittleEndian.PutUint16(eocd[10:], 0xffff)
				binary.LittleEndian.PutUint32(eocd[16:], 0xffffffff)
				data = append(append(bytes.Clone(data[:end]), extra[:]...), eocd...)
			}
			if tc.corrupt {
				dirOffset := binary.LittleEndian.Uint32(eocd[16:])
				data[dirOffset+16] ^= 1 // CRC-32 in the central directory.
			}
			env, rec, h := setupFetchManyTestHost(t, []string{testRemoteZIPHost}, dataRoundTripper(func(req *http.Request) (*http.Response, error) {
				span, ok := requestedCacheSpan(req.Header.Get("Range"), int64(len(data)))
				if !ok {
					t.Fatalf("fetch sent invalid range request: %v", req.Header)
				}
				return remoteZIPTestResponse(req, data, span), nil
			}))
			blobs, err := blobcache.Open(t.TempDir(), blobcache.Options{SweepPeriod: -1})
			if err != nil {
				t.Fatal(err)
			}
			defer blobs.Close()
			put, open, remove := blobs.HostBackends(nil)
			env.m.SetKindBackends(KindBackends{
				CachePut: put, CacheOpen: open, CacheDelete: remove, CachePartial: blobs.HostPartialBackend(nil),
			})
			ctx := withCallPath(context.Background(), "/ether/job/import")
			result, err := h.HTTPFetchToCache(ctx, FetchCacheRequest{
				FetchRequest: FetchRequest{URL: testRemoteZIPURL},
				LibraryKey:   core.PluginLibraryKey(rec.ID, "recording"), Name: member, Member: member,
			})
			if tc.corrupt {
				if !errors.Is(err, zip.ErrChecksum) || result.Blob != "" {
					t.Fatalf("corrupt ZIP fetch published %+v with error %v", result, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != http.StatusPartialContent || result.Size != int64(len(payload)) {
				t.Fatalf("unexpected fetch result: %+v", result)
			}
			r, err := h.CacheOpen(ctx, result.Blob)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got, err := io.ReadAll(r)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("cached member = %q, %v; want %q", got, err, payload)
			}
		})
	}
}

// A download address that redirects may pick another mirror for each range.
func TestFetchToCacheRemoteZIPMemberFromMirrors(t *testing.T) {
	const member = "member.bin"
	payload := bytes.Repeat([]byte("member content from several mirrors "), 100)
	data := dataZIP(t, member, zip.Store, payload)
	const lastModified = "Mon, 02 Nov 2026 10:00:00 GMT"
	for _, tc := range []struct {
		name    string
		mirror  string // host of every range after the first
		change  func(*http.Response)
		wantErr error
	}{
		{name: "same_file", mirror: "two.example.test"},
		{name: "changed_file", mirror: "two.example.test", wantErr: errInvalidCacheRange, change: func(r *http.Response) {
			r.Header.Set("ETag", `"archive-v2"`)
		}},
		{name: "weak_tag", mirror: "two.example.test", wantErr: errInvalidCacheRange, change: func(r *http.Response) {
			r.Header.Set("ETag", "W/"+testRemoteZIPTag)
		}},
		{name: "date_only", mirror: "two.example.test", wantErr: errInvalidCacheRange, change: func(r *http.Response) {
			r.Header.Del("ETag")
			r.Header.Set("Last-Modified", lastModified)
		}},
		{name: "other_length", mirror: "two.example.test", wantErr: errInvalidCacheRange, change: func(r *http.Response) {
			r.Header.Set("Content-Range", fmt.Sprintf("%s%d", r.Header.Get("Content-Range")[:strings.LastIndex(r.Header.Get("Content-Range"), "/")+1], len(data)+1))
		}},
		{name: "host_without_permission", mirror: "other.invalid", wantErr: ErrPermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranges, mirrored := 0, 0
			env, rec, h := setupFetchManyTestHost(t, []string{testRemoteZIPHost, "one.example.test", "two.example.test"}, dataRoundTripper(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Hostname() {
				case testRemoteZIPHost:
					ranges++
					mirror := "one.example.test"
					if ranges > 1 {
						mirror = tc.mirror
					}
					return &http.Response{
						StatusCode: http.StatusFound, Request: req, Body: http.NoBody,
						Header: http.Header{"Location": {fmt.Sprintf("https://%s/%d/archive.zip", mirror, ranges)}},
					}, nil
				case "one.example.test", "two.example.test":
				default:
					t.Errorf("opened %s, which the plugin may not reach", req.URL)
				}
				span, ok := requestedCacheSpan(req.Header.Get("Range"), int64(len(data)))
				if !ok {
					t.Errorf("fetch sent invalid range request: %v", req.Header)
				}
				resp := remoteZIPTestResponse(req, data, span)
				if ranges > 1 {
					mirrored++
					if tc.change != nil {
						tc.change(resp)
					}
				}
				return resp, nil
			}))
			blobs, err := blobcache.Open(t.TempDir(), blobcache.Options{SweepPeriod: -1})
			if err != nil {
				t.Fatal(err)
			}
			defer blobs.Close()
			put, open, remove := blobs.HostBackends(nil)
			env.m.SetKindBackends(KindBackends{
				CachePut: put, CacheOpen: open, CacheDelete: remove, CachePartial: blobs.HostPartialBackend(nil),
			})
			ctx := withCallPath(context.Background(), "/ether/job/import")
			result, err := h.HTTPFetchToCache(ctx, FetchCacheRequest{
				FetchRequest: FetchRequest{URL: testRemoteZIPURL},
				LibraryKey:   core.PluginLibraryKey(rec.ID, "recording"), Name: member, Member: member,
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || result.Blob != "" {
					t.Fatalf("fetch = %+v, %v; want %v", result, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			r, err := h.CacheOpen(ctx, result.Blob)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, payload) || mirrored < 2 {
				t.Fatalf("cached %d bytes in %d mirrored ranges, %v", len(got), mirrored, err)
			}
		})
	}
}
