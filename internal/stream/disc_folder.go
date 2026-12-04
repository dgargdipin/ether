package stream

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/archive"
	discapi "github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/iso"
	"github.com/braedonsaunders/ether/internal/nzb"
)

// discFolder indexes a release's members by logical disc path. Opening a
// member defers planning its bytes until the engine needs that member.
type discFolder struct {
	names   []string
	display map[string]string
	open    func(context.Context, string) (*plan, error)
}

var dvdFolderFile = regexp.MustCompile(`^(?:VIDEO_TS|VTS_[0-9]{2}_[0-9])\.(?:IFO|VOB|BUP)$`)

func isRestoredDiscCandidate(p *plan) bool {
	name := p.member
	if name == "" {
		name = p.name
	}
	if isISOName(name) {
		return true
	}
	_, member := discPath(name)
	return strings.HasSuffix(member, ".VOB") || strings.HasSuffix(member, ".M2TS")
}

func discPath(name string) (root, member string) {
	normalized := "/" + strings.ToUpper(strings.ReplaceAll(name, "\\", "/"))
	for _, dir := range []string{"/VIDEO_TS/", "/BDMV/"} {
		if at := strings.Index(normalized, dir); at >= 0 {
			return normalized[:at], normalized[at+1:]
		}
	}
	if path.Base(normalized) == normalized[1:] && dvdFolderFile.MatchString(normalized[1:]) {
		return "", "VIDEO_TS" + normalized
	}
	return "", ""
}

func (b *builder) attachPostedDisc(ctx context.Context, p *plan) {
	if len(p.vols) != 1 {
		return
	}
	root, selected := discPath(p.vols[0].discMemberName())
	if !strings.HasSuffix(selected, ".VOB") && !strings.HasSuffix(selected, ".M2TS") {
		return
	}
	members := make(map[string]*postedFile)
	for _, pf := range b.rel.files {
		base, name := discPath(pf.discMemberName())
		if base != root || !fs.ValidPath(name) || name == "." {
			continue
		}
		if members[name] != nil {
			return
		} // ambiguous disc root
		members[name] = pf
	}
	if len(members) == 0 || len(members) > 8192 {
		return
	}
	r, engine, priority, fetch := b.rel, b.e, b.prio, b.fo
	folder := &discFolder{names: make([]string, 0, len(members)), display: make(map[string]string, len(members))}
	folder.open = func(ctx context.Context, name string) (*plan, error) {
		pf := members[name]
		if pf == nil {
			return nil, fs.ErrNotExist
		}
		if pf == p.vols[0] {
			return p, nil
		}
		b := builder{rel: r, e: engine, prio: priority, fo: fetch}
		return b.planPlainRaw(ctx, pf)
	}
	for name, member := range members {
		folder.names = append(folder.names, name)
		folder.display[name] = discDisplayName(member.discMemberName(), name)
	}
	b.attachDiscFolder(ctx, p, selected, folder)
}

// attachArchiveDisc reuses the already parsed archive member directory. The
// planner maps only the requested member when navigation opens it.
func (b *builder) attachArchiveDisc(ctx context.Context, p *plan, members []archive.Member, chosen *archive.Member, planMember func(context.Context, *archive.Member) (*plan, error)) {
	root, selected := discPath(chosen.Name)
	if !strings.HasSuffix(selected, ".VOB") && !strings.HasSuffix(selected, ".M2TS") {
		return
	}
	files := make(map[string]*archive.Member)
	folder := &discFolder{display: make(map[string]string)}
	for i := range members {
		m := &members[i]
		base, name := discPath(m.Name)
		if base != root || !fs.ValidPath(name) || name == "." || m.Dir || m.Size <= 0 || m.Streamable() != nil {
			continue
		}
		if files[name] != nil || len(files) >= 8192 {
			return
		}
		files[name] = m
		folder.names = append(folder.names, name)
		folder.display[name] = discDisplayName(m.Name, name)
	}
	folder.open = func(ctx context.Context, name string) (*plan, error) {
		m := files[name]
		if m == nil {
			return nil, fs.ErrNotExist
		}
		if m == chosen {
			return p, nil
		}
		return planMember(ctx, m)
	}
	b.attachDiscFolder(ctx, p, selected, folder)
}

func discDisplayName(source, logical string) string {
	display := strings.Split(strings.ReplaceAll(source, "\\", "/"), "/")
	depth := strings.Count(logical, "/") + 1
	if len(display) >= depth {
		return strings.Join(display[len(display)-depth:], "/")
	}
	return "VIDEO_TS/" + display[len(display)-1]
}

func (b *builder) attachDiscFolder(ctx context.Context, p *plan, selected string, folder *discFolder) {
	if _, exists := folder.display["VIDEO_TS/VIDEO_TS.IFO"]; exists && strings.HasPrefix(selected, "VIDEO_TS/") {
		p.disc = &disc{folder: folder, an: &iso.Analysis{Menus: iso.Menus{Format: "dvd", FirstPlay: discapi.DVD, TopMenu: discapi.DVD}}}
	} else if _, exists := folder.display["BDMV/INDEX.BDMV"]; exists && strings.HasPrefix(selected, "BDMV/") {
		p.disc = &disc{folder: folder, an: &iso.Analysis{Menus: b.inspectPostedBluRay(ctx, folder)}}
	}
}

// expandDiscFolder turns an identified VIDEO_TS or BDMV folder into its
// authored main feature. The selected cells/play items are subsequently
// mapped by the same code used for interactive disc playback.
func (b *builder) expandDiscFolder(ctx context.Context, d *disc) (*plan, error) {
	switch d.an.Menus.Format {
	case "dvd":
		return b.expandDVD(ctx, d)
	case "bluray":
		return b.expandBluRayFolder(ctx, d)
	default:
		return nil, fmt.Errorf("%w: unrecognised disc folder", ErrNoPlayableFile)
	}
}

func (b *builder) expandBluRayFolder(ctx context.Context, d *disc) (*plan, error) {
	if d.folder == nil {
		return nil, fmt.Errorf("%w: Blu-ray folder is unavailable", ErrNoPlayableFile)
	}
	type candidate struct {
		playlist int
		name     string
		ticks    int64
		bytes    int64
		clips    int
	}
	var best candidate
	var copied int64
	names := slices.Clone(d.folder.names)
	slices.Sort(names)
	planCache := make(map[string]*plan)
	open := func(name string) (*plan, error) {
		if p := planCache[name]; p != nil {
			return p, nil
		}
		p, err := d.folder.open(ctx, name)
		if err == nil {
			planCache[name] = p
		}
		return p, err
	}
	playlists := 0
	for _, name := range names {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !strings.HasPrefix(name, "BDMV/PLAYLIST/") || !strings.HasSuffix(name, ".MPLS") || playlists >= 4096 {
			continue
		}
		playlists++
		p, err := open(name)
		if err != nil || p.size <= 0 || p.size > 1<<20 || copied+p.size > 64<<20 {
			continue
		}
		data := make([]byte, p.size)
		reader := planReader{ctx: ctx, e: b.e, rel: b.rel, p: p, prio: b.prio, fo: b.fo}
		if _, err := reader.ReadAt(data, 0); err != nil {
			continue
		}
		copied += p.size
		playlist, err := iso.ParseMPLS(data)
		if err != nil || len(playlist.PlayItems) == 0 {
			continue
		}
		seen := make(map[string]bool)
		var uniqueBytes int64
		resolved := true
		for _, item := range playlist.PlayItems {
			clip := "BDMV/STREAM/" + strings.ToUpper(item.ClipName) + ".M2TS"
			if d.folder.display[clip] == "" {
				resolved = false
				break
			}
			if !seen[clip] {
				cp, err := open(clip)
				if err != nil || cp.size <= 0 {
					resolved = false
					break
				}
				seen[clip] = true
				uniqueBytes += cp.size
			}
		}
		base := strings.TrimSuffix(path.Base(name), path.Ext(name))
		number, numberErr := strconv.Atoi(base)
		cand := candidate{playlist: number, name: name, ticks: playlist.DurationTicks(), bytes: uniqueBytes, clips: len(seen)}
		if !resolved || numberErr != nil || cand.ticks <= 0 {
			continue
		}
		if best.name == "" || cand.bytes > best.bytes || cand.bytes == best.bytes && cand.clips > best.clips {
			best = cand
		}
	}
	if best.name == "" {
		return nil, fmt.Errorf("%w: Blu-ray folder has no resolvable main feature playlist", ErrNoPlayableFile)
	}
	b.e.log.Info("Blu-ray main feature playlist resolved", "playlist", best.name, "source_kind", "m2ts", "unique_clips", best.clips, "unique_clip_bytes", best.bytes, "duration_seconds", best.ticks/45000)
	media := &discImage{ctx: ctx, e: b.e, rel: b.rel, d: d}
	name, files, err := media.playlistFiles(ctx, best.playlist)
	if err != nil {
		return nil, err
	}
	group, mapped := mapDiscSelection(files)
	p, err := b.isoPlan(group, name, mapped)
	if err != nil {
		return nil, err
	}
	p.disc = d
	p.authoredDuration = time.Duration(best.ticks) * time.Second / 45000
	return p, nil
}

func (b *builder) inspectPostedBluRay(ctx context.Context, folder *discFolder) iso.Menus {
	index, err := folder.open(ctx, "BDMV/INDEX.BDMV")
	if err != nil {
		return iso.Menus{Format: "bluray"}
	}
	read := func(p *plan) planReader {
		return planReader{ctx: ctx, e: b.e, rel: b.rel, p: p, prio: b.prio, fo: b.fo}
	}
	indexReader := read(index)
	var movieRead func([]byte, int64) (int, error)
	if movie, movieErr := folder.open(ctx, "BDMV/MOVIEOBJECT.BDMV"); movieErr == nil {
		movieReader := read(movie)
		movieRead = movieReader.ReadAt
	}
	detect := func(ig bool) iso.Menus {
		return iso.DetectBluRayMenusWithNavigation(indexReader.ReadAt, movieRead, ig)
	}
	menus := detect(false)
	if menus.TopMenu == discapi.BDJ && menus.FirstPlay == discapi.BDJ {
		return menus
	}
	slices.Sort(folder.names)
	count := 0
	for _, name := range folder.names {
		if !strings.HasPrefix(name, "BDMV/PLAYLIST/") || !strings.HasSuffix(name, ".MPLS") {
			continue
		}
		if ctx.Err() != nil || count >= 32 {
			break
		}
		count++
		p, err := folder.open(ctx, name)
		if err != nil || p.size <= 0 || p.size > 128<<10 {
			continue
		}
		data := make([]byte, p.size)
		if _, err := read(p).ReadAt(data, 0); err != nil {
			continue
		}
		if playlist, err := iso.ParseMPLS(data); err == nil && playlist.InteractiveGraphics {
			return detect(true)
		}
	}
	return menus
}

// Confirm the movie candidate belongs to the same authored disc root before
// exempting its numbered stream filename from movie-pack name matching.
func (b *builder) isPostedDiscStream(pf *postedFile) bool {
	root, member := discPath(pf.discMemberName())
	index := ""
	switch {
	case strings.HasPrefix(member, "BDMV/STREAM/") && strings.HasSuffix(member, ".M2TS"):
		index = "BDMV/INDEX.BDMV"
	case strings.HasPrefix(member, "VIDEO_TS/") && strings.HasSuffix(member, ".VOB"):
		index = "VIDEO_TS/VIDEO_TS.IFO"
	}
	if index == "" {
		return false
	}
	for _, f := range b.rel.files {
		if base, path := discPath(f.discMemberName()); base == root && path == index {
			return true
		}
	}
	return false
}

// The normal obfuscation probe stops as soon as it finds the largest video.
// A verified disc path needs its small index, playlists and companion files
// as well. Recover those names from the existing PAR2 index with bounded reads.
func (b *builder) recoverPostedDiscNames(ctx context.Context, selected *postedFile) error {
	_, name := discPath(selected.discMemberName())
	if !strings.HasPrefix(name, "BDMV/STREAM/") && !strings.HasPrefix(name, "VIDEO_TS/") {
		return nil
	}
	set := b.rel.par2Ready()
	if set == nil {
		return nil
	}
	var unknown []*postedFile
	b.rel.infoMu.RLock()
	for _, pf := range b.rel.files {
		_, member := discPath(pf.discMemberName())
		if pf.file.Info.Kind == nzb.KindUnknown && member == "" && len(pf.file.Segments) > 0 {
			unknown = append(unknown, pf)
		}
	}
	b.rel.infoMu.RUnlock()
	if len(unknown) == 0 {
		return nil
	}
	slices.SortStableFunc(unknown, func(a, b *postedFile) int { return cmp.Compare(a.file.Bytes(), b.file.Bytes()) })
	unknown = unknown[:min(len(unknown), min(max(b.e.opts.MaxProbes, 32), 192))]
	_, _, err := b.probeObfuscated(ctx, unknown, set, nil)
	return err
}
