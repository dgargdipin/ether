package mediabrowser

import (
	"context"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reading"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// bookReadable reports whether detail represents a leaf plugin book that this
// instance can serve through /Items/{id}/Download and /Items/{id}/File.
func (i *instance) bookReadable(detail frontend.ItemDetail) bool {
	return i != nil && i.host.KindStreams != nil && reading.CanOpen(detail)
}

type bookFileKey struct {
	viewer int64
	title  frontend.RatingKey
}

type bookFileMetadata struct {
	representation reading.Representation
	expires        time.Time
}

// bookFileCache only remembers metadata from an actual read request.
type bookFileCache struct {
	mu    sync.Mutex
	files *lru.Cache[bookFileKey, bookFileMetadata]
}

// serveBookFile serves readable plugin books (EPUB, PDF, CBZ) via KindStreams.
func (i *instance) serveBookFile(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, detail frontend.ItemDetail, attachment bool) {
	if i.host.KindStreams == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	key := detail.Title.Key
	if !i.bookReadable(detail) {
		http.NotFound(w, r)
		return
	}
	cacheKey := bookFileKey{viewer: viewer.ID, title: key}
	if r.Method == http.MethodHead {
		if rep, ok := i.bookFiles.current(cacheKey, detail.Title); ok {
			setBookDisposition(w, rep.Filename, attachment)
			rep.Serve(w, r, nil, nil)
		} else {
			mediasafety.SetHeaders(w)
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
		}
		return
	}
	var (
		dlPolicy frontend.DownloadLimitPolicy
		booking  frontend.DownloadBooking
		served   bool
	)
	if attachment {
		if p, ok := i.host.ViewerPolicy.(frontend.DownloadLimitPolicy); ok {
			dlPolicy = p
			dec := p.AdmitDownload(r.Context(), viewer, key, 0)
			if !dec.Allowed {
				writeDownloadLimit(w, dec)
				return
			}
			booking = dec.Booking
			defer func() {
				if booking.ID != "" && !served {
					dlPolicy.ReleaseDownloadReservation(context.Background(), viewer, key, booking)
				}
			}()
		}
	}
	media, err := i.host.KindStreams.OpenKind(r.Context(), viewer, key, reading.AcceptPatterns)
	if err != nil {
		if errors.Is(err, frontend.ErrArchiveUnstreamable) {
			http.Error(w, "Unsupported book format", http.StatusUnprocessableEntity)
			return
		}
		streamError(i.protocol, w, err, r.Header.Get("Accept-Language"))
		return
	}
	if media == nil {
		streamError(i.protocol, w, frontend.ErrNotAvailable, r.Header.Get("Accept-Language"))
		return
	}
	if media.Closer != nil {
		defer media.Closer.Close()
	}
	if !reading.StreamReady(media) {
		streamError(i.protocol, w, frontend.ErrNotAvailable, r.Header.Get("Accept-Language"))
		return
	}
	rep, ok := reading.Describe(r.Context(), media, detail.Title)
	if !ok {
		http.Error(w, "Unsupported book format", http.StatusUnprocessableEntity)
		return
	}
	if dlPolicy != nil && media.Size > 0 {
		if rec := dlPolicy.ReconcileDownloadBytes(r.Context(), viewer, key, booking, media.Size); !rec.Allowed {
			writeDownloadLimit(w, rec)
			return
		}
	}
	if dlPolicy != nil {
		dlPolicy.RecordDownloadBytes(context.WithoutCancel(r.Context()), viewer, key, booking, media.Size)
	}
	served = true
	file := bookFileMetadata{representation: rep, expires: time.Now().Add(5 * time.Minute)}
	i.bookFiles.mu.Lock()
	if i.bookFiles.files == nil {
		i.bookFiles.files = lru.New(lru.Options[bookFileKey, bookFileMetadata]{MaxEntries: 512})
	}
	i.bookFiles.files.Add(cacheKey, file)
	i.bookFiles.mu.Unlock()
	setBookDisposition(w, rep.Filename, attachment)
	r = r.WithContext(frontend.WithDownloadRange(r.Context()))
	rep.Serve(w, r, media.ReaderAt, func(offset int64, cause error) {
		slog.Warn("book source read failed", "key", key, "offset", offset, "cause", logredact.String(cause.Error()))
		i.bookFiles.mu.Lock()
		if cached, _ := i.bookFiles.files.Peek(cacheKey); cached == file {
			i.bookFiles.files.Remove(cacheKey)
		}
		i.bookFiles.mu.Unlock()
	})
}

func (c *bookFileCache) current(key bookFileKey, title frontend.Title) (reading.Representation, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.files == nil {
		return reading.Representation{}, false
	}
	file, ok := c.files.Get(key)
	return file.representation, ok && time.Now().Before(file.expires) && file.representation.Revision == reading.RevisionOf(title)
}

func setBookDisposition(w http.ResponseWriter, filename string, attachment bool) {
	mediasafety.SetHeaders(w)
	dispType := "inline"
	if attachment {
		dispType = "attachment"
	}
	if disp := mime.FormatMediaType(dispType, map[string]string{"filename": filename}); disp != "" {
		w.Header().Set("Content-Disposition", disp)
	}
}
