// Adapted from AltMount (internal/importer/archive/iso/bluray.go),
// MIT License, Copyright (c) 2025 Javier Blanco.
// https://github.com/javi11/altmount

package iso

import (
	"context"
	"io"
	"log/slog"
	"sort"
	"strings"
)

// MainFeaturePlaylist is the result of analysing a Blu-ray's BDMV.
// Streams is the ordered list of M2TS file entries that, concatenated,
// form the main feature; the slice is empty if no parseable playlist
// was found.
type MainFeaturePlaylist struct {
	PlaylistName    string         // e.g. "00800.MPLS" — for logging only
	SourceKind      string         // "m2ts" or "ssif" — selected source family
	DurationTicks   int64          // sum of (OUT-IN) at 45 kHz — informational, not used for selection
	Streams         []isoFileEntry // ordered M2TS entries (duplicates preserved if the playlist legitimately repeats a clip)
	UniqueClipBytes uint64         // sum of file sizes of UNIQUE clips referenced; the primary scoring metric
	UniqueClipCount int            // number of distinct clips referenced; scoring tiebreaker
	// ClipInTimes and ClipDurations are parallel to Streams: the MPLS
	// PlayItem IN_time and (OUT−IN) for each stream, in 45 kHz ticks. They
	// drive the continuous-timeline remux of the concatenated clips.
	ClipInTimes   []int64
	ClipDurations []int64
}

// ResolveMainFeature inspects the entries returned by ListISOFiles for a
// Blu-ray (BDMV) structure and returns the playlist that represents the
// main movie. Returns nil if the disc is not BDMV, has no .mpls, or no
// playlist resolves to a non-empty M2TS sequence.
//
// Selection heuristic: pick the playlist with the longest total
// presentation duration. Ties break on PlayItem count (more clips wins),
// then lexicographically smallest filename for determinism.
//
// Failures parsing individual playlists are non-fatal — we skip them and
// keep evaluating the rest, mirroring how every Blu-ray player tolerates
// malformed entries in BDMV/PLAYLIST/.
// If the cumulative parse budget is exhausted, returns the best playlist
// found so far.
func ResolveMainFeature(ctx context.Context, rs io.ReadSeeker, files []isoFileEntry, progress func(done, total int)) *MainFeaturePlaylist {
	return resolveMainFeature(ctx, rs, files, progress, nil)
}

func resolveMainFeature(ctx context.Context, rs io.ReadSeeker, files []isoFileEntry, progress func(done, total int), ig *bool) *MainFeaturePlaylist {
	// Build per-clip indexes. M2TS streams live at BDMV/STREAM/<NNNNN>.M2TS
	// and carry the 2D version (or the only version on a 2D disc). SSIF
	// streams live at BDMV/STREAM/SSIF/<NNNNN>.SSIF and carry the
	// stereoscopic interleaved 3D version — on 3D-only Blu-ray releases
	// the main feature playlist references SSIF clips, while the M2TS
	// directory holds only extras. We prefer M2TS when both exist (smaller
	// bytes, universal playback) and fall back to SSIF when only it
	// resolves the playlist's clip names.
	m2tsByClip := make(map[string]isoFileEntry)
	ssifByClip := make(map[string]isoFileEntry)
	var playlistEntries []isoFileEntry
	for _, f := range files {
		if ctx.Err() != nil {
			return nil
		}
		up := strings.ToUpper(f.path)
		switch {
		case strings.HasPrefix(up, "BDMV/PLAYLIST/") && strings.HasSuffix(up, ".MPLS"):
			// A playlist is a few KiB; one claiming more is damage, and
			// reading it would cost memory and reads for nothing.
			if f.size <= maxPlaylistBytes && len(playlistEntries) < maxPlaylists {
				playlistEntries = append(playlistEntries, f)
			}
		case strings.HasPrefix(up, "BDMV/STREAM/SSIF/") && strings.HasSuffix(up, ".SSIF"):
			base := up[len("BDMV/STREAM/SSIF/") : len(up)-len(".SSIF")]
			ssifByClip[base] = f
		case strings.HasPrefix(up, "BDMV/STREAM/") && strings.HasSuffix(up, ".M2TS"):
			base := up[len("BDMV/STREAM/") : len(up)-len(".M2TS")]
			m2tsByClip[base] = f
		}
	}
	if len(playlistEntries) == 0 || (len(m2tsByClip) == 0 && len(ssifByClip) == 0) {
		return nil
	}

	byLBA := make(map[uint32]int)
	unique := playlistEntries[:0]
	for _, pe := range playlistEntries {
		if ctx.Err() != nil {
			return nil
		}
		if pe.size > 0 && len(pe.extents) == 1 && pe.extents[0].length == pe.size {
			lba := pe.extents[0].lba
			// Aliases start at the same MPLS header. Keep the longest
			// view so a truncated alias cannot hide a complete playlist.
			if i, duplicate := byLBA[lba]; duplicate {
				if old := unique[i]; pe.size > old.size || (pe.size == old.size && pe.path < old.path) {
					unique[i] = pe
				}
				continue
			}
			byLBA[lba] = len(unique)
		}
		unique = append(unique, pe)
	}
	playlistEntries = unique
	sort.Slice(playlistEntries, func(i, j int) bool {
		return playlistEntries[i].path < playlistEntries[j].path
	})

	// Read every playlist up front in as few sequential passes as possible.
	// Reading one .mpls at a time costs a reader teardown + a fresh NNTP
	// fetch of the segment(s) covering it (the backing DecryptingFile
	// discards its reader on every Seek). Playlists cluster contiguously in
	// BDMV/PLAYLIST/, so coalescing their reads lets the reader prefetch
	// across the whole directory at once instead of re-fetching overlapping
	// segments once per file. See readPlaylistsCoalesced.
	playlistData := readPlaylistsCoalesced(ctx, rs, playlistEntries)

	var best *MainFeaturePlaylist
	parseBytesLeft := maxPlaylistCopyBytes
	for idx, pe := range playlistEntries {
		if ctx.Err() != nil {
			return nil
		}
		data := playlistData[pe.path]
		// Borrowed slices can overlap. Charge each parse independently,
		// including malformed playlists.
		if len(data) > parseBytesLeft {
			break
		}
		parseBytesLeft -= len(data)
		// Report progress per playlist examined — the granular signal that
		// keeps the queue item's bar moving during BD analysis. Network I/O
		// is now front-loaded into readPlaylistsCoalesced, so this loop only
		// parses already-buffered bytes. nil-safe.
		if progress != nil {
			progress(idx+1, len(playlistEntries))
		}
		if ctx.Err() != nil {
			return nil
		}
		if len(data) == 0 {
			continue
		}
		pl, err := ParseMPLS(data)
		if err != nil {
			continue
		}

		if ig != nil && pl.InteractiveGraphics {
			*ig = true
		}

		// Resolve every PlayItem against one source family. Do not mix M2TS
		// and SSIF within one virtual file: Plex accepts the resulting stream
		// list but can fail once byte ranges and timestamps cross families.
		resolved, ok := resolvePlaylistStreams(ctx, pl, m2tsByClip, "m2ts")
		if !ok && ctx.Err() == nil {
			resolved, ok = resolvePlaylistStreams(ctx, pl, ssifByClip, "ssif")
		}
		if !ok {
			continue
		}

		cand := &MainFeaturePlaylist{
			PlaylistName:    pe.path,
			SourceKind:      resolved.sourceKind,
			DurationTicks:   pl.DurationTicks(),
			Streams:         resolved.streams,
			UniqueClipBytes: resolved.uniqueClipBytes,
			UniqueClipCount: resolved.uniqueClipCount,
			ClipInTimes:     resolved.inTimes,
			ClipDurations:   resolved.durations,
		}
		slog.DebugContext(ctx, "Blu-ray playlist candidate",
			"playlist", pe.path,
			"source_kind", cand.SourceKind,
			"play_items", len(pl.PlayItems),
			"resolved_streams", len(cand.Streams),
			"unique_clips", cand.UniqueClipCount,
			"unique_clip_bytes", cand.UniqueClipBytes,
			"duration_seconds", cand.DurationTicks/45000,
		)
		if best == nil || isBetterPlaylist(cand, best) {
			best = cand
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if best != nil {
		slog.InfoContext(ctx, "Blu-ray main feature playlist resolved",
			"playlist", best.PlaylistName,
			"source_kind", best.SourceKind,
			"clips", len(best.Streams),
			"unique_clips", best.UniqueClipCount,
			"unique_clip_bytes", best.UniqueClipBytes,
			"duration_seconds", best.DurationTicks/45000,
		)
	}
	return best
}

type resolvedPlaylistStreams struct {
	sourceKind      string
	streams         []isoFileEntry
	inTimes         []int64
	durations       []int64
	uniqueClipBytes uint64
	uniqueClipCount int
}

// resolvePlaylistStreams resolves a playlist only if every PlayItem exists in
// one source family. It preserves playlist order, including legitimate repeats,
// while deduping only the scoring metrics.
func resolvePlaylistStreams(ctx context.Context, pl *MPLSPlayList, byClip map[string]isoFileEntry, sourceKind string) (resolvedPlaylistStreams, bool) {
	if len(pl.PlayItems) == 0 || len(byClip) == 0 {
		return resolvedPlaylistStreams{}, false
	}
	out := resolvedPlaylistStreams{sourceKind: sourceKind}
	seenClips := make(map[string]struct{})
	extentsLeft := MaxPlaybackExtents
	for _, it := range pl.PlayItems {
		if ctx.Err() != nil {
			return resolvedPlaylistStreams{}, false
		}
		name := strings.ToUpper(it.ClipName)
		entry, ok := byClip[name]
		if !ok || len(entry.extents) > extentsLeft {
			return resolvedPlaylistStreams{}, false
		}
		extentsLeft -= len(entry.extents)
		out.streams = append(out.streams, entry)
		var dur int64
		if it.OutTime > it.InTime {
			dur = int64(it.OutTime - it.InTime)
		}
		out.inTimes = append(out.inTimes, int64(it.InTime))
		out.durations = append(out.durations, dur)
		if _, dup := seenClips[name]; !dup {
			seenClips[name] = struct{}{}
			out.uniqueClipBytes += entry.size
		}
	}
	out.uniqueClipCount = len(seenClips)
	return out, true
}

// isBetterPlaylist returns true when cand should replace best. Score by
// total bytes of unique clips referenced — a real main feature pulls in
// ~30 distinct chapter clips totalling tens of GB, while a Blu-ray menu
// navigation playlist references one small clip repeatedly and therefore
// always loses on this metric regardless of how many PlayItems it
// inflates the raw duration with. Final tie: earlier filename wins,
// relying on playlistEntries being lex-sorted before iteration so we
// only swap when strictly better.
func isBetterPlaylist(cand, best *MainFeaturePlaylist) bool {
	if cand.UniqueClipBytes != best.UniqueClipBytes {
		return cand.UniqueClipBytes > best.UniqueClipBytes
	}
	return cand.UniqueClipCount > best.UniqueClipCount
}

const (
	// playlistRunGapThreshold bounds how far apart two playlist extents may
	// sit on disc before readPlaylistsCoalesced splits them into separate
	// sequential reads. Bridging a small gap reads a few extra contiguous
	// bytes (prefetched in the background) but avoids the reader teardown +
	// fresh NNTP fetch a separate run costs (1-5s on Usenet). 4 MiB ≈ 6 NNTP
	// segments — comfortably larger than typical inter-file padding, so a
	// real PLAYLIST directory collapses to a single run.
	playlistRunGapThreshold = 4 << 20

	// playlistRunSizeCeiling caps a single coalesced read so a malformed
	// on-disc extent table cannot make us allocate gigabytes. A contiguous
	// run that would exceed this is split. No real PLAYLIST directory (a few
	// MB of tiny files) approaches it.
	playlistRunSizeCeiling = 64 << 20

	// maxPlaylistBytes and maxPlaylists bound the playlists read: real ones
	// are a few KiB, and even obfuscated discs carry a couple of thousand.
	maxPlaylistBytes     = 1 << 20
	maxPlaylists         = 4096
	maxPlaylistReadBytes = 128 << 20 // all runs together
	maxPlaylistCopyBytes = 64 << 20  // multi-extent reconstructions
)

// byteRun is one contiguous span of disc bytes read in a single pass. buf holds
// the span's bytes after a successful read.
type byteRun struct {
	start int64 // inclusive byte offset
	end   int64 // exclusive byte offset
	buf   []byte
}

// findRun returns the first readable run fully containing [off, end), or nil.
// Runs are ordered by start and have strictly increasing ends. The first run
// reaching end is the only candidate needed: any later run starts at least
// as far into the image.
func findRun(runs []byteRun, off, end int64) *byteRun {
	i := sort.Search(len(runs), func(i int) bool { return runs[i].end >= end })
	if i < len(runs) && runs[i].start <= off {
		return &runs[i]
	}
	return nil
}

// readPlaylistsCoalesced reads every entry's bytes using as few sequential
// streaming reads as possible, returning a map keyed by entry.path. Entries
// that cannot be fully read (seek/read error in their run, or zero usable
// bytes) are simply absent — the caller skips them, mirroring the per-file
// error handling readISOFile drove previously.
//
// Reconstruction is byte-identical to readISOFile: each entry's extents are
// concatenated in disc order, taking each extent's bytes from the run buffer
// that covers it.
func readPlaylistsCoalesced(ctx context.Context, rs io.ReadSeeker, entries []isoFileEntry) map[string][]byte {
	// Flatten all non-empty extents and sort by disc offset so we can group
	// neighbours into runs.
	type flatExtent struct {
		offset int64
		length int64
	}
	var exts []flatExtent
	for _, e := range entries {
		for _, x := range e.extents {
			if ctx.Err() != nil {
				return nil
			}
			if x.length == 0 || x.length > maxPlaylistBytes {
				continue // an oversized extent leaves its entry unread
			}
			exts = append(exts, flatExtent{
				offset: int64(x.lba) * iso9660SectorSize,
				length: int64(x.length),
			})
		}
	}
	if len(exts) == 0 {
		return map[string][]byte{}
	}
	sort.Slice(exts, func(i, j int) bool { return exts[i].offset < exts[j].offset })

	// Group extents into runs, starting a new run when the gap to the next
	// extent exceeds the threshold or the run would grow past the ceiling.
	// runEnd tracks the max end so overlapping/duplicate extents merge.
	var runs []byteRun
	cur := byteRun{start: exts[0].offset, end: exts[0].offset + exts[0].length}
	for _, x := range exts[1:] {
		if ctx.Err() != nil {
			return nil
		}
		xEnd := x.offset + x.length
		if x.offset-cur.end > playlistRunGapThreshold || xEnd-cur.start > playlistRunSizeCeiling {
			runs = append(runs, cur)
			cur = byteRun{start: x.offset, end: xEnd}
			continue
		}
		if xEnd > cur.end {
			cur.end = xEnd
		}
	}
	runs = append(runs, cur)

	// One Seek + one ReadFull per run within the budget. Compact successful
	// runs in place. A run ending inside an earlier readable run is fully
	// covered by it, so keeping only increasing ends enables binary search
	// even when a split at the size ceiling creates overlapping runs.
	readable := runs[:0]
	var total int64
	for i := range runs {
		if ctx.Err() != nil {
			return nil
		}
		r := runs[i]
		if total += r.end - r.start; total > maxPlaylistReadBytes {
			break
		}
		if _, err := rs.Seek(r.start, io.SeekStart); err != nil {
			continue
		}
		if ctx.Err() != nil {
			return nil
		}
		buf := make([]byte, r.end-r.start)
		if _, err := io.ReadFull(rs, buf); err != nil {
			continue
		}
		if len(readable) == 0 || readable[len(readable)-1].end < r.end {
			r.buf = buf
			readable = append(readable, r)
		}
	}

	return reconstructPlaylists(ctx, readable, entries, maxPlaylistCopyBytes)
}

// reconstructPlaylists borrows immutable single-extent slices. Fragmented
// playlists need their own contiguous copies, charged before allocation.
func reconstructPlaylists(ctx context.Context, runs []byteRun, entries []isoFileEntry, copyBytesLeft uint64) map[string][]byte {
	out := make(map[string][]byte, len(entries))
	for _, e := range entries {
		if ctx.Err() != nil {
			return nil
		}
		if e.size == 0 || e.size > maxPlaylistBytes || len(e.extents) == 0 {
			continue
		}
		var data []byte
		if len(e.extents) > 1 {
			if e.size > copyBytesLeft {
				continue
			}
			copyBytesLeft -= e.size
			data = make([]byte, 0, e.size)
		}
		ok := true
		for _, x := range e.extents {
			if ctx.Err() != nil {
				return nil
			}
			if x.length == 0 {
				continue
			}
			if x.length > e.size-uint64(len(data)) {
				ok = false
				break
			}
			off := int64(x.lba) * iso9660SectorSize
			length := int64(x.length)
			r := findRun(runs, off, off+length)
			if r == nil {
				ok = false
				break
			}
			lo := off - r.start
			hi := lo + length
			if data == nil {
				data = r.buf[lo:hi:hi]
			} else {
				data = append(data, r.buf[lo:hi]...)
			}
		}
		if ok && uint64(len(data)) == e.size {
			out[e.path] = data
		}
	}
	return out
}

// readISOFile reads the full contents of one isoFileEntry from rs,
// concatenating bytes across every on-disc extent. MPLS files are tiny
// (~KBs) and almost always single-extent, but multi-extent MPLS is
// legal so we iterate.
func readISOFile(rs io.ReadSeeker, e isoFileEntry) ([]byte, error) {
	out := make([]byte, 0, e.size)
	for _, ext := range e.extents {
		if _, err := rs.Seek(int64(ext.lba)*iso9660SectorSize, io.SeekStart); err != nil {
			return nil, err
		}
		chunk := make([]byte, ext.length)
		if _, err := io.ReadFull(rs, chunk); err != nil {
			return nil, err
		}
		out = append(out, chunk...)
	}
	return out, nil
}
