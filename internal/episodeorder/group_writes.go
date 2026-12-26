package episodeorder

import (
	"context"
	"log/slog"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

type groupWrite struct {
	body, previous string
	at             int64
}

// StartGroupWrites installs the writer before any requests reach this service.
// The returned closer drains publications before closing the database.
func (s *Service) StartGroupWrites(log *slog.Logger) func() {
	s.groupWrites = store.NewOutbox(store.OutboxOptions[string, groupWrite]{
		Name: "episode order groups", SQLiteDB: s.db, Logger: log,
		FlushInterval: time.Second, Apply: s.persistGroupWrite,
	})
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.groupWrites.Close(ctx); err != nil && log != nil {
			log.Warn("episode order groups still pending at shutdown", "err", err)
		}
	}
}

func (s *Service) persistGroupWrite(ctx context.Context, id string, write groupWrite) error {
	result, err := s.db.ExecContext(ctx, `INSERT INTO episodeorder_groups(id,body,updated_at) VALUES(?,?,?)
ON CONFLICT(id) DO UPDATE SET body=excluded.body,updated_at=excluded.updated_at
WHERE (episodeorder_groups.body=? AND episodeorder_groups.body<>excluded.body)
   OR (episodeorder_groups.body=excluded.body AND episodeorder_groups.updated_at<excluded.updated_at)`,
		id, write.body, write.at, write.previous)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err == nil && changed != 0 && write.previous != write.body {
		s.changed()
	}
	return err
}
