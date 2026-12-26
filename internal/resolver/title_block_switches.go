package resolver

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("resolver", 22, `
CREATE TABLE resolver_title_block_switches (
	node_id TEXT NOT NULL,
	rating_key BIGINT NOT NULL,
	release_id TEXT NOT NULL,
	PRIMARY KEY (node_id, rating_key, release_id),
	FOREIGN KEY (rating_key, release_id) REFERENCES resolver_title_blocks(rating_key, release_id) ON DELETE CASCADE
);
CREATE INDEX resolver_title_block_switches_block ON resolver_title_block_switches(rating_key, release_id);
`)
}

func (s *Service) persistTitleBlock(ctx context.Context, key core.RatingKey, id, name string, nodes []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `INSERT INTO resolver_title_blocks(rating_key,release_id,name) VALUES (?,?,?)
		ON CONFLICT(rating_key,release_id) DO NOTHING`, int64(key), id, name); err != nil {
		return err
	}
	for _, node := range nodes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO resolver_title_block_switches(node_id,rating_key,release_id) VALUES (?,?,?)
			ON CONFLICT(node_id,rating_key,release_id) DO NOTHING`, node, int64(key), id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// TitleBlockSwitch identifies the exact title and release to switch away from.
type TitleBlockSwitch struct {
	TitleKey  core.RatingKey
	ReleaseID string
}

// TakeTitleBlockSwitches claims a batch of one-time switch attempts for a node.
func (s *Service) TakeTitleBlockSwitches(ctx context.Context, node string, limit int) ([]TitleBlockSwitch, error) {
	// Usually nothing is queued; a claim would still be a write.
	var queued bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM resolver_title_block_switches WHERE node_id=?)`, node).Scan(&queued); err != nil || !queued {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `DELETE FROM resolver_title_block_switches
		WHERE node_id=? AND (rating_key,release_id) IN (
			SELECT rating_key,release_id FROM resolver_title_block_switches WHERE node_id=?
			ORDER BY rating_key,release_id LIMIT ?
		) RETURNING rating_key,release_id`, node, node, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []TitleBlockSwitch
	for rows.Next() {
		var job TitleBlockSwitch
		if err := rows.Scan(&job.TitleKey, &job.ReleaseID); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}
