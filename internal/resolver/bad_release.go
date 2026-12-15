package resolver

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("resolver", 17, `CREATE INDEX resolver_viewer_choices_release ON resolver_viewer_choices(release_id) WHERE release_id<>'';`)
}

// ForgetReleasePicks removes exact remembered choices of a blocked release.
func (s *Service) ForgetReleasePicks(ctx context.Context, id string) error {
	var removed []viewerChoiceKey
	if s.db != nil {
		rows, err := s.db.QueryContext(ctx, `DELETE FROM resolver_viewer_choices WHERE release_id=? AND release_id<>'' RETURNING user_id,rating_key`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k viewerChoiceKey
			if err := rows.Scan(&k.userID, &k.key); err != nil {
				return err
			}
			removed = append(removed, k)
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	s.con.mu.Lock()
	if s.db == nil {
		for k, choice := range s.con.viewerChoices {
			if choice.Release.ID == id {
				removed = append(removed, k)
			}
		}
	}
	for _, k := range removed {
		if s.con.viewerChoices[k].Release.ID == id {
			delete(s.con.viewerChoices, k)
		}
	}
	s.con.mu.Unlock()
	for _, k := range removed {
		s.notifyViewerChoice(k.userID, k.key)
	}
	s.mu.Lock()
	for k, pick := range s.recentWarmPicks {
		if pick.release.ID == id {
			delete(s.recentWarmPicks, k)
		}
	}
	s.mu.Unlock()
	s.InvalidateDetailVariants()
	return nil
}

// OwnerReleaseBlocked checks the exact persisted owner block.
func (s *Service) OwnerReleaseBlocked(ctx context.Context, id string) (bool, error) {
	if s.db == nil {
		s.con.mu.Lock()
		defer s.con.mu.Unlock()
		return s.con.blocks[id].Manual, nil
	}
	entry, err := s.blockEntry(ctx, id)
	if err == core.ErrNotFound {
		return false, nil
	}
	return entry.Manual, err
}
