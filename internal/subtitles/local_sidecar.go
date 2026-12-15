package subtitles

import (
	"io"
	"strings"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
)

// LocalSidecarPrefix namespaces native local-file sidecar ids:
// "ether-subtitle:localfile-<file id>-<sidecar id>". The bytes stay beside
// the video on disk; a registered opener reads them on demand and
// the normal text pipeline converts them, so every frontend serves
// local sidecars the way it serves provider sidecars.
const LocalSidecarPrefix = "localfile-"

// localSidecarOpener reads one local sidecar's raw bytes and its
// source codec and recorded language by opaque ref.
type localSidecarOpener func(ref string) ([]byte, string, string, error)

var localSidecars atomic.Pointer[localSidecarOpener]

// SetLocalSidecarOpener registers the reader for LocalSidecarPrefix
// ids (the local-files store, wired by the app). It is process-wide
// because subtitle opens happen on services built before the
// local-files store exists.
func SetLocalSidecarOpener(fn func(ref string) ([]byte, string, string, error)) {
	if fn == nil {
		localSidecars.Store(nil)
		return
	}
	op := localSidecarOpener(fn)
	localSidecars.Store(&op)
}

// IsLocalSidecarID reports whether an ExternalURL id names a local
// sidecar.
func IsLocalSidecarID(id string) bool {
	return strings.HasPrefix(strings.TrimPrefix(id, URLPrefix), LocalSidecarPrefix)
}

func openLocalSidecar(id, format string) (io.ReadCloser, string, error) {
	op := localSidecars.Load()
	if op == nil {
		return nil, "", core.ErrNotFound
	}
	raw, _, language, err := (*op)(strings.TrimPrefix(id, URLPrefix))
	if err != nil {
		return nil, "", err
	}
	srt, vtt, err := NormalizeLang(raw, language)
	if err != nil {
		return nil, "", err
	}
	text := srt
	if format == "vtt" {
		text = vtt
	}
	return io.NopCloser(strings.NewReader(text)), format, nil
}
