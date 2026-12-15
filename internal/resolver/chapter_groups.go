package resolver

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

const maxChapterFiles = 50_000

func init() {
	store.Register("resolver_chapter_files", 1, `
CREATE TABLE resolver_chapter_files (
  file_key TEXT PRIMARY KEY,
  release_group TEXT NOT NULL,
  has_chapters INTEGER NOT NULL,
  observed_order BIGINT NOT NULL UNIQUE
);`)
}

type chapterFile struct {
	key, group  string
	hasChapters bool
	order       int64
}

type chapterTally struct{ files, withChapters int }

func (t chapterTally) qualifies() bool {
	return t.files >= 3 && t.withChapters*100 >= t.files*70
}

// The bookkeeping worker owns the file history and tallies. Ranking takes
// one read-only snapshot per pass and never waits for the worker.
type chapterLearning struct {
	order  int64
	files  map[string]*list.Element
	oldest list.List
	groups map[string]chapterTally
	likely atomic.Pointer[map[string]bool]
}

func chapterGroup(rel core.Release) string {
	group := rel.Info.Group
	if group == "" {
		group = releaseparse.Parse(rel.Name).Group
	}
	group = strings.ToLower(strings.TrimSpace(strings.Trim(strings.TrimSpace(group), "[]()")))
	switch group {
	case "", "unknown", "nogrp", "nogroup", "no group", "noname", "none", "?", "-":
		return ""
	}
	return group
}

// RecordChapterProbe queues the verdict of an existing probe. A release
// name identifies the same file across indexers, with packs scoped to the
// selected episode or member.
func (s *Service) RecordChapterProbe(rel core.Release, hasChapters bool) {
	if s == nil || (rel.Info.FullSeason && !rel.HasFileOrEpisodeScope()) {
		return
	}
	group := chapterGroup(rel)
	if group == "" {
		return
	}
	key := strings.ToLower(strings.TrimSpace(rel.Name))
	if key == "" {
		if rel.ID == "" {
			return
		}
		key = "id:" + rel.ID
	}
	digest := sha256.Sum256([]byte(rel.ScopedContentID(key)))
	file := chapterFile{key: hex.EncodeToString(digest[:]), group: group, hasChapters: hasChapters}
	s.queueBookkeeping(bookkeepingJob{write: func(ctx context.Context) error {
		if s.db == nil {
			c := &s.chapters
			if prev := c.files[file.key]; prev != nil {
				old := prev.Value.(chapterFile)
				if old.group == file.group && old.hasChapters == file.hasChapters {
					return nil
				}
			}
			file.order = c.order + 1
			c.apply([]chapterFile{file})
			return nil
		}
		writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		changed, err := s.saveChapterFile(writeCtx, file)
		cancel()
		if err != nil {
			return err
		}
		if changed {
			s.notify("chapters")
		}
		s.loadChapterFiles(ctx)
		return nil
	}})
}

// queueChapterRefresh keeps startup and cluster refreshes off the Play path.
// Refreshes share the bookkeeping worker with writes to preserve order.
func (s *Service) queueChapterRefresh() {
	if s.db != nil {
		s.queueBookkeeping(bookkeepingJob{write: func(ctx context.Context) error { s.loadChapterFiles(ctx); return nil }})
	}
}

func (s *Service) loadChapterFiles(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, `
SELECT file_key, release_group, has_chapters, observed_order
FROM resolver_chapter_files WHERE observed_order > ? ORDER BY observed_order LIMIT ?`,
		s.chapters.order, maxChapterFiles)
	if err != nil {
		s.log.Debug("resolver chapter history not loaded", "err", err)
		return
	}
	defer rows.Close()
	var files []chapterFile
	for rows.Next() {
		var file chapterFile
		var hasChapters int
		if err := rows.Scan(&file.key, &file.group, &hasChapters, &file.order); err != nil {
			s.log.Debug("resolver chapter history not loaded", "err", err)
			return
		}
		file.hasChapters = hasChapters == 1
		files = append(files, file)
	}
	if err := rows.Err(); err != nil {
		s.log.Debug("resolver chapter history not loaded", "err", err)
		return
	}
	s.chapters.apply(files)
}

func (c *chapterLearning) adjust(file chapterFile, delta int) {
	tally := c.groups[file.group]
	tally.files += delta
	if file.hasChapters {
		tally.withChapters += delta
	}
	if tally.files == 0 {
		delete(c.groups, file.group)
	} else {
		c.groups[file.group] = tally
	}
}

func (c *chapterLearning) apply(files []chapterFile) {
	if len(files) == 0 {
		return
	}
	if c.files == nil {
		c.files = make(map[string]*list.Element)
		c.groups = make(map[string]chapterTally)
	}
	touched := make(map[string]bool)
	remove := func(entry *list.Element) {
		file := c.oldest.Remove(entry).(chapterFile)
		delete(c.files, file.key)
		c.adjust(file, -1)
		touched[file.group] = true
	}
	c.order = files[len(files)-1].order
	cutoff := c.order - maxChapterFiles
	for first := c.oldest.Front(); first != nil && first.Value.(chapterFile).order <= cutoff; first = c.oldest.Front() {
		remove(first)
	}
	for _, file := range files {
		if previous := c.files[file.key]; previous != nil {
			remove(previous)
		}
		c.files[file.key] = c.oldest.PushBack(file)
		c.adjust(file, 1)
		touched[file.group] = true
	}

	var likely map[string]bool
	if snapshot := c.likely.Load(); snapshot != nil {
		likely = *snapshot
	}
	var next map[string]bool
	for group := range touched {
		qualifies := c.groups[group].qualifies()
		if likely[group] == qualifies {
			continue
		}
		if next == nil {
			next = maps.Clone(likely)
			if next == nil {
				next = make(map[string]bool)
			}
		}
		if qualifies {
			next[group] = true
		} else {
			delete(next, group)
		}
	}
	if next != nil {
		c.likely.Store(&next)
	}
}

// Reserve the next observation order and age out old rows in the same
// transaction. The order window bounds the shared store even when several
// nodes record probes concurrently.
func (s *Service) saveChapterFile(ctx context.Context, file chapterFile) (bool, error) {
	tx, cleanup, err := store.BeginJoinedTx(ctx, s.db)
	if err != nil {
		return false, err
	}
	defer cleanup()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "resolver_chapter_files"); err != nil {
		return false, err
	}
	var order int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(observed_order), 0) + 1 FROM resolver_chapter_files`).Scan(&order); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `
INSERT INTO resolver_chapter_files (file_key, release_group, has_chapters, observed_order)
VALUES (?, ?, ?, ?)
ON CONFLICT(file_key) DO UPDATE SET release_group=excluded.release_group,
  has_chapters=excluded.has_chapters, observed_order=excluded.observed_order
WHERE resolver_chapter_files.release_group <> excluded.release_group
   OR resolver_chapter_files.has_chapters <> excluded.has_chapters`,
		file.key, file.group, store.BoolInt(file.hasChapters), order)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return false, err
	}
	if order > maxChapterFiles {
		if _, err := tx.ExecContext(ctx, `DELETE FROM resolver_chapter_files WHERE observed_order <= ?`, order-maxChapterFiles); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
