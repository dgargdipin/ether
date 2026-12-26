package problems

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	clientCaptureRetention = 14 * 24 * time.Hour
	maxClientCaptures      = 50
	reportAlphabet         = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
)

func init() {
	store.Register("problems", 8, `
CREATE TABLE support_client_admission (id INTEGER PRIMARY KEY);
INSERT INTO support_client_admission (id) VALUES (1);
CREATE TABLE support_client_rate (device TEXT PRIMARY KEY, received BIGINT NOT NULL);
CREATE INDEX support_client_rate_received ON support_client_rate(received);
CREATE TABLE support_client_captures (
	id TEXT PRIMARY KEY,
	problem_id TEXT NOT NULL UNIQUE REFERENCES problems(id) ON DELETE CASCADE,
	report_id TEXT NOT NULL UNIQUE,
	received BIGINT NOT NULL,
	view_json TEXT NOT NULL,
	archive BLOB NOT NULL
);
CREATE INDEX support_client_captures_received ON support_client_captures(received, id);
`)
}

type clientRecording struct {
	device  string
	view    diagnostics.CaptureView
	archive []byte
}

func (s *Service) RecordClient(ctx context.Context, device string, rec Recorded, view diagnostics.CaptureView, archive []byte) (diagnostics.ClientReceipt, error) {
	info := *view.Client
	view.Client = &info
	client := &clientRecording{device: device, view: view, archive: archive}
	_, err := s.recordCapture(ctx, rec, client)
	for attempt := 0; attempt < 3 && uniqueViolation(err) && ctx.Err() == nil; attempt++ {
		_, err = s.recordCapture(ctx, rec, client)
	}
	if err != nil {
		return diagnostics.ClientReceipt{}, err
	}
	return diagnostics.ClientReceipt{ReportID: info.ReportID, ReceivedAt: view.StartedAt}, nil
}

func deviceRateKey(device string) string {
	sum := sha256.Sum256([]byte(device))
	return hex.EncodeToString(sum[:])
}

func (s *Service) CheckClientRate(ctx context.Context, device string, now time.Time) error {
	return checkClientRate(ctx, s.db, deviceRateKey(device), now)
}

func checkClientRate(ctx context.Context, db execQuerier, key string, now time.Time) error {
	var previous int64
	err := db.QueryRowContext(ctx, `SELECT received FROM support_client_rate WHERE device=?`, key).Scan(&previous)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	if wait := time.UnixMilli(previous).Add(diagnostics.ClientMinInterval).Sub(now); wait > 0 {
		return diagnostics.ClientRateLimit{RetryAfter: wait}
	}
	return nil
}

func lockClientAdmission(ctx context.Context, tx *sql.Tx) error {
	// Take the writer lock before checking rate and capacity in SQLite.
	// The same row serializes submissions across nodes in PostgreSQL.
	_, err := tx.ExecContext(ctx, `UPDATE support_client_admission SET id=id WHERE id=1`)
	return err
}

func (c *clientRecording) admit(ctx context.Context, tx *sql.Tx) error {
	if err := lockClientAdmission(ctx, tx); err != nil {
		return err
	}
	key := deviceRateKey(c.device)
	now := c.view.StartedAt
	if err := checkClientRate(ctx, tx, key, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO support_client_rate(device,received) VALUES(?,?)
		ON CONFLICT(device) DO UPDATE SET received=excluded.received`, key, now.UnixMilli()); err != nil {
		return err
	}
	for range 32 {
		var random [4]byte
		if _, err := rand.Read(random[:]); err != nil {
			return err
		}
		for i, b := range random {
			random[i] = reportAlphabet[int(b)&31]
		}
		id := "VD-" + string(random[:])
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM support_client_captures WHERE report_id=?`, id).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			c.view.Client.ReportID = id
			return nil
		}
		if err != nil {
			return err
		}
	}
	return errors.New("support: could not allocate client report ID")
}

func (c *clientRecording) save(ctx context.Context, tx *sql.Tx, problemID string, now time.Time) error {
	view, err := json.Marshal(c.view)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO support_client_captures(id,problem_id,report_id,received,view_json,archive)
		VALUES(?,?,?,?,?,?)`, c.view.ID, problemID, c.view.Client.ReportID, c.view.StartedAt.UnixMilli(), string(view), c.archive); err != nil {
		return err
	}
	_, err = pruneClientCaptures(ctx, tx, now)
	return err
}

func (s *Service) pruneClientCaptures(ctx context.Context) error {
	now := s.now()
	// Avoid taking the writer lock on an idle server.
	var found int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM support_client_captures WHERE received<=? LIMIT 1`, now.Add(-clientCaptureRetention).UnixMilli()).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockClientAdmission(ctx, tx); err != nil {
		return err
	}
	removed, err := pruneClientCaptures(ctx, tx, now)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if removed > 0 {
		s.refreshBadge(ctx)
		s.changed()
	}
	return nil
}

// The capture, problem, timeline and tab counts share one transaction.
func pruneClientCaptures(ctx context.Context, tx *sql.Tx, now time.Time) (int, error) {
	if _, err := tx.ExecContext(ctx, `DELETE FROM support_client_rate WHERE received<=?`, now.Add(-diagnostics.ClientMinInterval).UnixMilli()); err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT problem_id FROM support_client_captures WHERE received<=?
		UNION
		SELECT problem_id FROM (
			SELECT problem_id FROM support_client_captures ORDER BY received DESC,id DESC LIMIT ? OFFSET ?
		) older`, now.Add(-clientCaptureRetention).UnixMilli(), maxClientCaptures, maxClientCaptures)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		var before string
		if err := tx.QueryRowContext(ctx, `DELETE FROM problems WHERE id=? RETURNING status`, id).Scan(&before); errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return 0, err
		}
		for _, table := range []string{"problem_timeline", "problem_scopes", "problem_viewer_reports"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE problem_id=?`, id); err != nil {
				return 0, err
			}
		}
		if err := changeProblemCounts(ctx, tx, before, ""); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

func (s *Service) ClientCapture(ctx context.Context, id string) (diagnostics.CaptureView, error) {
	var raw string
	var view diagnostics.CaptureView
	err := s.db.QueryRowContext(ctx, `SELECT view_json FROM support_client_captures WHERE (id=? OR report_id=?) AND received>?`,
		id, id, s.now().Add(-clientCaptureRetention).UnixMilli()).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return view, diagnostics.ErrNotFound
	}
	if err != nil {
		return view, err
	}
	err = json.Unmarshal([]byte(raw), &view)
	return view, err
}

func (s *Service) ClientArchive(ctx context.Context, id string) ([]byte, error) {
	var blob []byte
	err := s.db.QueryRowContext(ctx, `SELECT archive FROM support_client_captures WHERE (id=? OR report_id=?) AND received>?`,
		id, id, s.now().Add(-clientCaptureRetention).UnixMilli()).Scan(&blob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, diagnostics.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load support archive: %w", err)
	}
	return blob, nil
}
