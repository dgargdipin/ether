package favorites

import (
	"context"
	"database/sql"
	"time"

	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("favorites", 3, `
CREATE TABLE favorites_kind_revisions (
	viewer_id BIGINT NOT NULL,
	kind TEXT NOT NULL,
	updated_at BIGINT NOT NULL,
	PRIMARY KEY(viewer_id,kind)
);
`)
	store.RegisterLocalTable("favorites_kind_revisions")
	store.RegisterViewerTable("favorites", "favorites_kind_revisions", "viewer_id", store.ViewerMergeDrop)
}

const advanceTitleRevision = `ON CONFLICT(viewer_id) DO UPDATE SET
	updated_at=CASE WHEN excluded.updated_at>favorites_mirror.updated_at
	THEN excluded.updated_at ELSE favorites_mirror.updated_at+1 END`

func advanceRevision(ctx context.Context, tx *sql.Tx, viewerID int64, kind Kind, now time.Time) error {
	if kind == KindTitle {
		reqmemo.ForgetPrefix(ctx, updatedAtMemoPrefix)
		_, err := tx.ExecContext(ctx, `INSERT INTO favorites_mirror(viewer_id,disabled,updated_at) VALUES(?,0,?)
			`+advanceTitleRevision, viewerID, now.UnixNano())
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO favorites_kind_revisions(viewer_id,kind,updated_at) VALUES(?,?,?)
		ON CONFLICT(viewer_id,kind) DO UPDATE SET updated_at=CASE WHEN excluded.updated_at>favorites_kind_revisions.updated_at
		THEN excluded.updated_at ELSE favorites_kind_revisions.updated_at+1 END`, viewerID, string(kind), now.UnixNano())
	return err
}
