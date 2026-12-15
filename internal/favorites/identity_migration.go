package favorites

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Legacy writes accepted a leading plus sign and zero padding. Keep the
	// first displayed occurrence's position and date and prefer known roles.
	const normalize = `
WITH aliases AS (
	SELECT DISTINCT viewer_id, ltrim(subject_id,'+0') AS canonical
	FROM favorites_items WHERE kind='title' AND ltrim(subject_id,'+0')<>subject_id
), ranked AS (
	SELECT f.viewer_id, a.canonical, f.added_at, f.sort_order,
		ROW_NUMBER() OVER (PARTITION BY f.viewer_id,a.canonical
			ORDER BY f.sort_order,f.added_at DESC,f.subject_id) AS pos,
		FIRST_VALUE(f.role) OVER (PARTITION BY f.viewer_id,a.canonical
			ORDER BY CASE WHEN f.role='' THEN 1 ELSE 0 END,f.sort_order,f.added_at DESC,f.subject_id) AS role
	FROM aliases a JOIN favorites_items f ON f.viewer_id=a.viewer_id
		AND f.kind='title' AND ltrim(f.subject_id,'+0')=a.canonical
)
INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at,sort_order,role)
SELECT viewer_id,'title',canonical,added_at,sort_order,role FROM ranked WHERE pos=1
ON CONFLICT(viewer_id,kind,subject_id) DO UPDATE SET
	added_at=excluded.added_at,sort_order=excluded.sort_order,role=excluded.role;

INSERT INTO favorites_mirror(viewer_id,disabled,updated_at)
SELECT viewer_id,0,MAX(added_at)+1 FROM favorites_items
WHERE kind='title' AND ltrim(subject_id,'+0')<>subject_id GROUP BY viewer_id
` + advanceTitleRevision + `;

DELETE FROM favorites_items WHERE kind='title' AND ltrim(subject_id,'+0')<>subject_id;
`
	store.Register("favorites", 4, normalize)
	store.RegisterRestore("favorites", func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreSourceVersion(ctx, "favorites") >= 4 {
			return nil, nil
		}
		return func(ctx context.Context, tx *sql.Tx) error {
			for stmt := range strings.SplitSeq(normalize, ";") {
				if strings.TrimSpace(stmt) == "" {
					continue
				}
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return err
				}
			}
			return nil
		}, nil
	})
}
