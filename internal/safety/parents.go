package safety

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/identity" // registers the shared profile groups
	"github.com/braedonsaunders/ether/internal/store"
)

// Parent links: the owner picks viewers who may change a Kids account's
// watch time, bedtime and messages from their own account page. A link
// grants nothing by itself: every use also checks that the kid is still a
// Kids account and the parent is not one (see app.parentKid), so a link
// stays dormant while the Kids account is off and works again when it is
// back on.
//
// safety_parents: user_id is the kid, parent_id the parent.

func init() {
	store.Register("safety", 10, `
		CREATE TABLE safety_parents(user_id BIGINT NOT NULL, parent_id BIGINT NOT NULL, created_at BIGINT NOT NULL DEFAULT 0, PRIMARY KEY(user_id, parent_id));
		CREATE INDEX safety_parents_parent ON safety_parents(parent_id);
	`)
	store.RegisterAfter("safety", "vela_profiles")
	store.Register("safety", 11, `
		CREATE TABLE safety_parent_groups(
			user_id BIGINT NOT NULL,
			group_id TEXT NOT NULL REFERENCES vela_profile_groups(id) ON DELETE CASCADE,
			PRIMARY KEY(user_id, group_id)
		);
		CREATE INDEX safety_parent_groups_group ON safety_parent_groups(group_id, user_id);
	`)
	store.RegisterViewerTable("safety", "safety_parent_groups", "user_id", store.ViewerMergeMove, "group_id")

	// A removed viewer leaves no link behind, as kid or as parent.
	store.RegisterViewerPurge("safety", []string{"safety_parents"}, func(ctx context.Context, tx *sql.Tx, viewerID int64) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM safety_parents WHERE user_id=? OR parent_id=?`, viewerID, viewerID)
		return err
	})
	// A merged viewer's links move to the viewer it joins. A link between
	// the two would make the viewer its own parent, so it goes.
	store.RegisterViewerMerge("safety", []string{"safety_parents"}, func(ctx context.Context, tx *sql.Tx, fromID, intoID int64) error {
		for _, step := range []struct {
			query string
			args  []any
		}{
			{`DELETE FROM safety_parents WHERE (user_id=? AND parent_id=?) OR (user_id=? AND parent_id=?)`, []any{fromID, intoID, intoID, fromID}},
			{`INSERT INTO safety_parents(user_id,parent_id,created_at) SELECT ?,parent_id,created_at FROM safety_parents WHERE user_id=? ON CONFLICT DO NOTHING`, []any{intoID, fromID}},
			{`INSERT INTO safety_parents(user_id,parent_id,created_at) SELECT user_id,?,created_at FROM safety_parents WHERE parent_id=? ON CONFLICT DO NOTHING`, []any{intoID, fromID}},
			{`DELETE FROM safety_parents WHERE user_id=? OR parent_id=?`, []any{fromID, fromID}},
		} {
			if _, err := tx.ExecContext(ctx, step.query, step.args...); err != nil {
				return fmt.Errorf("merge safety_parents: %w", err)
			}
		}
		return nil
	})
}

// MaxParents bounds one kid's parents.
const MaxParents = 8

func (s *Service) linkedIDs(ctx context.Context, query string, id int64) ([]int64, error) {
	if s == nil || s.db == nil || id <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, query, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ParentsOf lists the viewers linked as kidID's parents, lowest id first.
func (s *Service) ParentsOf(ctx context.Context, kidID int64) ([]int64, error) {
	return s.linkedIDs(ctx, `SELECT parent_id FROM safety_parents WHERE user_id=? ORDER BY parent_id`, kidID)
}

// KidsOf lists the viewers parentID is linked to as a parent, lowest id
// first.
func (s *Service) KidsOf(ctx context.Context, parentID int64) ([]int64, error) {
	if parentID <= 0 {
		return nil, nil
	}
	return s.linkedIDs(ctx, `WITH parent(id) AS (SELECT CAST(? AS BIGINT))
		SELECT p.user_id FROM safety_parents p JOIN parent ON p.parent_id=parent.id
		UNION
		SELECT g.user_id FROM safety_parent_groups g
		JOIN vela_profile_group_members m ON m.group_id=g.group_id
		JOIN parent ON m.viewer_id=parent.id
		WHERE g.user_id<>parent.id
		ORDER BY user_id`, parentID)
}

// IsParent reports whether parentID is linked as kidID's parent. It reads
// the database every time, so a link the owner removed on another node
// stops working at once.
func (s *Service) IsParent(ctx context.Context, parentID, kidID int64) (bool, error) {
	if s == nil || s.db == nil || parentID <= 0 || kidID <= 0 || parentID == kidID {
		return false, nil
	}
	var linked bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM safety_parents WHERE user_id=? AND parent_id=?
		UNION ALL
		SELECT 1 FROM safety_parent_groups g
		JOIN vela_profile_group_members m ON m.group_id=g.group_id
		WHERE g.user_id=? AND m.viewer_id=?
	)`, kidID, parentID, kidID, parentID).Scan(&linked)
	return linked, err
}

// ParentGroupsOf lists the existing Groups selected as parents of a kid.
func (s *Service) ParentGroupsOf(ctx context.Context, kidID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT group_id FROM safety_parent_groups WHERE user_id=? ORDER BY group_id`, kidID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ParentGroupKids backs the Groups drawer. Dormant assignments do not appear
// as active parent access.
func (s *Service) ParentGroupKids(ctx context.Context) (map[string][]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT g.group_id,g.user_id FROM safety_parent_groups g
		CROSS JOIN auth_users u WHERE u.id=g.user_id AND u.active=1 AND u.is_owner=0
		ORDER BY g.group_id,g.user_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]int64{}
	for rows.Next() {
		var group string
		var kid int64
		if err := rows.Scan(&group, &kid); err != nil {
			return nil, err
		}
		if s.Get(kid).KidProfile {
			out[group] = append(out[group], kid)
		}
	}
	return out, rows.Err()
}

// SetParents replaces the parent links. A nil groups slice keeps earlier
// group assignments when an older caller only sends individual parents.
func (s *Service) SetParents(ctx context.Context, kidID int64, parents []int64, groups *[]string, now time.Time) error {
	if s == nil || s.db == nil || kidID <= 0 {
		return fmt.Errorf("safety: invalid viewer")
	}
	parents = slices.Clone(parents)
	slices.Sort(parents)
	parents = slices.Compact(parents)
	if len(parents) > MaxParents {
		return fmt.Errorf("choose at most %d parents", MaxParents)
	}
	for _, p := range parents {
		if p <= 0 || p == kidID {
			return fmt.Errorf("safety: invalid parent")
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, fmt.Sprintf("parents/%d", kidID)); err != nil {
		return err
	}
	if groups != nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM safety_parent_groups WHERE user_id=?`, kidID); err != nil {
			return err
		}
		for _, groupID := range *groups {
			result, err := tx.ExecContext(ctx, `INSERT INTO safety_parent_groups(user_id,group_id)
				SELECT ?,id FROM vela_profile_groups WHERE id=?`, kidID, groupID)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil {
				return err
			} else if n != 1 {
				return core.ErrNotFound
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM safety_parents WHERE user_id=?`, kidID); err != nil {
		return err
	}
	for _, p := range parents {
		if _, err := tx.ExecContext(ctx, `INSERT INTO safety_parents(user_id,parent_id,created_at) VALUES(?,?,?)`, kidID, p, now.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}
