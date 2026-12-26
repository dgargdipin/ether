package localmedia

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
	"github.com/braedonsaunders/ether/internal/store"
)

// This file is the Service side of the scanner's State contract
// (internal/localmedia/scan.State, wave 1 A). The shapes match the
// scanner's field for field; wave 2 adapts between the two packages'
// types. Everything here is per-directory; nothing loads a whole tree.

// RootRecord is what the scanner remembers about a root.
type RootRecord struct {
	Device             string
	Network            bool
	FileCount          int64
	DirTimesUnreliable bool
}

func parseRootID(s string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || id <= 0 {
		return 0, ErrInvalid
	}
	return id, nil
}

// ScanStateDir returns the recorded fingerprint for one directory rel path
// ("" is the root itself).
func (s *Service) ScanStateDir(ctx context.Context, rootID int64, rel string) (DirFingerprint, bool, error) {
	normRel, err := normalizeDirPrefix(rel)
	if err != nil {
		return DirFingerprint{}, false, err
	}
	var mt, count int64
	var namesHash, diskRel string
	err = s.db.QueryRowContext(ctx, `SELECT mtime, entry_count, names_hash, disk_relpath FROM local_dirs WHERE root_id=? AND relpath=?`,
		rootID, normRel).Scan(&mt, &count, &namesHash, &diskRel)
	if errors.Is(err, sql.ErrNoRows) {
		return DirFingerprint{}, false, nil
	}
	if err != nil {
		return DirFingerprint{}, false, err
	}
	return DirFingerprint{RelPath: normRel, ModTime: nanoOrZero(mt), EntryCount: count, NamesHash: namesHash, DiskRelPath: diskRel}, true, nil
}

// ScanStateFiles returns the entries recorded directly inside dirRel,
// EXCLUDING struck rows (missing_since set): a struck file is out of the
// scanner's state, so if it reappears it comes back as Added and the
// strike clears in ApplyChanges.
func (s *Service) ScanStateFiles(ctx context.Context, rootID int64, dirRel string) ([]Entry, error) {
	files, err := s.ListFilesInDir(ctx, rootID, dirRel)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(files))
	for _, f := range files {
		if !f.MissingSince.IsZero() {
			continue
		}
		out = append(out, Entry{
			RootID: strconv.FormatInt(rootID, 10), RelPath: f.RelPath,
			DiskRelPath: f.DiskRelPath, Size: f.Size, ModTime: f.ModTime,
			Key: f.Key, Kind: f.Kind, Unreadable: f.Unreadable, contentSample: f.contentSample, indexed: f.indexed,
		})
	}
	return out, nil
}

// RecordedFilePaths returns known video and link paths for Arr mount alias
// reconciliation without traversing the root.
func (s *Service) RecordedFilePaths(ctx context.Context, rootID int64) ([]Entry, error) {
	paths := []Entry{}
	err := s.VisitRecordedFilePaths(ctx, rootID, func(entry Entry) error {
		paths = append(paths, entry)
		return nil
	})
	return paths, err
}

// VisitRecordedFilePaths streams known link candidates without retaining a
// root-wide path list. The callback must not query this service's database.
func (s *Service) VisitRecordedFilePaths(ctx context.Context, rootID int64, visit func(Entry) error) error {
	rows, err := s.db.QueryContext(ctx, `SELECT relpath, disk_relpath FROM local_files
		WHERE root_id=? AND missing_since=0 AND kind IN (?,?,?)`, rootID, KindVideo, KindDisc, KindStrm)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var entry Entry
		if err := rows.Scan(&entry.RelPath, &entry.DiskRelPath); err != nil {
			return err
		}
		if err := visit(entry); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ScanStateDirs returns the rel paths of directories recorded directly
// inside parentRel, using the (root_id, parent) index.
func (s *Service) ScanStateDirs(ctx context.Context, rootID int64, parentRel string) ([]string, error) {
	normParent, err := normalizeDirPrefix(parentRel)
	if err != nil {
		return nil, err
	}
	// Sorted in Go, not SQL, for the same reason as ListFilesInDir:
	// ORDER BY relpath can be satisfied by walking the (root_id,
	// relpath) primary key over every directory in the root.
	rows, err := s.db.QueryContext(ctx, `SELECT relpath FROM local_dirs
		WHERE root_id=? AND parent=? AND relpath<>''`,
		rootID, normParent)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			return nil, err
		}
		out = append(out, rel)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// scanStateChildren uses the same parent index in batches. Its parents come
// from the normalized scan paths or from earlier reads of this index.
func (s *Service) scanStateChildren(ctx context.Context, rootID int64, parents []string, keep func(string) bool) ([]string, error) {
	const batch = 256
	var out []string
	for start := 0; start < len(parents); start += batch {
		group := parents[start:min(start+batch, len(parents))]
		args := make([]any, 1, len(group)+1)
		args[0] = rootID
		for _, parent := range group {
			args = append(args, parent)
		}
		rows, err := s.db.QueryContext(ctx, `SELECT relpath FROM local_dirs
			WHERE root_id=? AND relpath<>'' AND parent IN (`+strings.TrimSuffix(strings.Repeat("?,", len(group)), ",")+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var rel string
			if err := rows.Scan(&rel); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if keep == nil || keep(rel) {
				out = append(out, rel)
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// ScanStateRootRecord returns the recorded root identity, if any.
func (s *Service) ScanStateRootRecord(ctx context.Context, rootID int64) (RootRecord, bool, error) {
	root, err := s.GetRoot(ctx, rootID)
	if errors.Is(err, ErrNotFound) {
		return RootRecord{}, false, nil
	}
	if err != nil {
		return RootRecord{}, false, err
	}
	if root.DeviceID == "" && root.FileCount == 0 {
		return RootRecord{}, false, nil
	}
	return RootRecord{Device: root.DeviceID, Network: root.Network,
		FileCount: root.FileCount, DirTimesUnreliable: root.DirTimesUnreliable}, true, nil
}

// stampRootFileKeyVolume runs with the root binding locked. Only the recorded
// root volume is re-stamped, so keys on nested mounts and linked volumes keep
// their own device numbers. The legacy device supplies the first old volume.
func stampRootFileKeyVolume(ctx context.Context, tx *sql.Tx, rootID int64, st RootStatus, previous int64) error {
	current := int64(st.FileKeyVolume) //nolint:gosec // preserve the uint64 bit pattern
	if !st.Online || current == 0 || current == previous {
		return nil
	}
	if st.SameStorage {
		if previous == 0 {
			if vol, ok := strings.CutPrefix(st.PreviousDevice, "vol:"); ok {
				if n, err := strconv.ParseUint(vol, 10, 64); err == nil {
					previous = int64(n) //nolint:gosec // preserve the uint64 bit pattern
				}
			}
		}
		if previous != 0 && previous != current {
			if _, err := tx.ExecContext(ctx, `UPDATE local_files SET `+keepIdentityVersion+`key_volume=?
				WHERE root_id=? AND key_volume=? AND key_volume<>0 AND key_index<>0`, current, rootID, previous); err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE local_roots SET file_key_volume=? WHERE id=?`, current, rootID)
	return err
}

// Allow time for a disconnected share, a move or an interrupted copy to
// recover before a complete walk can remove any inventory.
const missingGrace = 24 * time.Hour

func (s *Service) hasExpiredMissing(ctx context.Context, rootID int64) (bool, error) {
	var due bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM local_files
		WHERE root_id=? AND missing_since>0 AND missing_since<=?
		AND manual=0 AND match_source NOT IN ('manual','owner') AND relpath NOT LIKE '/parked/%')`,
		rootID, s.now().Add(-missingGrace).Unix()).Scan(&due)
	return due, err
}

// ConfirmMissing is called after the caller completes a successful walk.
func (s *Service) ConfirmMissing(ctx context.Context, rootID int64, dirPrefix string) (int, error) {
	return s.confirmMissing(ctx, rootID, dirPrefix)
}

// An unobserved cluster node has no completed or interrupted scan to inherit.
const scanStatusCols = RootOnlineSQL + `,
	COALESCE(nr.scan_interrupted, r.scan_interrupted),
	COALESCE(nr.last_scan_started, CASE WHEN ?='' THEN r.last_scan_started ELSE 0 END)`

func (s *Service) confirmMissing(ctx context.Context, rootID int64, dirPrefix string) (int, error) {
	prefix, err := normalizeDirPrefix(dirPrefix)
	if err != nil {
		return 0, err
	}
	var online, interrupted int
	var started, libID int64
	err = s.db.QueryRowContext(ctx, `SELECT `+scanStatusCols+`, r.library_id
		FROM local_roots r`+RootNodeJoinSQL+` WHERE r.id=?`, s.nodeID, s.nodeID, rootID).Scan(&online, &interrupted, &started, &libID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if online == 0 || interrupted != 0 || started <= 0 {
		return 0, nil
	}
	libraryID := core.LibraryID(libID)
	cutoff := min(started-1, s.now().Add(-missingGrace).Unix())
	run, _ := ctx.Value(scanEpochKey{}).(*scanRunState)
	q := `SELECT ` + fileCols + ` FROM local_files
		WHERE root_id=? AND missing_since>0 AND missing_since<=? AND manual=0 AND match_source NOT IN ('manual','owner')`
	args := []any{rootID, cutoff}
	if prefix != "" {
		q += ` AND (dir=? OR dir LIKE ? ESCAPE '\')`
		args = append(args, prefix, escapeLike(prefix)+"/%")
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	var struck []File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			_ = rows.Close()
			return 0, err
		}
		struck = append(struck, f)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()
	if len(struck) == 0 {
		return 0, nil
	}
	if run != nil {
		// A struck row can be outside normal walk coverage (an ignored path,
		// a dangling link or a returning file waiting to settle). Require
		// absence at its original on-disk path as well.
		var absent []File
		for _, f := range struck {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			diskRel, err := resolveDiskRelPath(f.RelPath, f.DiskRelPath)
			if err != nil {
				return 0, err
			}
			gone, err := scan.ConfirmPathAbsent(run.binding.Path, diskRel, f.Key.Volume)
			if err != nil {
				return 0, nil
			}
			if gone {
				absent = append(absent, f)
			}
		}
		struck = absent
	}
	removed := 0
	aborted := false
	err = s.inBatches(ctx, len(struck), func(ctx context.Context, lo, hi int) error {
		if aborted {
			return nil
		}
		if run != nil {
			st, online := scan.ProbeRoot(scan.Root{ID: strconv.FormatInt(rootID, 10), Path: run.binding.Path},
				scan.RootRecord{Device: run.verifiedDevice, Network: run.verifiedNetwork, FileCount: run.binding.FileCount})
			if !online || st.Device != run.verifiedDevice {
				aborted = true
				return nil
			}
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := s.fenceScan(ctx, tx, rootID); err != nil {
			return err
		}
		var txOnline, txInterrupted int
		var txStarted int64
		if err := tx.QueryRowContext(ctx, `SELECT `+scanStatusCols+`
			FROM local_roots r`+RootNodeJoinSQL+` WHERE r.id=?`, s.nodeID, s.nodeID, rootID).Scan(&txOnline, &txInterrupted, &txStarted); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				aborted = true
				return nil
			}
			return err
		}
		if txOnline == 0 || txInterrupted != 0 || txStarted != started {
			aborted = true
			return nil
		}
		batchRemoved := 0
		var personal personalSearchBatch
		if store.DialectOf(s.db) == store.Postgres {
			ctx, personal, err = startPersonalPostgresBatch(ctx, tx)
			if err != nil {
				return err
			}
		}
		for _, f := range struck[lo:hi] {
			// Re-check inside the transaction: a file that reappeared
			// since the read has missing_since=0 again.
			current, found, err := s.getFileByIDTx(ctx, tx, f.ID)
			if err != nil {
				return err
			}
			if !found || current.Manual || current.RelPath != f.RelPath || current.DiskRelPath != f.DiskRelPath ||
				current.MissingSince.IsZero() || current.MissingSince.Unix() > cutoff {
				continue
			}
			if err := s.deleteFileTx(ctx, tx, current, libraryID); err != nil {
				return err
			}
			batchRemoved++
		}
		if personal != nil {
			if err := personal.finishPostgres(ctx, tx); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		removed += batchRemoved
		return nil
	})
	if err != nil {
		if removed > 0 {
			s.notifyMembershipChanged(libraryID)
		}
		return removed, err
	}
	if removed == 0 {
		return 0, nil
	}
	s.notifyMembershipChanged(libraryID)
	return removed, s.refreshCounts(ctx, rootID)
}
