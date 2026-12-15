package reading

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rangefile"
)

// TitleRevision is the portion of a book's revision visible without opening it.
type TitleRevision struct {
	UpdatedAt time.Time
	Format    string
}

// RevisionOf returns the current catalogue revision for title.
func RevisionOf(title frontend.Title) TitleRevision {
	format, _ := TitleFormat(title)
	return TitleRevision{UpdatedAt: title.UpdatedAt.UTC(), Format: format}
}

// Representation describes the bytes selected by an actual book open.
type Representation struct {
	Filename, Format, MIME string
	Size                   int64
	Revision               TitleRevision
	etag                   string
	modified               time.Time
}

// Describe builds metadata for a ready book stream. The entity tag includes
// the full catalogue revision and any available source content identifiers.
// Release IDs alone can identify a mutable URL rather than a byte revision.
func Describe(ctx context.Context, media *frontend.KindMedia, title frontend.Title) (Representation, bool) {
	format, mimeType := detectFormat(ctx, media, title)
	if format == "" {
		return Representation{}, false
	}
	rep := Representation{
		Filename: Filename(media.Name, title.Title, format),
		Format:   format,
		MIME:     mimeType,
		Size:     media.Size,
		Revision: RevisionOf(title),
	}
	rel := media.Release
	if !rep.Revision.UpdatedAt.IsZero() || rel.SourceHash != "" || rel.ContentID != "" {
		revision := fmt.Sprintf("book:%s:%q:%q:%q:%q:%q:%q:%q:%s:%s",
			title.Key, media.Name, rep.Filename, rel.ID, rel.SourceHash, rel.ContentID, rep.Format, rep.Revision.Format,
			rep.Revision.UpdatedAt.Format(time.RFC3339Nano), rel.PubDate.UTC().Format(time.RFC3339Nano))
		rep.etag = rangefile.StrongETag(revision, rep.Size, time.Time{})
		rep.modified = rep.Revision.UpdatedAt
		if rep.modified.IsZero() {
			rep.modified = rel.PubDate
		}
	}
	return rep, true
}

// Serve delivers this representation. HEAD can use cached metadata with a nil
// source. A date cannot prove byte identity at subsecond revision precision.
func (rep Representation) Serve(w http.ResponseWriter, r *http.Request, src io.ReaderAt, onFailure func(int64, error)) {
	if rep.etag != "" {
		w.Header().Set("ETag", rep.etag)
	}
	if ifRange := r.Header.Get("If-Range"); r.Header.Get("Range") != "" && ifRange != "" && ifRange != rep.etag {
		r = r.Clone(r.Context())
		r.Header.Del("Range")
	}
	w.Header().Set("Content-Type", rep.MIME)
	w.Header().Set("Cache-Control", "no-store")
	rangefile.ServeChecked(w, r, rep.Filename, "", rep.Size, rep.modified, src, onFailure)
}
