package auth

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("auth", 17, `ALTER TABLE auth_users ADD COLUMN default_vela_skin_id TEXT NOT NULL DEFAULT '';`)
}

func (s *Service) ProfileDefaultVelaSkin(ctx context.Context, id int64) (string, error) {
	var skin string
	err := s.db.QueryRowContext(ctx, `SELECT default_vela_skin_id FROM auth_users WHERE id=? AND origin<>'dlna_guest'`, id).Scan(&skin)
	if errors.Is(err, sql.ErrNoRows) {
		err = core.ErrNotFound
	}
	return skin, err
}

// SetProfileDefaultVelaSkin updates just the appearance preference and only
// if it still matches the value the caller read.
func (s *Service) SetProfileDefaultVelaSkin(ctx context.Context, id int64, previous, skin string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE auth_users SET default_vela_skin_id=?
		WHERE id=? AND origin<>'dlna_guest' AND default_vela_skin_id=?`, skin, id, previous)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	s.gen.Add(1)
	err = s.reload(ctx)
	s.notify("")
	return true, err
}
