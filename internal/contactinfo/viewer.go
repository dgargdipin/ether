package contactinfo

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("contactinfo", "auth")
	store.Register("contactinfo", 1, `CREATE TABLE viewer_contact_info (
		user_id BIGINT PRIMARY KEY REFERENCES auth_users(id) ON DELETE CASCADE,
		email TEXT NOT NULL, discord TEXT NOT NULL, whatsapp TEXT NOT NULL,
		telegram TEXT NOT NULL, note TEXT NOT NULL
	);`)
	store.RegisterViewerTable("contactinfo", "viewer_contact_info", "user_id", store.ViewerMergeMove)
}

var ErrViewer = errors.New("viewer unavailable")

type Viewer struct {
	Email    string `json:"email"`
	Discord  string `json:"discord"`
	WhatsApp string `json:"whatsapp"`
	Telegram string `json:"telegram"`
	Note     string `json:"note"`
}

func (v Viewer) Normalize() Viewer {
	return Viewer{
		Email: strings.TrimSpace(v.Email), Discord: strings.TrimSpace(v.Discord),
		WhatsApp: strings.TrimSpace(v.WhatsApp), Telegram: strings.TrimSpace(v.Telegram),
		Note: strings.TrimSpace(v.Note),
	}
}

func (v Viewer) Validate() []config.ContactProblem {
	return config.ValidateOwner(config.OwnerContact{
		Email: v.Email, Discord: v.Discord, WhatsApp: v.WhatsApp, Telegram: v.Telegram, Note: v.Note,
	})
}

type Store struct {
	DB *sql.DB
}

func (s Store) Get(ctx context.Context, id int64) (Viewer, error) {
	var v Viewer
	err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(c.email,''), COALESCE(c.discord,''),
		COALESCE(c.whatsapp,''), COALESCE(c.telegram,''), COALESCE(c.note,'')
		FROM auth_users u LEFT JOIN viewer_contact_info c ON c.user_id=u.id
		WHERE u.id=? AND u.is_owner=0`, id).Scan(&v.Email, &v.Discord, &v.WhatsApp, &v.Telegram, &v.Note)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrViewer
	}
	return v, err
}

// Save replaces the contact details. Clearing all fields removes the row so
// an empty target cannot override a source's details during a merge.
func (s Store) Save(ctx context.Context, id int64, v Viewer) (Viewer, error) {
	v = v.Normalize()
	if problems := v.Validate(); len(problems) != 0 {
		return Viewer{}, ValidationError(problems)
	}
	if v == (Viewer{}) {
		if _, err := s.Get(ctx, id); err != nil {
			return Viewer{}, err
		}
		_, err := s.DB.ExecContext(ctx, `DELETE FROM viewer_contact_info WHERE user_id=?`, id)
		return Viewer{}, err
	}
	result, err := s.DB.ExecContext(ctx, `INSERT INTO viewer_contact_info(user_id,email,discord,whatsapp,telegram,note)
		SELECT id,?,?,?,?,? FROM auth_users WHERE id=? AND is_owner=0
		ON CONFLICT(user_id) DO UPDATE SET email=excluded.email,discord=excluded.discord,
		whatsapp=excluded.whatsapp,telegram=excluded.telegram,note=excluded.note`,
		v.Email, v.Discord, v.WhatsApp, v.Telegram, v.Note, id)
	if err != nil {
		return Viewer{}, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return Viewer{}, err
	}
	if n == 0 {
		return Viewer{}, ErrViewer
	}
	return v, nil
}

type ValidationError []config.ContactProblem

func (e ValidationError) Error() string {
	return e[0].Field + " " + e[0].Message
}
