package debrid

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

const maxStoredPayloadBytes = 32 << 10

type answerFileWrite struct {
	account, expected, files string
	key                      answerKey
}

func (w *verdictWriter) enqueueAnswerFiles(s *Service, fill answerFileWrite) {
	w.mu.Lock()
	defer w.mu.Unlock()
	db := s.db
	if w.closed || db == nil {
		return
	}
	if len(w.files) >= 32 {
		copy(w.files, w.files[1:])
		w.files = w.files[:len(w.files)-1]
		s.log.Warn("debrid pack file queue full; replaced an older write")
	}
	w.files = append(w.files, fill)
	w.startLocked(s, db)
}

func (s *Service) flushAnswerFiles(db *sql.DB, fills []answerFileWrite) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.writeAnswerFiles(ctx, db, fills); err != nil {
		s.log.Warn("debrid pack file write unfinished", "err", err)
	}
}

func (s *Service) writeAnswerFiles(ctx context.Context, db *sql.DB, fills []answerFileWrite) error {
	if len(fills) == 0 {
		return nil
	}
	done, err := store.BackgroundWrite(ctx, db)
	if err != nil {
		return err
	}
	defer done()
	for _, fill := range fills {
		if _, err := db.ExecContext(ctx, `UPDATE debrid_answers SET files=?
			WHERE account=? AND info_hash=? AND file_key=? AND files=?`,
			fill.files, fill.account, fill.key.hash, fill.key.file, fill.expected); err != nil {
			return err
		}
	}
	return nil
}

type payloadWrite struct {
	db                  *sql.DB
	raw                 string
	at                  int64
	provider, torrentID string // a canceled trial only invalidates its own payload
}

func (p payloadWrite) removes(stored Payload) bool {
	return p.raw == "" && stored.Provider == p.provider && stored.TorrentID == p.torrentID
}

func (w *verdictWriter) payload(key string) (payloadWrite, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if p := w.payloads[key]; p != nil {
		return *p, true
	}
	return payloadWrite{}, false
}

func (w *verdictWriter) enqueuePayload(s *Service, key string, p payloadWrite) {
	w.mu.Lock()
	defer w.mu.Unlock()
	db := s.db
	if key == "" || w.closed || db == nil {
		return
	}
	if p.raw == "" {
		if prev := w.payloads[key]; prev != nil && prev.raw != "" {
			if stored, err := DecodePayload([]byte(prev.raw)); err == nil && !p.removes(stored) {
				return
			}
		}
	}
	if w.payloads == nil {
		w.payloads = make(map[string]*payloadWrite)
	}
	if len(w.payloads) >= 64 && w.payloads[key] == nil {
		var oldest string
		for key, pending := range w.payloads {
			if oldest == "" || pending.at < w.payloads[oldest].at {
				oldest = key
			}
		}
		delete(w.payloads, oldest)
		s.log.Warn("debrid payload queue full; replaced an older write")
	}
	p.db = db
	w.payloads[key] = &p
	w.startLocked(s, db)
}

func (w *verdictWriter) flushPayloads(ctx context.Context, db *sql.DB, batch map[string]*payloadWrite) error {
	if len(batch) == 0 {
		return nil
	}
	var values []string
	var args []any
	done, err := store.BackgroundWrite(ctx, db)
	if err != nil {
		return err
	}
	defer done()
	for key, p := range batch {
		if p.raw == "" {
			if err := removeTrialPayload(ctx, db, key, *p); err != nil {
				return err
			}
			continue
		}
		values = append(values, "(?,?,?)")
		args = append(args, key, p.raw, p.at)
	}
	if len(values) == 0 {
		return nil
	}
	_, err = db.ExecContext(ctx, `INSERT INTO debrid_payloads (release_key,payload,updated_at) VALUES `+strings.Join(values, ",")+`
ON CONFLICT (release_key) DO UPDATE SET payload=excluded.payload, updated_at=excluded.updated_at
WHERE debrid_payloads.updated_at <= excluded.updated_at`, args...)
	return err
}

func removeTrialPayload(ctx context.Context, db *sql.DB, key string, trial payloadWrite) error {
	var raw string
	err := db.QueryRowContext(ctx, "SELECT payload FROM debrid_payloads WHERE release_key = ?", key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if p, err := DecodePayload([]byte(raw)); err == nil && trial.removes(p) {
		_, err := db.ExecContext(ctx, "DELETE FROM debrid_payloads WHERE release_key = ? AND payload = ?", key, raw)
		return err
	}
	return nil
}
