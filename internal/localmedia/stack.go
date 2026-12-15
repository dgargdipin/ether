package localmedia

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
)

type stackMember struct {
	id       int64
	relPath  string
	diskPath string
	kind     Kind
	version  scan.FileVersion
	end      int64
	probe    string
}

type stackManifest struct {
	members []stackMember
	size    int64
}

// stackManifest resolves the stored membership in one indexed read. A missing
// or incompatible member invalidates the whole stack. An empty manifest denotes
// an ordinary file.
func (s *Service) stackManifest(ctx context.Context, fileID int64) (stackManifest, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.ord, p.relpath, owner.relpath,
		f.id, f.disk_relpath, f.kind, f.size, f.mtime, f.key_volume, f.key_index, COALESCE(f.probe,'')
		FROM local_file_parts p JOIN local_files owner ON owner.id=p.file_id
        JOIN local_roots r ON r.id=owner.root_id`+RootNodeJoinSQL+`
		LEFT JOIN local_files f ON f.root_id=owner.root_id AND f.relpath=p.relpath
			AND `+RootOnlineSQL+`<>0 AND f.missing_since=0 AND f.unreadable=0
		WHERE p.file_id=? ORDER BY p.ord`, s.nodeID, fileID)
	if err != nil {
		return stackManifest{}, err
	}
	defer rows.Close()
	var manifest stackManifest
	for rows.Next() {
		var m stackMember
		var ord int
		var owner string
		var id, kind, size, mtime, volume, index sql.NullInt64
		var diskPath sql.NullString
		if err := rows.Scan(&ord, &m.relPath, &owner, &id, &diskPath, &kind, &size, &mtime, &volume, &index, &m.probe); err != nil {
			return stackManifest{}, err
		}
		key, number, ok := identify.StackPart(m.relPath)
		ownerKey, _, _ := identify.StackPart(owner)
		if !id.Valid || Kind(kind.Int64) != KindVideo || size.Int64 <= 0 || size.Int64 > math.MaxInt64-manifest.size ||
			!ok || key != ownerKey || ord != len(manifest.members) || number != ord+1 || (ord == 0 && id.Int64 != fileID) {
			return stackManifest{}, core.ErrNotAvailable
		}
		m.id, m.kind = id.Int64, Kind(kind.Int64)
		m.diskPath = diskPath.String
		if m.diskPath == "" {
			m.diskPath = m.relPath
		}
		m.diskPath, err = validateDiskRelPath(m.diskPath)
		if err != nil {
			return stackManifest{}, core.ErrNotAvailable
		}
		m.version = scan.FileVersion{
			Size: size.Int64, ModTime: nanoOrZero(mtime.Int64),
			Key: scan.FileKey{Volume: uint64(volume.Int64), Index: uint64(index.Int64)},
		}
		manifest.size += m.version.Size
		m.end = manifest.size
		manifest.members = append(manifest.members, m)
	}
	return manifest, rows.Err()
}

// releaseGUID binds a selected stack to the ordered file versions it offered.
func (m stackManifest) releaseGUID(f File) string {
	guid := f.ReleaseGUID()
	if len(m.members) == 0 {
		return guid
	}
	h := sha256.New()
	for _, member := range m.members {
		fmt.Fprintf(h, "%d/%d/%d/%d/%d/", member.id, member.version.Size,
			timeNano(member.version.ModTime), member.version.Key.Volume, member.version.Key.Index)
	}
	return fmt.Sprintf("%s:%x", guid, h.Sum(nil))
}

func (m stackManifest) mediaInfo() (core.MediaInfo, bool) {
	primary, ok := ParseProbe(m.members[0].probe)
	info := primary.ClientMediaInfo(m.size)
	info.Size, info.FileSize = m.size, m.size
	info.Duration, info.DurationEstimated = 0, false
	info.Chapters, info.ChaptersProbed = nil, false
	info.Keyframes, info.KeyframesSource, info.CopyTimeline = nil, "", nil
	var duration time.Duration
	var chapters []core.Chapter
	chaptersProbed := true
	for i, member := range m.members {
		p, known := primary, ok
		if i > 0 {
			p, known = ParseProbe(member.probe)
		}
		d := p.Info.Duration
		if !known || p.Info.DurationEstimated || d <= 0 || d > time.Duration(math.MaxInt64)-duration {
			return info, ok
		}
		chaptersProbed = chaptersProbed && p.Info.ChaptersProbed
		for _, ch := range p.Info.Chapters {
			ch.ID = int64(len(chapters))
			ch.Start = duration + min(ch.Start, d)
			ch.End = duration + min(ch.End, d)
			chapters = append(chapters, ch)
		}
		duration += d
	}
	info.Duration, info.Chapters, info.ChaptersProbed = duration, chapters, chaptersProbed
	return info, ok
}

// Retain absent numbered slots from a previously known stack. Otherwise
// removal of the last member would turn the first part into a single file.
func retainedStackParts(ctx context.Context, tx *sql.Tx, f File, parts []string) ([]string, error) {
	key, number, ok := identify.StackPart(f.RelPath)
	if !ok || number != 1 {
		return parts, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT p.relpath FROM local_file_parts p
		JOIN local_files owner ON owner.id=p.file_id
		LEFT JOIN local_files member ON member.root_id=owner.root_id AND member.relpath=p.relpath
		WHERE p.file_id=? AND p.ord>0 AND (member.id IS NULL OR member.missing_since<>0 OR member.unreadable<>0)`, f.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var missing []string
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			return nil, err
		}
		if memberKey, _, ok := identify.StackPart(rel); ok && memberKey == key {
			missing = append(missing, rel)
		}
	}
	if err := rows.Err(); err != nil || len(missing) == 0 {
		return parts, err
	}
	if len(parts) == 0 {
		parts = []string{f.RelPath}
	}
	numbers := make(map[int]bool, len(parts))
	for _, rel := range parts {
		_, n, _ := identify.StackPart(rel)
		numbers[n] = true
	}
	parts = slices.Clone(parts)
	for _, rel := range missing {
		_, n, _ := identify.StackPart(rel)
		if !numbers[n] {
			parts = append(parts, rel)
		}
	}
	slices.SortFunc(parts, func(a, b string) int {
		_, an, _ := identify.StackPart(a)
		_, bn, _ := identify.StackPart(b)
		return an - bn
	})
	return parts, nil
}

// selectSplitStackDirs repairs groups indexed separately by older versions.
func (s *Service) selectSplitStackDirs(ctx context.Context, rootID int64, selected map[string]bool) error {
	rows, err := s.db.QueryContext(ctx, `SELECT dir, relpath FROM local_files f
		WHERE root_id=? AND kind IN (?,?) AND missing_since=0 AND unreadable=0 AND manual=0
		AND match_state IN ('matched','personal')
		AND (lower(relpath) LIKE '%cd%.%' OR lower(relpath) LIKE '%disc%.%' OR lower(relpath) LIKE '%disk%.%'
			OR lower(relpath) LIKE '%dvd%.%' OR lower(relpath) LIKE '%pt%.%' OR lower(relpath) LIKE '%part%.%')
		AND NOT EXISTS (SELECT 1 FROM local_file_parts p WHERE p.file_id=f.id AND p.ord>0)
		ORDER BY dir, relpath`, rootID, int(KindVideo), int(KindStrm))
	if err != nil {
		return err
	}
	defer rows.Close()
	type observed struct {
		first, later bool
	}
	groups := map[string]observed{}
	var previousDir string
	for rows.Next() {
		var dir, rel string
		if err := rows.Scan(&dir, &rel); err != nil {
			return err
		}
		if dir != previousDir {
			clear(groups)
			previousDir = dir
		}
		if selected[dir] {
			continue
		}
		key, n, ok := identify.StackPart(rel)
		if !ok {
			continue
		}
		group := groups[key]
		group.first = group.first || n == 1
		group.later = group.later || n > 1
		groups[key] = group
		if group.first && group.later {
			selected[dir] = true
		}
	}
	return rows.Err()
}
