package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	discapi "github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/iso"
)

type discImage struct {
	foreign   *foreignDisc
	ctx       context.Context
	e         *Engine
	rel       *release
	d         *disc
	releaseID string
	files     map[string]iso.File
	close     sync.Once
}

func (s *source) DiscMenus() iso.Menus {
	d := s.plan.disc
	if d == nil && s.plan.restored {
		d = s.rel.discRecovery.Load()
	}
	if d == nil {
		return iso.Menus{}
	}
	return d.an.Menus
}

// SameDiscPlayback verifies that another source is a view of the same retained
// release, with the same byte ranges and timestamp adjustments.
func (s *source) SameDiscPlayback(other core.MediaSource) bool {
	o, ok := other.(*source)
	if !ok || s.e != o.e || s.rel != o.rel || s.Size() != o.Size() {
		return false
	}
	a, b := s.plan, o.plan
	return a.encrypted == b.encrypted && slices.Equal(a.vols, b.vols) &&
		slices.Equal(a.layout().ext, b.layout().ext) && sameDiscTimeline(a.spans, b.spans) &&
		slices.Equal(a.sub, b.sub)
}

func sameDiscTimeline(a, b []clipSpan) bool {
	if slices.Equal(a, b) {
		return true
	}
	for _, spans := range [][]clipSpan{a, b} {
		for _, span := range spans {
			if span.delta != 0 {
				return false
			}
		}
	}
	return true // Both are byte-identical to the unadjusted clip stream.
}

// InspectDisc verifies cached disc layout facts before playback tries to
// interpret the default feature as the full catalogue title.
func (s *source) InspectDisc(ctx context.Context) iso.Menus {
	d, err := s.discLayout(ctx)
	if err != nil || d == nil {
		return iso.Menus{}
	}
	return d.an.Menus
}

func (s *source) discLayout(ctx context.Context) (*disc, error) {
	d := s.plan.disc
	if d == nil && s.plan.restored {
		ext := strings.ToLower(path.Ext(s.plan.name))
		if isISOName(s.plan.member) || ext == ".vob" || ext == ".m2ts" {
			var err error
			d, err = s.recoverDisc(ctx)
			if err != nil {
				return nil, err
			}
		}
	}
	return d, nil
}

func (s *source) OpenDisc(ctx, lifetime context.Context) (core.DiscMedia, error) {
	d, err := s.discLayout(ctx)
	if err != nil {
		return nil, err
	}
	if d == nil || d.an.Menus.Format == "" {
		return nil, discapi.ErrUnsupported
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.e.mu.Lock()
	defer s.e.mu.Unlock()
	if s.closed || s.e.closed || ctx.Err() != nil || lifetime.Err() != nil {
		return nil, core.ErrNotAvailable
	}
	s.rel.refs++
	image := &discImage{ctx: lifetime, e: s.e, rel: s.rel, d: d, releaseID: s.releaseID, files: indexDiscFiles(d.an.Files)}
	return image, nil
}

// A legacy vault record can store only the main feature layout. Rebuild
// disc metadata on an explicit menu start and keep normal playback's plan.
func (s *source) recoverDisc(ctx context.Context) (*disc, error) {
	r := s.rel
	select {
	case r.planGate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-r.planGate }()
	if d := r.discRecovery.Load(); d != nil {
		return d, nil
	}
	b := builder{e: s.e, rel: r, prio: core.PriorityLive, fo: fetchOpts{cacheID: s.releaseID}}
	p, err := b.build(ctx)
	if err != nil {
		return nil, err
	}
	if p.disc != nil {
		r.discRecovery.Store(p.disc)
	}
	return p.disc, nil
}

func indexDiscFiles(files []iso.File) map[string]iso.File {
	index := make(map[string]iso.File, len(files))
	for _, file := range files {
		index[strings.ToUpper(file.Path)] = file
	}
	return index
}

func newForeignDiscImage(ctx context.Context, d *disc, source *foreignDisc) *discImage {
	return &discImage{ctx: ctx, d: d, foreign: source, files: indexDiscFiles(d.an.Files)}
}

func (d *discImage) Close() error {
	var err error
	d.close.Do(func() {
		if d.foreign != nil {
			err = d.foreign.release()
		} else {
			d.e.release(d.rel)
		}
	})
	return err
}

func (d *discImage) reader(ctx context.Context, p *plan) io.ReaderAt {
	if d.foreign != nil {
		return contextualMediaReader{ctx: ctx, src: d.foreign.source}
	}
	priority := core.PriorityLive
	if core.DiscPrewarm(ctx) {
		priority = core.PriorityPrefetch
	}
	return planReader{ctx: core.WithStreamKey(ctx, d.rel), e: d.e, rel: d.rel, p: p, prio: priority, fo: fetchOpts{cacheID: d.releaseID, noRepair: priority != core.PriorityLive}, verifyOnFailure: true}
}

func (d *discImage) OpenImage(ctx context.Context) (discapi.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.d.p == nil {
		return nil, fs.ErrNotExist
	}
	// The sidecar owns this handle and can cancel in-flight sector reads
	// independently of the retained disc, including during startup failure.
	return newDiscFile(d.reader(ctx, d.d.p), d.d.p.name, d.d.p.size), nil
}

func (d *discImage) Open(ctx context.Context, name string) (discapi.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !fs.ValidPath(name) || name == "." {
		return nil, fs.ErrNotExist
	}
	f, p, err := d.member(ctx, strings.ToUpper(name))
	if err != nil {
		return nil, err
	}
	reader := discMemberReader{file: f, image: d.reader(ctx, p)}
	return newDiscFile(reader, f.Base(), f.Size), nil
}

func (d *discImage) ReadDir(ctx context.Context, name string) ([]fs.DirEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if name == "" {
		name = "."
	}
	if !fs.ValidPath(name) {
		return nil, fs.ErrNotExist
	}
	prefix := ""
	if name != "." {
		prefix = strings.ToUpper(name) + "/"
	}
	depth := strings.Count(prefix, "/")
	children := make(map[string]discFileInfo)
	add := func(key, original string, size int64) {
		rest, ok := strings.CutPrefix(key, prefix)
		if !ok || rest == "" {
			return
		}
		child, _, directory := strings.Cut(rest, "/")
		childName := strings.Split(original, "/")[depth]
		if directory {
			size = 0
		}
		children[child] = discFileInfo{name: childName, size: size, directory: directory}
	}
	if d.d.folder != nil {
		for _, file := range d.d.folder.names {
			add(file, d.d.folder.display[file], 0)
		}
	} else {
		for _, file := range d.d.an.Files {
			add(strings.ToUpper(file.Path), file.Path, file.Size)
		}
	}
	if len(children) == 0 && name != "." {
		return nil, fs.ErrNotExist
	}
	out := make([]fs.DirEntry, 0, len(children))
	for _, entry := range children {
		out = append(out, fs.FileInfoToDirEntry(entry))
	}
	slices.SortFunc(out, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return out, nil
}

func (d *discImage) member(ctx context.Context, name string) (iso.File, *plan, error) {
	if folder := d.d.folder; folder != nil {
		p, err := folder.open(ctx, name)
		if err != nil {
			return iso.File{}, nil, err
		}
		f := iso.File{Path: name, Size: p.size, Extents: []iso.Extent{{Length: p.size}}}
		return f, p, nil
	}
	f, found := d.files[name]
	if !found {
		return iso.File{}, nil, fs.ErrNotExist
	}
	return f, d.d.p, nil
}

type discMemberReader struct {
	file  iso.File
	image io.ReaderAt
}

func (r discMemberReader) ReadAt(p []byte, off int64) (int, error) {
	return r.file.ReadAt(r.image, p, off)
}

type discFile struct {
	*io.SectionReader
	info discFileInfo
}

func newDiscFile(r io.ReaderAt, name string, size int64) *discFile {
	return &discFile{SectionReader: io.NewSectionReader(r, 0, size), info: discFileInfo{name: name, size: size}}
}

func (f *discFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (*discFile) Close() error                 { return nil }

type discFileInfo struct {
	name      string
	size      int64
	directory bool
}

func (f discFileInfo) Name() string { return f.name }
func (f discFileInfo) Size() int64  { return f.size }
func (f discFileInfo) Mode() fs.FileMode {
	if f.directory {
		return fs.ModeDir | 0555
	}
	return 0444
}
func (discFileInfo) ModTime() time.Time { return time.Time{} }
func (f discFileInfo) IsDir() bool      { return f.directory }
func (discFileInfo) Sys() any           { return nil }

func (d *discImage) Select(ctx context.Context, target discapi.PlaybackTarget) (core.MediaSource, error) {
	var files []discSelectionFile
	var name string
	var ticks int64
	var err error
	switch {
	case target.DVD != nil && target.Playlist == nil && d.d.an.Menus.Format == "dvd":
		name, files, err = d.dvdFiles(ctx, target.DVD)
	case target.Playlist != nil && target.DVD == nil && d.d.an.Menus.Format == "bluray":
		if len(target.BluRayPlayItems) > 0 {
			name, files, ticks, err = d.playItemFiles(ctx, *target.Playlist, target.BluRayPlayItems)
		} else {
			name, files, ticks, err = d.playlistFiles(ctx, *target.Playlist)
		}
	default:
		return nil, discapi.ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	b := builder{rel: d.rel, e: d.e}
	group, mapped := mapDiscSelection(files)
	if d.foreign != nil {
		feature, err := d.foreign.feature(d.d, name, mapped)
		if err != nil {
			return nil, err
		}
		feature.authoredDuration = iso.BluRayDuration(ticks)
		return feature, nil
	}
	p, err := b.isoPlan(group, name, mapped)
	if err != nil {
		return nil, err
	}
	p.authoredDuration = iso.BluRayDuration(ticks)
	d.e.mu.Lock()
	if d.e.closed || d.ctx.Err() != nil || ctx.Err() != nil {
		d.e.mu.Unlock()
		return nil, core.ErrNotAvailable
	}
	d.rel.refs++
	src := newSource(d.e, d.rel, p, d.releaseID+"#"+name)
	d.e.mu.Unlock()
	d.e.registerHomes(ctx, d.rel, src.releaseID)
	return src, nil
}

// mapDiscSelection is shared by authored menu handoff and ordinary main-
// feature planning. It preserves cell/play-item order while assigning each
// separately planned folder member to an isoPlan input slot.
func mapDiscSelection(files []discSelectionFile) ([]*disc, []isoFile) {
	group := make([]*disc, 0, len(files))
	mapped := make([]isoFile, 0, len(files))
	positions := make(map[*plan]int)
	for _, f := range files {
		slot, exists := positions[f.plan]
		if !exists {
			slot = len(group)
			positions[f.plan] = slot
			group = append(group, &disc{p: f.plan})
		}
		f.disc = slot
		mapped = append(mapped, f.isoFile)
	}
	return group, mapped
}

type discSelectionFile struct {
	isoFile
	plan *plan
}

func (d *discImage) dvdFiles(ctx context.Context, t *discapi.DVDTarget) (string, []discSelectionFile, error) {
	if t.VTS < 0 || t.VTS > 99 || t.LastSector < t.FirstSector || (!t.Menu && t.VTS == 0) {
		return "", nil, discapi.ErrInvalid
	}
	first := int64(t.FirstSector) * 2048
	left := (int64(t.LastSector) - int64(t.FirstSector) + 1) * 2048
	var files []discSelectionFile
	part, last := 1, 9
	if t.Menu {
		part, last = 0, 0
	}
	for ; part <= last && left > 0; part++ {
		base := fmt.Sprintf("VTS_%02d_%d.VOB", t.VTS, part)
		if t.VTS == 0 {
			base = "VIDEO_TS.VOB"
		}
		f, p, err := d.member(ctx, "VIDEO_TS/"+base)
		if err != nil {
			return "", nil, err
		}
		if first >= f.Size {
			first -= f.Size
			continue
		}
		size := min(left, f.Size-first)
		var extents []iso.Extent
		var skip = first
		var remaining = size
		for _, extent := range f.Extents {
			if skip >= extent.Length {
				skip -= extent.Length
				continue
			}
			length := min(remaining, extent.Length-skip)
			extents = append(extents, iso.Extent{Offset: extent.Offset + skip, Length: length})
			remaining -= length
			skip = 0
			if remaining == 0 {
				break
			}
		}
		if remaining != 0 {
			return "", nil, ErrCorrupt
		}
		files = append(files, discSelectionFile{plan: p, isoFile: isoFile{File: iso.File{Path: f.Path, Size: size, Extents: extents}}})
		left -= size
		first = 0
	}
	if left != 0 {
		return "", nil, discapi.ErrInvalid
	}
	return fmt.Sprintf("dvd-vts%02d-%t-%d-%d.vob", t.VTS, t.Menu, t.FirstSector, t.LastSector), files, nil
}

func (d *discImage) playlistFiles(ctx context.Context, n int) (string, []discSelectionFile, int64, error) {
	if n < 0 || n > 99999 {
		return "", nil, 0, discapi.ErrInvalid
	}
	base := fmt.Sprintf("%05d.MPLS", n)
	name := "BDMV/PLAYLIST/" + base
	f, p, err := d.member(ctx, name)
	if errors.Is(err, fs.ErrNotExist) {
		name = "BDMV/BACKUP/PLAYLIST/" + base
		f, p, err = d.member(ctx, name)
	}
	if err != nil {
		return "", nil, 0, err
	}
	if f.Size <= 0 || f.Size > 4<<20 {
		return "", nil, 0, fs.ErrNotExist
	}
	data := make([]byte, f.Size)
	if _, err := f.ReadAt(d.reader(ctx, p), data, 0); err != nil {
		return "", nil, 0, err
	}
	pl, err := iso.ParseMPLS(data)
	if err != nil {
		return "", nil, 0, discapi.ErrInvalid
	}
	resolved, members, err := d.resolveBluRay(ctx, name, pl.PlayItems, nil)
	return bluRayFeatureName(base), d.bluRaySelection(ctx, resolved, members), resolved.Ticks, err
}

func (d *discImage) playItemFiles(ctx context.Context, n int, items []discapi.BluRayPlayItem) (string, []discSelectionFile, int64, error) {
	if n < 0 || n > 99999 {
		return "", nil, 0, discapi.ErrInvalid
	}
	intervals := make([]iso.MPLSPlayItem, 0, len(items))
	for _, item := range items {
		intervals = append(intervals, iso.MPLSPlayItem{ClipName: item.Clip, STCID: item.STCID, InTime: item.InTime, OutTime: item.OutTime})
	}
	resolved, members, err := d.resolveBluRay(ctx, "", intervals, nil)
	return bluRayFeatureName(fmt.Sprintf("%05d", n)), d.bluRaySelection(ctx, resolved, members), resolved.Ticks, err
}

func (d *discImage) resolveBluRay(ctx context.Context, name string, items []iso.MPLSPlayItem, members map[string]discSelectionFile) (iso.BluRayPlaylist, map[string]discSelectionFile, error) {
	if members == nil {
		members = make(map[string]discSelectionFile)
	}
	resolved, ok := iso.ResolveBluRayPlaylist(ctx, name, items, func(name string) (uint64, int) {
		m, cached := members[name]
		if !cached {
			f, p, err := d.member(ctx, name)
			if err == nil {
				m = discSelectionFile{plan: p, isoFile: isoFile{File: f}}
			}
			members[name] = m
		}
		return uint64(max(0, m.Size)), len(m.Extents)
	})
	if !ok {
		if err := ctx.Err(); err != nil {
			return resolved, members, err
		}
		return resolved, members, discapi.ErrInvalid
	}
	return resolved, members, nil
}

func (d *discImage) bluRaySelection(ctx context.Context, playlist iso.BluRayPlaylist, members map[string]discSelectionFile) []discSelectionFile {
	files := make([]discSelectionFile, 0, len(playlist.Items))
	bounds := iso.BluRayByteRanges(func(name string) []byte {
		f, p, err := d.member(ctx, name)
		if err != nil || f.Size <= 0 || f.Size > iso.MaxCLPIBytes {
			return nil
		}
		data := make([]byte, f.Size)
		if _, err := f.ReadAt(d.reader(ctx, p), data, 0); err != nil {
			return nil
		}
		return data
	})
	for _, item := range iso.CoalesceBluRayIntervals(playlist.Items) {
		f := members[item.Path]
		off, size := bounds(item, f.Size)
		f.File = iso.SliceBluRayFile(f.File, off, size)
		f.inTicks, f.durationTicks, f.timed = int64(item.InTime), int64(item.OutTime-item.InTime), true
		files = append(files, f)
	}
	return files
}

func bluRayFeatureName(playlist string) string {
	base := path.Base(playlist)
	return "playlist-" + strings.TrimSuffix(base, path.Ext(base)) + ".m2ts"
}
