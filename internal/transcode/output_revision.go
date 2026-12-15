package transcode

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"os"
	"strings"

	"github.com/braedonsaunders/ether/internal/ramcache"
)

type outputRevision [sha256.Size]byte

// Published muxer outputs are immutable. A publication can replace the path,
// so identify the opened file and include its change stamp as well as its
// modification stamp. This requires no extra reads of the media.
func revisionOfOutput(f *os.File, st os.FileInfo) outputRevision {
	identity, ok := outputFileIdentity(f, st)
	if !ok {
		return outputRevision{}
	}
	hash := sha256.New()
	var metadata [48]byte
	fields := metadata[:0]
	for _, n := range identity {
		fields = binary.LittleEndian.AppendUint64(fields, n)
	}
	fields = binary.LittleEndian.AppendUint64(fields, uint64(st.ModTime().UnixNano()))
	fields = binary.LittleEndian.AppendUint64(fields, uint64(st.Size()))
	_, _ = hash.Write(fields)
	_, _ = hash.Write([]byte(f.Name()))
	var rev outputRevision
	hash.Sum(rev[:0])
	return rev
}

func (rev outputRevision) cacheKey(path string) ramcache.Key {
	return ramcache.Key{
		Kind:  ramcache.Transcode,
		ID:    path,
		Tag:   [8]byte(rev[:8]),
		Index: int64(binary.LittleEndian.Uint64(rev[8:16])),
	}
}

// Segment paths can be republished within the same second. Keep Last-Modified
// available for normal revalidation, but require the strong output revision
// when using If-Range to resume a previous response.
func validateOutputRange(w http.ResponseWriter, r *http.Request, rev outputRevision) *http.Request {
	var tag string
	if rev != (outputRevision{}) {
		tag = `"` + hex.EncodeToString(rev[:]) + `"`
		w.Header().Set("ETag", tag)
	}
	if values := r.Header.Values("If-Range"); r.Header.Get("Range") != "" && len(values) > 0 &&
		(len(values) != 1 || tag == "" || strings.TrimSpace(values[0]) != tag) {
		r = r.Clone(r.Context())
		r.Header.Del("Range")
	}
	return r
}
