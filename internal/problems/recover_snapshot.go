package problems

import (
	"context"
	"strings"
)

// recoverySnapshotTypes are the kinds whose recovery signal arrives on every
// start or every disk sample, for a node-local subject only this node opens.
// Their open rows are read once per process; a recovery for a subject with no
// open row then costs no statement.
var recoverySnapshotTypes = []string{
	TypeOptionalStartup, TypeCacheFolder, TypeDBSharedFolder,
	TypeDiskLow, TypeHealth, TypeHeartbeat,
}

func snapshotRecovery(typ string) bool {
	for _, t := range recoverySnapshotTypes {
		if t == typ {
			return true
		}
	}
	return false
}

// recoveryOpen reports whether k may have a row to resolve. The caller holds
// recordMu. The first call reads every open row of the snapshot kinds in one
// statement; the count is bounded by the server's features and volumes.
func (s *Service) recoveryOpen(ctx context.Context, typ, k string) bool {
	if !snapshotRecovery(typ) {
		return true
	}
	if s.recoverable == nil {
		open, err := s.loadRecoverable(ctx)
		if err != nil {
			return true
		}
		s.recoverable = open
	}
	return s.recoverable[k]
}

func (s *Service) loadRecoverable(ctx context.Context) (map[string]bool, error) {
	args := make([]any, 0, len(recoverySnapshotTypes)+1)
	for _, t := range recoverySnapshotTypes {
		args = append(args, t)
	}
	args = append(args, StatusOpen)
	rows, err := s.db.QueryContext(ctx, `SELECT type, subject_id FROM problems WHERE type IN (?`+
		strings.Repeat(",?", len(recoverySnapshotTypes)-1)+`) AND status=?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	open := map[string]bool{}
	for rows.Next() {
		var typ, subject string
		if err := rows.Scan(&typ, &subject); err != nil {
			return nil, err
		}
		open[key(typ, subject)] = true
	}
	return open, rows.Err()
}

// noteRecoverable records that r's subject may now have an open row. The
// caller holds recordMu.
func (s *Service) noteRecoverable(r *record) {
	if r == nil || s.recoverable == nil || !snapshotRecovery(r.Type) {
		return
	}
	k := key(r.Type, r.Subject.ID)
	if r.Status == StatusOpen {
		s.recoverable[k] = true
	} else {
		delete(s.recoverable, k)
	}
}
