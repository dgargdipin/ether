package localmedia

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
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
	err = s.db.QueryRowContext(ctx, `SELECT mtime, entry_count FROM local_dirs WHERE root_id=? AND relpath=?`,
		rootID, normRel).Scan(&mt, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return DirFingerprint{}, false, nil
	}
	if err != nil {
		return DirFingerprint{}, false, err
	}
	return DirFingerprint{RelPath: normRel, ModTime: nanoOrZero(mt), EntryCount: count}, true, nil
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
			Key: f.Key, Kind: f.Kind, Unreadable: f.Unreadable,
		})
	}
	return out, nil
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
			if _, err := tx.ExecContext(ctx, `UPDATE local_files SET key_volume=?
				WHERE root_id=? AND key_volume=? AND key_volume<>0 AND key_index<>0`, current, rootID, previous); err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE local_roots SET file_key_volume=? WHERE id=?`, current, rootID)
	return err
}

// ConfirmMissing removes struck rows whose strike predates the current
// scan (missing_since < last_scan_started) and that have not reappeared —
// the second half of the two-strike rule. dirPrefix limits confirmation
// to one directory subtree (a targeted rescan); "" means the whole root.
// It does nothing while the root is offline or when the last scan was
// interrupted by an offline transition. MarkScanFinished calls it for the
// whole root; wave 2 calls it with a prefix after a targeted rescan of one
// directory.
func (s *Service) ConfirmMissing(ctx context.Context, rootID int64, dirPrefix string) (int, error) {
	return s.confirmMissing(ctx, rootID, dirPrefix, nil)
}

// An unobserved cluster node has no completed or interrupted scan to inherit.
const scanStatusCols = RootOnlineSQL + `,
	COALESCE(nr.scan_interrupted, r.scan_interrupted),
	COALESCE(nr.last_scan_started, CASE WHEN ?='' THEN r.last_scan_started ELSE 0 END)`

func (s *Service) confirmMissing(ctx context.Context, rootID int64, dirPrefix string, pending map[string]bool) (int, error) {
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
	q := `SELECT ` + fileCols + ` FROM local_files
		WHERE root_id=? AND missing_since>0 AND missing_since<?`
	args := []any{rootID, started}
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
		if !pending[f.RelPath] {
			struck = append(struck, f)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()
	if len(struck) == 0 {
		return 0, nil
	}
	removed := 0
	aborted := false
	err = s.inBatches(ctx, len(struck), func(ctx context.Context, lo, hi int) error {
		if aborted {
			return nil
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
			var missing int64
			if err := tx.QueryRowContext(ctx, `SELECT missing_since FROM local_files WHERE id=?`, f.ID).Scan(&missing); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return err
			}
			if missing <= 0 || missing >= started {
				continue
			}
			if err := s.deleteFileTx(ctx, tx, f, libraryID); err != nil {
				return err
			}
			removed++
		}
		if personal != nil {
			if err := personal.finishPostgres(ctx, tx); err != nil {
				return err
			}
		}
		return tx.Commit()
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
