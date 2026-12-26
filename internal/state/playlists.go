package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterViewerRevision("state", 20, "state_playlists", "state_playlists_revision", "")
	store.RegisterAfter("state_playlists_viewer_order", "state")
	store.Register("state_playlists_viewer_order", 1, `
CREATE INDEX IF NOT EXISTS state_playlists_viewer_order ON state_playlists(user_id,updated_at DESC,id DESC);
`)
	// PostgreSQL: state_playlists_viewer_order is the same index as state_playlists_owner_order; every write
	// to the table kept both. PostgreSQL takes no index hints, so it goes,
	// concurrently and after the server listens on a populated database.
	store.RegisterPostgresIndexDrop("state_playlists_viewer_order", 2, "state_playlists_viewer_order")
	// Some older databases recorded state/1 without the optional member
	// table. Ensure that legacy shape exists before copying its entries.
	store.Register("state", 7, `
 CREATE TABLE IF NOT EXISTS state_playlist_items (
 playlist_id INTEGER NOT NULL REFERENCES state_playlists(id) ON DELETE CASCADE,
 position INTEGER NOT NULL,
 rating_key INTEGER NOT NULL,
 PRIMARY KEY (playlist_id, position));
 ALTER TABLE state_playlists ADD COLUMN guid TEXT NOT NULL DEFAULT '';
 ALTER TABLE state_playlists ADD COLUMN summary TEXT NOT NULL DEFAULT '';
 ALTER TABLE state_playlists ADD COLUMN added_at INTEGER NOT NULL DEFAULT 0;
 UPDATE state_playlists SET added_at=updated_at;
 CREATE TABLE state_playlist_items_v2 (
 item_id INTEGER PRIMARY KEY AUTOINCREMENT,
 playlist_id INTEGER NOT NULL REFERENCES state_playlists(id) ON DELETE CASCADE,
 position INTEGER NOT NULL,
 rating_key INTEGER NOT NULL,
 UNIQUE(playlist_id,position));
 INSERT INTO state_playlist_items_v2(playlist_id,position,rating_key) SELECT playlist_id,position,rating_key FROM state_playlist_items ORDER BY playlist_id,position;
 DROP TABLE state_playlist_items;
 ALTER TABLE state_playlist_items_v2 RENAME TO state_playlist_items;
 `)
}

func init() {
	// When each entry was added. Older entries take their playlist's creation time.
	store.Register("state", 13, `
 ALTER TABLE state_playlist_items ADD COLUMN added_at INTEGER NOT NULL DEFAULT 0;
 UPDATE state_playlist_items SET added_at=COALESCE((SELECT p.added_at FROM state_playlists p WHERE p.id=state_playlist_items.playlist_id),0);
 `)
}

func init() {
	store.Register("state", 17, `ALTER TABLE state_playlists ADD COLUMN title_sort TEXT NOT NULL DEFAULT '';`)
}

func init() {
	store.Register("state", 18, `
 ALTER TABLE state_playlists ADD COLUMN poster_tag TEXT NOT NULL DEFAULT '';
 CREATE TABLE state_playlist_posters (
   playlist_id INTEGER NOT NULL REFERENCES state_playlists(id) ON DELETE CASCADE,
   tag TEXT NOT NULL,
   data BLOB NOT NULL,
   content_type TEXT NOT NULL,
   PRIMARY KEY (playlist_id, tag)
 );
 `)
}

func init() {
	const component = "state_playlist_listing"
	store.RegisterAfter(component, "state")
	store.Register(component, 1, `CREATE INDEX state_playlists_owner_order ON state_playlists(user_id, updated_at DESC, id DESC);`)
}

func playlistID(key core.RatingKey) (int64, error) {
	if key.Kind() != core.KindPlaylist {
		return 0, fmt.Errorf("%v: not a playlist key", key)
	}
	return key.TMDB(), nil // payload accessor: for non-season/episode kinds TMDB() returns the payload
}

type playlistQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (s *State) loadPlaylist(ctx context.Context, userID, id int64) (*core.Playlist, error) {
	return s.loadPlaylistFrom(ctx, s.db, userID, id)
}

// playlistEntriesSQL uses the playlist-position index for SQLite's aggregate
// input order. An ORDER BY inside json_group_array opens a separate sorter.
func (s *State) playlistEntriesSQL(predicate string) string {
	if store.DialectOf(s.db) == store.Postgres {
		return `SELECT json_agg(json_build_array(rating_key,item_id,added_at) ORDER BY position)
			FROM state_playlist_items WHERE ` + predicate
	}
	return `SELECT json_group_array(json_array(rating_key,item_id,added_at)) FROM (
		SELECT rating_key,item_id,added_at FROM state_playlist_items
		WHERE ` + predicate + ` ORDER BY position
	) AS entries`
}

func (s *State) loadPlaylistFrom(ctx context.Context, db playlistQuerier, userID, id int64) (*core.Playlist, error) {
	p, err := loadPlaylistHeader(ctx, db, userID, id)
	if err != nil {
		return nil, err
	}

	if err := s.loadPlaylistEntries(ctx, db, p); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *State) loadPlaylistEntries(ctx context.Context, db playlistQuerier, p *core.Playlist) error {
	var payload []byte
	if err := db.QueryRowContext(ctx, s.playlistEntriesSQL("playlist_id=?"), p.Key.TMDB()).Scan(&payload); err != nil {
		return err
	}
	return decodePlaylistEntries(p, payload)
}

func decodePlaylistEntries(p *core.Playlist, payload []byte) error {
	var entries [][3]int64
	if payload != nil {
		if err := json.Unmarshal(payload, &entries); err != nil {
			return err
		}
	}
	p.Items = make([]core.RatingKey, len(entries))
	p.ItemIDs = nil
	p.ItemAddedAt = nil
	if len(entries) == 0 {
		return nil
	}
	p.ItemIDs = make([]int64, len(entries))
	p.ItemAddedAt = make([]time.Time, len(entries))
	for i, entry := range entries {
		p.Items[i] = core.RatingKey(entry[0])
		p.ItemIDs[i] = entry[1]
		if entry[2] > 0 {
			p.ItemAddedAt[i] = time.Unix(0, entry[2]).UTC()
		}
	}
	return nil
}

// List returns the user's playlists (with items), most recently updated first.
func (s *State) List(ctx context.Context, userID int64) ([]core.Playlist, error) {
	out, err := s.ListHeaders(ctx, userID)
	if err != nil || len(out) == 0 {
		return out, err
	}
	return s.LoadPlaylistMembers(ctx, userID, out)
}

// LoadPlaylistMembers fills a selected set of playlist headers in their order.
func (s *State) LoadPlaylistMembers(ctx context.Context, userID int64, headers []core.Playlist) ([]core.Playlist, error) {
	return s.loadPlaylistMembers(ctx, userID, headers, 0)
}

func (s *State) loadPlaylistMembers(ctx context.Context, userID int64, headers []core.Playlist, title core.RatingKey) ([]core.Playlist, error) {
	if len(headers) == 0 {
		return headers, nil
	}
	out := append([]core.Playlist(nil), headers...)
	byID := make(map[int64]int, len(out))
	ids := make([]int64, 0, len(out))
	for i := range out {
		out[i].Items = []core.RatingKey{}
		out[i].ItemIDs = nil
		out[i].ItemAddedAt = nil
		id := out[i].Key.TMDB()
		if _, exists := byID[id]; !exists {
			ids = append(ids, id)
		}
		byID[id] = i
	}
	keys, arg := store.IntegerKeyRows(store.DialectOf(s.db), ids)
	member := "playlist_id=p.id"
	args := []any{arg}
	if title != 0 {
		member += " AND rating_key=?"
		args = append(args, title)
	}
	rows, err := s.db.QueryContext(ctx, "WITH requested(id) AS ("+keys+") SELECT p.id,("+s.playlistEntriesSQL(member)+
		") FROM requested CROSS JOIN state_playlists p WHERE p.id=requested.id AND p.user_id=?", append(args, userID)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var encoded []byte
		if err := rows.Scan(&id, &encoded); err != nil {
			return nil, err
		}
		if err := decodePlaylistEntries(&out[byID[id]], encoded); err != nil {
			return nil, err
		}
	}
	return out, rows.Err()
}

// ListHeaders returns the user's playlists without their items, in List's
// order, for callers that do not read the items (row cards, title search).
func (s *State) ListHeaders(ctx context.Context, userID int64) ([]core.Playlist, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, title, smart, updated_at, smart_uri, guid, summary, added_at, title_sort, poster_tag FROM state_playlists WHERE user_id=? ORDER BY updated_at DESC, id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Playlist
	for rows.Next() {
		var id, upd, added int64
		var smart int
		var p core.Playlist
		if err := rows.Scan(&id, &p.Title, &smart, &upd, &p.SmartURI, &p.GUID, &p.Summary, &added, &p.TitleSort, &p.PosterTag); err != nil {
			return nil, err
		}
		p.Key, p.UserID, p.Smart = core.PlaylistKey(id), userID, smart != 0
		p.AddedAt = time.Unix(0, added).UTC()
		if p.GUID == "" {
			p.GUID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("ether:playlist:%d", id))).String()
		}
		if upd > 0 {
			p.UpdatedAt = time.Unix(0, upd).UTC()
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Get returns one playlist owned by the user, or core.ErrNotFound.
func (s *State) GetPlaylist(ctx context.Context, userID int64, key core.RatingKey) (*core.Playlist, error) {
	id, err := playlistID(key)
	if err != nil {
		return nil, err
	}
	return s.loadPlaylist(ctx, userID, id)
}

// GetPlaylistHeader returns one playlist header without reading its items, or
// core.ErrNotFound.
func (s *State) GetPlaylistHeader(ctx context.Context, userID int64, key core.RatingKey) (*core.Playlist, error) {
	id, err := playlistID(key)
	if err != nil {
		return nil, err
	}
	return loadPlaylistHeader(ctx, s.db, userID, id)
}

func loadPlaylistHeader(ctx context.Context, db playlistQuerier, userID, id int64) (*core.Playlist, error) {
	var p core.Playlist
	var smart int
	var upd, added int64
	err := db.QueryRowContext(ctx, `SELECT title, smart, updated_at, smart_uri, guid, summary, added_at, title_sort, poster_tag FROM state_playlists WHERE id=? AND user_id=?`, id, userID).
		Scan(&p.Title, &smart, &upd, &p.SmartURI, &p.GUID, &p.Summary, &added, &p.TitleSort, &p.PosterTag)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p.Key, p.UserID, p.Smart = core.PlaylistKey(id), userID, smart != 0
	p.AddedAt = time.Unix(0, added).UTC()
	if p.GUID == "" {
		p.GUID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("ether:playlist:%d", id))).String()
	}
	if upd > 0 {
		p.UpdatedAt = time.Unix(0, upd).UTC()
	}
	return &p, nil
}

// GetPlaylistHeaders returns headers for the requested playlists owned by the
// user in one query per chunk, without reading state_playlist_items.
func (s *State) GetPlaylistHeaders(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]core.Playlist, error) {
	out := make(map[core.RatingKey]core.Playlist, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	ids := make([]any, 0, len(keys))
	seen := make(map[int64]bool, len(keys))
	for _, key := range keys {
		id, err := playlistID(key)
		if err != nil || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return out, nil
	}
	for chunk := range store.Chunks(ids, 400) {
		args := make([]any, 0, len(chunk)+1)
		args = append(args, userID)
		args = append(args, chunk...)
		rows, err := s.db.QueryContext(ctx, `SELECT id, title, smart, updated_at, smart_uri, guid, summary, added_at, title_sort, poster_tag FROM state_playlists WHERE user_id=? AND id IN (`+store.Placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, upd, added int64
			var smart int
			var p core.Playlist
			if err := rows.Scan(&id, &p.Title, &smart, &upd, &p.SmartURI, &p.GUID, &p.Summary, &added, &p.TitleSort, &p.PosterTag); err != nil {
				rows.Close()
				return nil, err
			}
			p.Key, p.UserID, p.Smart = core.PlaylistKey(id), userID, smart != 0
			p.AddedAt = time.Unix(0, added).UTC()
			if p.GUID == "" {
				p.GUID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("ether:playlist:%d", id))).String()
			}
			if upd > 0 {
				p.UpdatedAt = time.Unix(0, upd).UTC()
			}
			out[p.Key] = p
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Create makes a playlist with the given items in order.
func (s *State) Create(ctx context.Context, userID int64, title string, items []core.RatingKey) (*core.Playlist, error) {
	now := s.now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO state_playlists(user_id, title, smart, updated_at,added_at,guid) VALUES(?,?,0,?,?,?) RETURNING id`,
		userID, title, now.UnixNano(), now.UnixNano(), uuid.NewString()).Scan(&id); err != nil {
		return nil, err
	}
	for i, k := range items {
		if _, err := tx.ExecContext(ctx, `INSERT INTO state_playlist_items(playlist_id, position, rating_key, added_at) VALUES(?,?,?,?)`, id, i, int64(k), now.UnixNano()); err != nil {
			return nil, err
		}
	}
	snapshot, err := s.loadPlaylistFrom(ctx, tx, userID, id)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return snapshot, nil
}

// editPlaylistMembership holds the playlist write lock for the whole edit.
func (s *State) editPlaylistMembership(ctx context.Context, userID int64, key core.RatingKey, edit func(*sql.Tx, int64, int64) error) error {
	id, err := playlistID(key)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().UTC().UnixNano()
	if err := touchPlaylist(ctx, tx, userID, id, now); err != nil {
		return err
	}
	if err := edit(tx, id, now); err != nil {
		return err
	}
	return tx.Commit()
}

type playlistEntry struct {
	id       int64
	position int64
}

func playlistItemsTx(ctx context.Context, tx *sql.Tx, id int64) ([]playlistEntry, error) {
	rows, err := tx.QueryContext(ctx, `SELECT item_id,position FROM state_playlist_items WHERE playlist_id=? ORDER BY position`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []playlistEntry
	for rows.Next() {
		var entry playlistEntry
		if err := rows.Scan(&entry.id, &entry.position); err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// Add appends items to a playlist.
func (s *State) Add(ctx context.Context, userID int64, key core.RatingKey, items []core.RatingKey) error {
	return s.editPlaylistMembership(ctx, userID, key, func(tx *sql.Tx, id, now int64) error {
		return appendPlaylistEntries(ctx, tx, id, items, now)
	})
}

// touchPlaylist bumps the version and serializes membership edits on the same
// playlist before they read any positions.
func touchPlaylist(ctx context.Context, tx *sql.Tx, userID, id, now int64) error {
	res, err := tx.ExecContext(ctx, `UPDATE state_playlists SET updated_at=CASE WHEN updated_at>=? THEN updated_at+1 ELSE ? END WHERE id=? AND user_id=?`, now, now, id, userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return core.ErrNotFound
	}
	return err
}

const playlistPositionGap int64 = 1024

func appendPlaylistEntries(ctx context.Context, tx *sql.Tx, id int64, items []core.RatingKey, now int64) error {
	if len(items) == 0 {
		return nil
	}
	var position int64
	// Keep dense playlists dense on append so paging and shuffle can still
	// seek directly by position. Move allocates gaps when it needs them.
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((
		SELECT position FROM state_playlist_items WHERE playlist_id=? ORDER BY position DESC LIMIT 1),-1)`, id).Scan(&position); err != nil {
		return err
	}
	for chunk := range store.Chunks(items, 200) {
		args := make([]any, 0, 4*len(chunk))
		for _, key := range chunk {
			position++
			args = append(args, id, position, int64(key), now)
		}
		values := strings.Repeat("(?,?,?,?),", len(chunk))
		if _, err := tx.ExecContext(ctx, `INSERT INTO state_playlist_items(playlist_id, position, rating_key, added_at) VALUES`+strings.TrimSuffix(values, ","), args...); err != nil {
			return err
		}
	}
	return nil
}

// Remove deletes the item at itemIndex (0-based).
func (s *State) Remove(ctx context.Context, userID int64, key core.RatingKey, itemIndex int) error {
	return s.editPlaylistMembership(ctx, userID, key, func(tx *sql.Tx, id, _ int64) error {
		if itemIndex >= 0 {
			res, err := tx.ExecContext(ctx, `DELETE FROM state_playlist_items WHERE playlist_id=? AND item_id=(
				SELECT item_id FROM state_playlist_items WHERE playlist_id=? ORDER BY position LIMIT 1 OFFSET ?)`, id, id, itemIndex)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil || n != 0 {
				return err
			}
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_playlist_items WHERE playlist_id=?`, id).Scan(&count); err != nil {
			return err
		}
		return fmt.Errorf("item index %d out of range (len %d)", itemIndex, count)
	})
}

// Move moves the item at from so it lands at index to (both 0-based, to is
// the final position in the resulting list).
func (s *State) Move(ctx context.Context, userID int64, key core.RatingKey, from, to int) error {
	return s.editPlaylistMembership(ctx, userID, key, func(tx *sql.Tx, id, _ int64) error {
		entries, err := playlistItemsTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if from < 0 || from >= len(entries) || to < 0 || to >= len(entries) {
			return fmt.Errorf("move %d -> %d out of range (len %d)", from, to, len(entries))
		}
		if from == to {
			return nil
		}
		entry := entries[from]
		entries = slices.Insert(slices.Delete(entries, from, from+1), to, entry)
		return placePlaylistEntry(ctx, tx, id, entries, to)
	})
}

// placePlaylistEntry receives the desired order. Every entry except the moved
// item still has a position consistent with that order.
func placePlaylistEntry(ctx context.Context, tx *sql.Tx, id int64, entries []playlistEntry, to int) error {
	entry := entries[to]
	var position int64
	switch {
	case len(entries) == 1:
		return nil
	case to == 0:
		position = entries[1].position - playlistPositionGap
	case to == len(entries)-1:
		position = entries[to-1].position + playlistPositionGap
	default:
		left, right := entries[to-1].position, entries[to+1].position
		if left < entry.position && entry.position < right {
			return nil
		}
		if right-left == 1 {
			return rebalancePlaylistPositions(ctx, tx, id, entry.id, right, min(entries[0].position, entry.position, 0))
		}
		position = left + (right-left)/2
	}
	if _, err := tx.ExecContext(ctx, `UPDATE state_playlist_items SET position=? WHERE playlist_id=? AND item_id=?`, position, id, entry.id); err != nil {
		return err
	}
	return nil
}

// When adjacent positions leave no room, rank the desired order in SQL.
// Stage the ranks below the existing positions so both updates can satisfy the
// unique position constraint regardless of which order the database updates rows.
func rebalancePlaylistPositions(ctx context.Context, tx *sql.Tx, id, movedID, right, base int64) error {
	if _, err := tx.ExecContext(ctx, `WITH ranked AS (
		SELECT item_id, ROW_NUMBER() OVER (ORDER BY
			CASE WHEN item_id=? THEN CAST(? AS BIGINT) ELSE position END,
			CASE WHEN item_id=? THEN 0 ELSE 1 END) AS ordinal
		FROM state_playlist_items WHERE playlist_id=?
	) UPDATE state_playlist_items AS item
	SET position=CAST(? AS BIGINT)-ranked.ordinal*CAST(? AS BIGINT)
	FROM ranked WHERE item.playlist_id=? AND item.item_id=ranked.item_id`,
		movedID, right, movedID, id, base, playlistPositionGap, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE state_playlist_items SET position=?-position WHERE playlist_id=?`, base, id)
	return err
}

func removePlaylistEntries(ctx context.Context, tx *sql.Tx, id int64, m core.PlaylistMutation) (int, error) {
	ids := make(map[int64]struct{}, len(m.ItemIDs)+1)
	for _, itemID := range m.ItemIDs {
		ids[itemID] = struct{}{}
	}
	if m.ItemID != 0 {
		ids[m.ItemID] = struct{}{}
	}
	if len(ids) == 0 {
		return 0, core.ErrNotFound
	}
	args := make([]any, 0, len(ids))
	for itemID := range ids {
		args = append(args, itemID)
	}
	for chunk := range store.Chunks(args, 400) {
		res, err := tx.ExecContext(ctx, `DELETE FROM state_playlist_items WHERE playlist_id=? AND item_id IN (`+
			store.Placeholders(len(chunk))+`)`, append([]any{id}, chunk...)...)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n != int64(len(chunk)) {
			return 0, core.ErrNotFound
		}
	}
	return len(ids), nil
}

// Delete removes a playlist. Deleting another user's playlist is ErrNotFound.
func (s *State) Delete(ctx context.Context, userID int64, key core.RatingKey) error {
	id, err := playlistID(key)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM state_playlists WHERE id=? AND user_id=?`, id, userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return core.ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM state_playlist_items WHERE playlist_id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// playlistsView adapts State to core.Playlists. core.State.Get and
// core.Playlists.Get have different signatures, so one Go type cannot
// implement both interfaces directly; State implements core.State and
// Playlists() returns the core.Playlists view of the same store.
type playlistsView struct{ s *State }

func (v playlistsView) List(ctx context.Context, userID int64) ([]core.Playlist, error) {
	return v.s.List(ctx, userID)
}
func (v playlistsView) ListHeaders(ctx context.Context, userID int64) ([]core.Playlist, error) {
	return v.s.ListHeaders(ctx, userID)
}
func (v playlistsView) LoadPlaylistMembers(ctx context.Context, userID int64, headers []core.Playlist) ([]core.Playlist, error) {
	return v.s.LoadPlaylistMembers(ctx, userID, headers)
}

// ListTitleMembership reads every owned header and only entries matching the
// exact title. The occurrence index preserves duplicate entry IDs and order.
func (v playlistsView) ListTitleMembership(ctx context.Context, userID int64, title core.RatingKey) ([]core.Playlist, error) {
	headers, err := v.s.ListHeaders(ctx, userID)
	if err != nil {
		return nil, err
	}
	return v.s.loadPlaylistMembers(ctx, userID, headers, title)
}

func (v playlistsView) GetHeader(ctx context.Context, userID int64, key core.RatingKey) (*core.Playlist, error) {
	return v.s.GetPlaylistHeader(ctx, userID, key)
}
func (v playlistsView) GetHeaders(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]core.Playlist, error) {
	return v.s.GetPlaylistHeaders(ctx, userID, keys)
}

// ShuffleQueueWindow reads one seeded page over the entire stored order.
func (v playlistsView) ShuffleQueueWindow(ctx context.Context, userID int64, key, start core.RatingKey, seed uint64, limit int) (*core.Playlist, []int, int, error) {
	id, err := playlistID(key)
	if err != nil {
		return nil, nil, 0, err
	}
	tx, err := beginPlaylistQueueRead(ctx, v.s.db)
	if err != nil {
		return nil, nil, 0, err
	}
	defer tx.Rollback()
	pl, err := loadPlaylistHeader(ctx, tx, userID, id)
	if err != nil || pl.SmartURI != "" {
		return pl, nil, 0, err
	}
	var total, first, last int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(position),0), COALESCE(MAX(position),0)
		FROM state_playlist_items WHERE playlist_id=?`, id).Scan(&total, &first, &last); err != nil {
		return nil, nil, 0, err
	}
	dense := last-first == total-1
	selected := -1
	if start != 0 {
		var position int
		err := tx.QueryRowContext(ctx, `SELECT position FROM state_playlist_items
			WHERE playlist_id=? AND rating_key=? ORDER BY position LIMIT 1`, id, start).Scan(&position)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, 0, core.ErrNotFound
		}
		if err != nil {
			return nil, nil, 0, err
		}
		selected = position - first
		if !dense {
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_playlist_items
				WHERE playlist_id=? AND position<?`, id, position).Scan(&selected); err != nil {
				return nil, nil, 0, err
			}
		}
	}
	order := core.PlaylistShufflePage(total, seed, selected, 0, limit)
	if len(order) == 0 {
		return pl, order, 0, nil
	}
	args := make([]any, 1, len(order)+1)
	args[0] = id
	query := `SELECT position, rating_key FROM state_playlist_items WHERE playlist_id=? AND position IN (`
	base := first
	if !dense {
		// With sparse positions, derive ordinals within this playlist.
		query = `SELECT ordinal, rating_key FROM (
			SELECT ROW_NUMBER() OVER (ORDER BY position)-1 AS ordinal, rating_key
			FROM state_playlist_items WHERE playlist_id=?) AS members WHERE ordinal IN (`
		base = 0
	}
	for _, ordinal := range order {
		args = append(args, ordinal+base)
	}
	rows, err := tx.QueryContext(ctx, query+store.Placeholders(len(order))+`)`, args...)
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()
	byOrdinal := make(map[int]core.RatingKey, len(order))
	for rows.Next() {
		var position int
		var item core.RatingKey
		if err := rows.Scan(&position, &item); err != nil {
			return nil, nil, 0, err
		}
		byOrdinal[position-base] = item
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, err
	}
	pl.Items = make([]core.RatingKey, len(order))
	for i, ordinal := range order {
		pl.Items[i] = byOrdinal[ordinal]
	}
	return pl, order, total - len(order), nil
}

func beginPlaylistQueueRead(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	options := &sql.TxOptions{ReadOnly: true}
	if store.DialectOf(db) == store.Postgres {
		options.Isolation = sql.LevelRepeatableRead
	}
	return db.BeginTx(ctx, options)
}

// QueueWindow takes the bounded window of a stored playlist in one snapshot.
// Positions can have gaps, so selection and offsets are based on row order.
func (v playlistsView) QueueWindow(ctx context.Context, userID int64, key, start core.RatingKey, limit int) (playlist *core.Playlist, before, after int, err error) {
	id, err := playlistID(key)
	if err != nil {
		return nil, 0, 0, err
	}
	tx, err := beginPlaylistQueueRead(ctx, v.s.db)
	if err != nil {
		return nil, 0, 0, err
	}
	defer tx.Rollback()
	playlist, err = loadPlaylistHeader(ctx, tx, userID, id)
	if err != nil || playlist.SmartURI != "" {
		return playlist, 0, 0, err
	}
	var total int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_playlist_items WHERE playlist_id=?`, id).Scan(&total); err != nil {
		return nil, 0, 0, err
	}
	var index int
	if start != 0 {
		var position int64
		err = tx.QueryRowContext(ctx, `SELECT position FROM state_playlist_items WHERE playlist_id=? AND rating_key=? ORDER BY position LIMIT 1`, id, start).Scan(&position)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, 0, core.ErrNotFound
		}
		if err != nil {
			return nil, 0, 0, err
		}
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_playlist_items WHERE playlist_id=? AND position<?`, id, position).Scan(&index); err != nil {
			return nil, 0, 0, err
		}
	}
	before = max(0, min(index-limit/2, total-limit))
	rows, err := tx.QueryContext(ctx, `SELECT rating_key FROM state_playlist_items WHERE playlist_id=? ORDER BY position LIMIT ? OFFSET ?`, id, limit, before)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var item core.RatingKey
		if err = rows.Scan(&item); err != nil {
			return nil, 0, 0, err
		}
		playlist.Items = append(playlist.Items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, 0, 0, err
	}
	return playlist, before, total - before - len(playlist.Items), nil
}

// PlaylistArtworkHeads returns the first ordered member keys for each owned
// playlist in the artwork page; an empty playlist still has a map entry.
func (v playlistsView) PlaylistArtworkHeads(ctx context.Context, userID int64, keys []core.RatingKey, limit int) (map[core.RatingKey][]core.RatingKey, error) {
	out := make(map[core.RatingKey][]core.RatingKey, len(keys))
	aggregate := "json_group_array(rating_key)"
	if store.DialectOf(v.s.db) == store.Postgres {
		aggregate = "CAST(json_agg(rating_key ORDER BY position) AS TEXT)"
	}
	for part := range store.Chunks(keys, 400) {
		args := []any{limit, userID}
		for _, key := range part {
			id, err := playlistID(key)
			if err != nil {
				return nil, err
			}
			args = append(args, id)
		}
		rows, err := v.s.db.QueryContext(ctx, `SELECT p.id, COALESCE((SELECT `+aggregate+` FROM (
			SELECT i.rating_key,i.position FROM state_playlist_items i WHERE i.playlist_id=p.id ORDER BY i.position LIMIT ?
		) AS head), '[]') FROM state_playlists p WHERE p.user_id=? AND p.id IN (`+store.Placeholders(len(part))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var payload string
			if err := rows.Scan(&id, &payload); err != nil {
				rows.Close()
				return nil, err
			}
			var members []core.RatingKey
			if err := json.Unmarshal([]byte(payload), &members); err != nil {
				rows.Close()
				return nil, err
			}
			out[core.PlaylistKey(id)] = members
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// PlaylistItemKeys reads one ordered window for artwork selection (all remaining keys when limit <= 0).
func (v playlistsView) PlaylistItemKeys(ctx context.Context, userID int64, key core.RatingKey, offset, limit int) ([]core.RatingKey, error) {
	id, err := playlistID(key)
	if err != nil {
		return nil, err
	}
	rows, err := v.s.queryWindow(ctx, `SELECT i.rating_key
		FROM state_playlist_items i JOIN state_playlists p ON p.id=i.playlist_id
		WHERE i.playlist_id=? AND p.user_id=? ORDER BY i.position`, []any{id, userID}, offset, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var k core.RatingKey
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

func (v playlistsView) Get(ctx context.Context, userID int64, key core.RatingKey) (*core.Playlist, error) {
	return v.s.GetPlaylist(ctx, userID, key)
}
func (v playlistsView) Create(ctx context.Context, userID int64, title string, items []core.RatingKey) (*core.Playlist, error) {
	return v.s.Create(ctx, userID, title, items)
}
func (v playlistsView) CreateSmartPlaylist(ctx context.Context, userID int64, title, uri string) (*core.Playlist, error) {
	tx, err := v.s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO state_playlists(user_id,title,smart,updated_at,smart_uri,added_at,guid) VALUES(?,?,1,?,?,?,?) RETURNING id`, userID, title, v.s.now().UTC().UnixNano(), uri, v.s.now().UTC().UnixNano(), uuid.NewString()).Scan(&id)
	if err != nil {
		return nil, err
	}
	snapshot, err := v.s.loadPlaylistFrom(ctx, tx, userID, id)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return snapshot, nil
}
func (v playlistsView) Add(ctx context.Context, userID int64, key core.RatingKey, items []core.RatingKey) error {
	return v.s.Add(ctx, userID, key, items)
}
func (v playlistsView) Remove(ctx context.Context, userID int64, key core.RatingKey, itemIndex int) error {
	return v.s.Remove(ctx, userID, key, itemIndex)
}
func (v playlistsView) Move(ctx context.Context, userID int64, key core.RatingKey, from, to int) error {
	return v.s.Move(ctx, userID, key, from, to)
}
func (v playlistsView) Delete(ctx context.Context, userID int64, key core.RatingKey) error {
	return v.s.Delete(ctx, userID, key)
}

var _ core.Playlists = playlistsView{}

// Playlists returns s as a core.Playlists.
func (s *State) Playlists() core.Playlists { return playlistsView{s} }

func (v playlistsView) EditPlaylist(ctx context.Context, userID int64, key core.RatingKey, edit core.PlaylistEdit) (*core.Playlist, error) {
	id, err := playlistID(key)
	if err != nil {
		return nil, err
	}
	tx, err := v.s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE state_playlists SET title=COALESCE(?,title),title_sort=COALESCE(?,title_sort),summary=COALESCE(?,summary),smart_uri=COALESCE(?,smart_uri),updated_at=? WHERE id=? AND user_id=?`, edit.Title, edit.TitleSort, edit.Summary, edit.SmartURI, v.s.now().UTC().UnixNano(), id, userID)
	if err != nil {
		return nil, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, core.ErrNotFound
	}
	snapshot, err := v.s.loadPlaylistFrom(ctx, tx, userID, id)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return snapshot, nil
}

// MutatePlaylist serializes the mutation and captures the response before releasing
// the row lock, including stable identity lookup under that lock.
func (v playlistsView) MutatePlaylist(ctx context.Context, userID int64, key core.RatingKey, m core.PlaylistMutation) (*core.Playlist, int, error) {
	id, err := playlistID(key)
	if err != nil {
		return nil, 0, err
	}
	tx, err := v.s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	now := v.s.now().UTC().UnixNano()
	if err := touchPlaylist(ctx, tx, userID, id, now); err != nil {
		return nil, 0, err
	}
	pl, err := loadPlaylistHeader(ctx, tx, userID, id)
	if err != nil {
		return nil, 0, err
	}
	if pl.Smart {
		return nil, 0, fmt.Errorf("immutable smart membership")
	}
	changed, err := applyPlaylistEdit(ctx, tx, id, now, m)
	if err != nil {
		return nil, 0, err
	}
	if m.SkipSnapshot {
		pl = nil
	} else if err := v.s.loadPlaylistEntries(ctx, tx, pl); err != nil {
		return nil, 0, err
	}
	if err = tx.Commit(); err != nil {
		return nil, 0, err
	}
	return pl, changed, nil
}

func applyPlaylistEdit(ctx context.Context, tx *sql.Tx, id, now int64, m core.PlaylistMutation) (int, error) {
	switch m.Operation {
	case "add":
		if m.MaxItems > 0 && len(m.Items) > 0 {
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_playlist_items WHERE playlist_id=?`, id).Scan(&count); err != nil {
				return 0, err
			}
			if len(m.Items) > m.MaxItems-count {
				return 0, core.ErrPlaylistTooLarge
			}
		}
		return len(m.Items), appendPlaylistEntries(ctx, tx, id, m.Items, now)
	case "clear":
		_, err := tx.ExecContext(ctx, `DELETE FROM state_playlist_items WHERE playlist_id=?`, id)
		return 0, err
	case "remove":
		return removePlaylistEntries(ctx, tx, id, m)
	case "move":
		entries, err := playlistItemsTx(ctx, tx, id)
		if err != nil {
			return 0, err
		}
		match := func(e playlistEntry) bool { return e.id == m.ItemID }
		from := slices.IndexFunc(entries, match)
		entries, _, err = core.ApplyPlaylistMutation(entries, m,
			func(e playlistEntry) int64 { return e.id }, nil)
		if err != nil {
			return 0, err
		}
		to := slices.IndexFunc(entries, match)
		if from == to {
			return 0, nil
		}
		return 0, placePlaylistEntry(ctx, tx, id, entries, to)
	default:
		return 0, fmt.Errorf("unsupported playlist operation")
	}
}
