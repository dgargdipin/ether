package pluginitems

import (
	"context"
	"database/sql"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Marks of a library nothing is indexed in mean nothing. A transaction drops
// at most this many of them: a writer its own, online work a backlog.
const shelfDropMarks = 16 * shelfChunk

func shelfWorkKey(library core.LibraryID) string {
	return "plugin-shelf:" + strconv.FormatInt(int64(library), 10)
}

// submitShelfWork queues the upkeep of libraries. It never runs it and never
// blocks, so a request may call it.
func (s *Service) submitShelfWork(libraries ...core.LibraryID) {
	if s == nil || s.db == nil {
		return
	}
	d := store.DialectOf(s.db)
	for _, library := range libraries {
		store.SubmitHomeOnlineWork(s.db, shelfWorkKey(library), shelfLibraryStep(d, library))
	}
}

func shelfLibraryStep(d store.Dialect, library core.LibraryID) store.OnlineStep {
	return func(ctx context.Context, tx *sql.Tx) (bool, error) {
		done, _, err := shelfChunkStep(ctx, tx, d, library)
		return done, err
	}
}

// shelfChunkStep does one bounded piece of a library's upkeep and reports
// whether nothing is left.
//
// Marked items come first: readers use the exact predicate while a library
// has marks. Then the pass moves on by one chunk of items in key order. A
// pass visits every item once with every current policy and list, so when
// it ends, everything added before it began is complete. Its position is
// committed with each chunk, so it resumes after a restart and on any node.
//
// Until a library's first pass has ended nothing reads its index. That pass
// does not wait for the marks: it takes the marks of the items it visits, so
// an item is visited once however many of the library's items are marked.
//
// A pass rewrites only the items whose rows differ from what it derives.
// Checking a library that is already right reads it and writes nothing.
func shelfChunkStep(ctx context.Context, tx *sql.Tx, d store.Dialect, library core.LibraryID) (bool, shelfSyncStats, error) {
	var stats shelfSyncStats
	if err := lockShelfLibrary(ctx, tx, d, library); err != nil {
		return false, stats, err
	}
	st, err := loadShelfState(ctx, tx, library)
	if err != nil {
		return false, stats, err
	}
	if st == nil {
		_, taken, err := takeShelfMarks(ctx, tx, library, shelfDropMarks)
		return taken < shelfDropMarks, stats, err
	}
	if st.foreign() {
		return true, stats, nil
	}
	limit := st.chunk()
	first := st.built == 0
	if !first {
		marked, _, err := takeShelfMarks(ctx, tx, library, limit)
		if err != nil {
			return false, stats, err
		}
		if len(marked) > 0 {
			stats, err = syncShelfItems(ctx, tx, d, st, marked)
			return false, stats, err
		}
		if st.built >= st.epoch {
			return true, stats, nil
		}
	}
	if st.pass != st.epoch {
		// Something was added since this pass began. Start again, so that
		// its end covers everything.
		st.pass, st.passSeq = st.epoch, 0
	}
	rows, err := tx.QueryContext(ctx, "SELECT item_ref,seq FROM plugin_items WHERE library_id=? AND seq>? ORDER BY seq LIMIT ?",
		library, st.passSeq, limit)
	if err != nil {
		return false, stats, err
	}
	var refs []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref, &st.passSeq); err != nil {
			rows.Close()
			return false, stats, err
		}
		refs = append(refs, ref)
	}
	if err := closeRows(rows); err != nil {
		return false, stats, err
	}
	done := len(refs) < limit
	slices.Sort(refs)
	if first && len(refs) > 0 {
		// The marks go before the items are read, so a mark committed later
		// is never lost.
		if err := dropShelfMarksOf(ctx, tx, d, library, refs); err != nil {
			return false, stats, err
		}
	}
	if stats, err = syncShelfItems(ctx, tx, d, st, refs); err != nil {
		return false, stats, err
	}
	if !done {
		_, err = tx.ExecContext(ctx, "UPDATE plugin_shelf_library SET pass=?,pass_seq=? WHERE library_id=?", st.pass, st.passSeq, library)
		return false, stats, err
	}
	// Every item has been checked against every policy, so a cell without
	// entries is one nothing belongs to.
	if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_shelf_cell WHERE library_id=? AND NOT EXISTS (
		SELECT 1 FROM plugin_shelf_entry e WHERE e.library_id=plugin_shelf_cell.library_id AND e.cell=plugin_shelf_cell.cell_id)`,
		library); err != nil {
		return false, stats, err
	}
	idle := true
	if first {
		// An item that changed after the pass visited it, or that is gone,
		// is still marked. The next steps take those marks.
		var marked bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM plugin_shelf_admission_dirty WHERE library_id=?)",
			library).Scan(&marked); err != nil {
			return false, stats, err
		}
		idle = !marked
	}
	if len(st.policies) == 0 {
		// No viewer reads this library through the index. Once the pass has
		// cleared its rows, writers stop maintaining it.
		var remaining bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plugin_shelf_entry WHERE library_id=?)
			OR EXISTS(SELECT 1 FROM plugin_shelf_posting WHERE library_id=?)`, library, library).Scan(&remaining); err != nil {
			return false, stats, err
		}
		if !remaining {
			_, err = tx.ExecContext(ctx, "DELETE FROM plugin_shelf_library WHERE library_id=?", library)
			return idle, stats, err
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE plugin_shelf_library SET built=?,pass=?,pass_seq=? WHERE library_id=?",
		st.pass, st.pass, st.passSeq, library)
	return idle, stats, err
}

// resumeShelfWork submits what the stored progress shows as unfinished: the
// old tables still to drop, the libraries a pass is due in, and the
// libraries with marks. It reads a few small rows and writes nothing.
func resumeShelfWork(ctx context.Context, db *sql.DB) error {
	d := store.DialectOf(db)
	query := "SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name='plugin_shelf_library'"
	if d == store.Postgres {
		query = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=current_schema() AND table_name='plugin_shelf_library'"
	}
	var tables int
	if err := db.QueryRowContext(ctx, query).Scan(&tables); err != nil || tables == 0 {
		return err
	}
	retired, _, err := retiredShelfObject(ctx, db, d)
	if err != nil {
		return err
	}
	if retired != "" {
		store.SubmitOnlineWork(db, shelfRetireWork, retireShelfObjects(d))
	}
	libraries, err := shelfLibraryIDs(ctx, db, "SELECT library_id FROM plugin_shelf_library WHERE built<epoch ORDER BY library_id")
	if err != nil {
		return err
	}
	marked, err := shelfMarkedLibraries(ctx, db)
	if err != nil {
		return err
	}
	libraries = append(libraries, marked...)
	slices.Sort(libraries)
	for _, library := range slices.Compact(libraries) {
		store.SubmitHomeOnlineWork(db, shelfWorkKey(library), shelfLibraryStep(d, library))
	}
	return nil
}
