// Package reading centralizes ebook format detection, safe virtual naming,
// and media-class predicates shared by frontends that expose books for reading
// (Vela /read and Jellyfin/Emby /Items/{id}/Download & /File).
package reading

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/libpath"
)

// Formats lists the canonical reading formats Ether serves to reader clients.
var Formats = []string{"epub", "pdf", "cbz"}

// AcceptPatterns lists the kindstream retrieval patterns readable book
// endpoints can serve as byte-addressable streams.
var AcceptPatterns = []string{"range", "download", "container", "release", "file"}

// IsBookTitle reports whether t represents a book/ebook item that must open
// via reading/download paths rather than A/V playback.
func IsBookTitle(t frontend.Title) bool {
	return t.MediaClass == frontend.MediaClassBook || t.MBItemType == "Book"
}

// ErrNotReadable reports a title that cannot be read as a book.
var ErrNotReadable = errors.New("This item is not a readable book")

// IsBookLeaf reports whether t represents an individual readable book.
func IsBookLeaf(t frontend.Title) bool {
	switch t.Type {
	case frontend.TypeShow, frontend.TypeSeason, "boxset":
		return false
	}
	switch t.MBItemType {
	case "Series", "Season", "Folder", "MusicArtist", "MusicAlbum", "PhotoAlbum":
		return false
	}
	return IsBookTitle(t)
}

// CanOpen reports whether detail describes a plugin book eligible for reading.
func CanOpen(detail frontend.ItemDetail) bool {
	return detail.Title.Key.IsPluginKey() && IsBookLeaf(detail.Title) &&
		detail.Unavailable == nil && (detail.CanRead == nil || *detail.CanRead)
}

// StreamReady reports whether the opened media can serve byte ranges.
func StreamReady(media *frontend.KindMedia) bool {
	return media != nil && media.ReaderAt != nil && media.Size >= 0
}

// CanonicalFormat normalizes a format name, file extension, or MIME type into
// a supported reading format ("epub", "pdf", or "cbz") and canonical MIME type.
func CanonicalFormat(raw string) (format, mimeType string, ok bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if i := strings.IndexByte(s, ';'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	switch s {
	case "epub", ".epub", "application/epub+zip":
		return "epub", "application/epub+zip", true
	case "pdf", ".pdf", "application/pdf":
		return "pdf", "application/pdf", true
	case "cbz", ".cbz", "application/vnd.comicbook+zip", "application/x-cbz":
		return "cbz", "application/vnd.comicbook+zip", true
	default:
		return "", "", false
	}
}

// TitleFormat returns the projected reading format and MIME type for a book
// title from its metadata. An unspecified format stays empty.
func TitleFormat(t frontend.Title) (format, mimeType string) {
	if t.MediaReading != nil {
		if f, m, ok := CanonicalFormat(t.MediaReading.Format); ok {
			return f, m
		}
	}
	return "", ""
}

// VirtualPath builds a deterministic, O(1) virtual book path, container name,
// and MIME type for a book title without scanning any library.
func VirtualPath(t frontend.Title) (virtualPath, container, mimeType string) {
	format, mime := TitleFormat(t)
	virtualPath = "/Books/" + libpath.Safe(t.Title)
	if format != "" {
		virtualPath += "." + format
	}
	return virtualPath, format, mime
}

// detectFormat prefers stream hints, then decisive magic, then title metadata.
func detectFormat(ctx context.Context, media *frontend.KindMedia, title frontend.Title) (string, string) {
	if f, m, ok := CanonicalFormat(media.MIME); ok {
		return f, m
	}
	if f, m, ok := CanonicalFormat(path.Ext(media.Name)); ok {
		return f, m
	}
	if media.Size >= 5 {
		var hdr [64]byte
		n, _ := ContextReaderAt(ctx, media.ReaderAt).ReadAt(hdr[:min(int64(len(hdr)), media.Size)], 0)
		b := hdr[:n]
		if bytes.HasPrefix(b, []byte("%PDF-")) {
			return "pdf", "application/pdf"
		}
		// EPUB puts an uncompressed mimetype entry first in its ZIP file.
		const epubMIME = "application/epub+zip"
		if len(b) >= 38+len(epubMIME) &&
			bytes.HasPrefix(b, []byte("PK\x03\x04")) &&
			binary.LittleEndian.Uint16(b[8:10]) == 0 &&
			binary.LittleEndian.Uint16(b[26:28]) == 8 &&
			binary.LittleEndian.Uint16(b[28:30]) == 0 &&
			string(b[30:38]) == "mimetype" && string(b[38:38+len(epubMIME)]) == epubMIME {
			return "epub", epubMIME
		}
	}
	return TitleFormat(title)
}

// Filename returns a safe download filename ending with "."+format.
func Filename(mediaName, fallbackTitle, format string) string {
	ext := "." + format
	raw := strings.TrimSpace(strings.ReplaceAll(mediaName, `\`, "/"))
	base := path.Base(raw)
	if base == "" || base == "." || base == "/" {
		if t := strings.TrimSpace(fallbackTitle); t != "" {
			return libpath.Safe(t) + ext
		}
		return "book" + ext
	}
	safe := libpath.Safe(base)
	if strings.EqualFold(path.Ext(safe), ext) {
		return safe
	}
	return safe + ext
}

// ContextReaderAt binds a request context to a ReaderAt that supports
// core.ContextReaderAt so client disconnects cancel blocked upstream reads.
func ContextReaderAt(ctx context.Context, r io.ReaderAt) io.ReaderAt {
	if cr, ok := r.(core.ContextReaderAt); ok {
		return contextReaderAt{ctx: ctx, r: cr}
	}
	return r
}

type contextReaderAt struct {
	ctx context.Context
	r   core.ContextReaderAt
}

func (c contextReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return c.r.ReadAtContext(c.ctx, p, off)
}
