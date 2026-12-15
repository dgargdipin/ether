package stream

import (
	"context"
	"io"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/iso"
)

// ExpandDiscSource maps a backend's raw ISO to the normal playable feature.
// The media source keeps the provider's existing range reader and release
// identity, and retains the same image for a later navigation session.
func ExpandDiscSource(ctx context.Context, raw core.MediaSource) (core.MediaSource, error) {
	if raw == nil || !isISOName(raw.Name()) {
		return raw, nil
	}
	op, cancel := context.WithTimeout(ctx, isoAnalyzeTimeout)
	defer cancel()
	an, err := iso.Analyze(op, contextualMediaReader{ctx: op, src: raw}, raw.Size(), nil)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	backing := &foreignDisc{source: raw}
	backing.refs.Store(1)
	defer backing.release()
	d := &disc{p: &plan{name: raw.Name(), size: raw.Size()}, an: an}

	var name string
	var files []isoFile
	var duration time.Duration
	if an.Menus.Format == "dvd" {
		image := newForeignDiscImage(op, d, backing)
		var selection []discSelectionFile
		name, selection, duration, err = image.dvdFeatureFiles(op)
		if err != nil {
			return nil, err
		}
		_, files = mapDiscSelection(selection)
	} else {
		var selected []iso.File
		selected, name = isoFeature(an, raw.Name())
		if len(selected) == 0 {
			return nil, ErrNoPlayableFile
		}
		files = discFiles(0, selected, an)
	}
	feature, err := backing.feature(d, name, files)
	if err != nil {
		return nil, err
	}
	if duration > 0 {
		feature.authoredDuration = duration
	} else {
		feature.authoredDuration = iso.BluRayDuration(an.DurationTicks)
	}
	return feature, nil
}

// foreignDisc owns the provider reader independent of each feature/cell and
// the navigation session. A playback preparation can end while the disc
// session still holds the exact same image open.
type foreignDisc struct {
	source core.MediaSource
	refs   atomic.Int64
}

func (d *foreignDisc) acquire() bool {
	for {
		count := d.refs.Load()
		if count == 0 {
			return false
		}
		if d.refs.CompareAndSwap(count, count+1) {
			return true
		}
	}
}

func (d *foreignDisc) release() error {
	if d.refs.Add(-1) == 0 {
		return d.source.Close()
	}
	return nil
}

type contextualMediaReader struct {
	ctx context.Context
	src core.MediaSource
}

func (r contextualMediaReader) ReadAt(p []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if contextual, ok := r.src.(interface {
		ReadAtContext(context.Context, []byte, int64) (int, error)
	}); ok {
		return contextual.ReadAtContext(r.ctx, p, off)
	}
	return r.src.ReadAt(p, off)
}

type foreignFeature struct {
	authoredDuration time.Duration
	closeErr         error
	backing          *foreignDisc
	disc             *disc
	name             string
	size             int64
	files            []isoFile
	ends             []int64
	spans            []clipSpan
	close            sync.Once
}

func (d *foreignDisc) feature(image *disc, name string, files []isoFile) (*foreignFeature, error) {
	var size, cum int64
	var base int64 = -1
	ends := make([]int64, len(files))
	clips := make([]clipBoundary, 0, len(files))
	for i, f := range files {
		if f.Size <= 0 || f.Size > math.MaxInt64-size {
			return nil, ErrCorrupt
		}
		var covered int64
		for _, extent := range f.Extents {
			if extent.Offset < 0 || extent.Offset > d.source.Size() || extent.Length <= 0 ||
				extent.Length > d.source.Size()-extent.Offset || extent.Length > f.Size-covered {
				return nil, ErrCorrupt
			}
			covered += extent.Length
		}
		if covered != f.Size {
			return nil, ErrCorrupt
		}
		size += f.Size
		ends[i] = size
		if f.timed {
			in := f.inTicks * 2
			if base < 0 {
				base = in
			}
			clips = append(clips, clipBoundary{byteLen: f.Size, delta90k: base + cum - in})
			cum += f.durationTicks * 2
		}
	}
	if !d.acquire() {
		return nil, core.ErrNotAvailable
	}
	var spans []clipSpan
	if len(clips) == len(files) {
		spans = clipSpans(clips)
	}
	return &foreignFeature{backing: d, disc: image, name: name, size: size, files: files, ends: ends, spans: spans}, nil
}

func (s *foreignFeature) AuthoredDuration() time.Duration { return s.authoredDuration }

func (s *foreignFeature) Name() string         { return s.name }
func (s *foreignFeature) Size() int64          { return s.size }
func (s *foreignFeature) ReleaseID() string    { return s.backing.source.ReleaseID() }
func (s *foreignFeature) DiscMenus() iso.Menus { return s.disc.an.Menus }

func (s *foreignFeature) Close() error {
	s.close.Do(func() { s.closeErr = s.backing.release() })
	return s.closeErr
}

func (s *foreignFeature) UsesUsenetReadCallback() bool {
	src, ok := s.backing.source.(core.UsenetArticleSource)
	return ok && src.UsesUsenetReadCallback()
}

func (s *foreignFeature) Origin() string {
	if src, ok := s.backing.source.(core.OriginSource); ok {
		return src.Origin()
	}
	return ""
}

func (s *foreignFeature) OpenDisc(ctx, lifetime context.Context) (core.DiscMedia, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := lifetime.Err(); err != nil {
		return nil, err
	}
	if s.DiscMenus().Format == "" {
		return nil, core.ErrNotAvailable
	}
	if !s.backing.acquire() {
		return nil, core.ErrNotAvailable
	}
	return newForeignDiscImage(lifetime, s.disc, s.backing), nil
}

func (s *foreignFeature) ReadAt(data []byte, off int64) (int, error) {
	return s.ReadAtContext(context.Background(), data, off)
}

func (s *foreignFeature) ReadAtContext(ctx context.Context, data []byte, off int64) (int, error) {
	r := contextualMediaReader{ctx: ctx, src: s.backing.source}
	read := func(dst []byte, start int64) (int, error) { return s.read(r, dst, start) }
	n, err := read(data, off)
	if n > 0 && len(s.spans) > 0 {
		if remuxErr := remux(s.spans, data[:n], off, read); remuxErr != nil {
			return 0, remuxErr
		}
	}
	return n, err
}

func (s *foreignFeature) read(r io.ReaderAt, data []byte, off int64) (int, error) {
	if off < 0 {
		return 0, io.EOF
	}
	start := sort.Search(len(s.ends), func(i int) bool { return s.ends[i] > off })
	n := 0
	for i := start; i < len(s.files) && n < len(data); i++ {
		f := s.files[i]
		within := off - (s.ends[i] - f.Size)
		count := min(int64(len(data)-n), f.Size-within)
		copied, err := f.ReadAt(r, data[n:n+int(count)], within)
		n += copied
		if err != nil {
			return n, err
		}
		off += int64(copied)
	}
	if n < len(data) {
		return n, io.EOF
	}
	return n, nil
}

var _ core.DiscMediaSource = (*foreignFeature)(nil)
