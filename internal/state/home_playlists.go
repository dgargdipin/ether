package state

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var playlistKeyBase = int64(core.PlaylistKey(0))
var playlistKeyUpper = playlistKeyBase + 1_000_000_000_000_000

const playlistAdded = "COALESCE(NULLIF(p.added_at,0),p.updated_at)"

func init() {
	const component = "state_playlist_home"
	store.RegisterAfter(component, "state")
	store.Register(component, 1, fmt.Sprintf(`
CREATE INDEX IF NOT EXISTS state_playlist_home_added ON state_playlists(user_id,
 (COALESCE(NULLIF(added_at,0),updated_at)) DESC,updated_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS state_playlist_membership_probe ON state_playlist_items(playlist_id,rating_key);
CREATE INDEX IF NOT EXISTS state_playlist_watch_recency ON state_watch(user_id,last_viewed_at DESC,rating_key DESC)
 WHERE rating_key>%d AND rating_key<%d;
`, playlistKeyBase, playlistKeyUpper))
}

// HomePlaylistCards reads the indexed Home summaries for a viewer.
func (s *State) HomePlaylistCards(ctx context.Context, userID int64, section int, library core.LibraryID, media core.MediaType, membership string, membershipArgs []any, limit int) ([]core.HomePlaylistCard, error) {
	return (playlistsView{s}).HomePlaylistCards(ctx, userID, section, library, media, membership, membershipArgs, limit)
}

func (v playlistsView) HomePlaylistCards(ctx context.Context, userID int64, section int, library core.LibraryID, media core.MediaType, membership string, membershipArgs []any, limit int) ([]core.HomePlaylistCard, error) {
	db := v.s.db
	const order = `p.recency DESC,p.updated_at DESC,p.id DESC`
	const pluginJoin = ` LEFT JOIN plugin_item_parts part ON part.seq=i.rating_key-CAST(? AS BIGINT)
 LEFT JOIN plugin_items pi ON pi.seq=i.rating_key-CAST(? AS BIGINT) OR pi.item_ref=part.item_ref`
	sectionFilter := ""
	args := []any{userID}
	if section != 0 {
		path := "/library/sections/" + strconv.Itoa(section) + "/%"
		mediaFilter := "0=1"
		switch media {
		case core.TypeMovie:
			mediaFilter = store.RatingKeyKindSQL("i.rating_key") + "=" + strconv.Itoa(int(core.KindMovie))
		case core.TypeShow:
			mediaFilter = store.RatingKeyKindSQL("i.rating_key") + " IN (" + fmt.Sprintf("%d,%d,%d", core.KindShow, core.KindSeason, core.KindEpisode) + ")"
		}
		if library == 0 {
			library = core.LibraryID(section)
		}
		var lookup string
		if membership != "" {
			show := store.CatalogShowKeySQL("i.rating_key", "allocated.show_key")
			key := "i.rating_key"
			if media == core.TypeShow {
				key = "COALESCE(" + show + ",i.rating_key)"
				lookup = " LEFT JOIN catalog_allocated_child allocated ON allocated.key=i.rating_key"
			}
			mediaFilter = "EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=" + key + " AND (" + membership + "))"
		} else if !core.IsBuiltinLibrary(library) {
			lookup = " LEFT JOIN catalog_titles t ON t.key=i.rating_key"
			mediaFilter = "t.manual_library=" + strconv.FormatInt(int64(library), 10)
		}
		// A manual playlist shows in a section when it is empty or holds an
		// entry of the section. Both probes read the playlist's first
		// qualifying entry in position order rather than as EXISTS: PostgreSQL
		// costs an EXISTS by its first row, so when few playlists hold many
		// entries it reads state_playlist_items whole (and an empty playlist's
		// NOT EXISTS reads every row). Ordered by position, only the
		// (playlist_id,position) key serves the probe without sorting the
		// table, at any size and on both engines. position is NOT NULL, so
		// IS NULL means no such entry.
		sectionFilter = ` AND (p.smart_uri LIKE ? OR p.smart_uri LIKE ? OR
  (p.smart_uri='' AND ((SELECT i.position FROM state_playlist_items i WHERE i.playlist_id=p.id ORDER BY i.position LIMIT 1) IS NULL
  OR (SELECT i.position FROM state_playlist_items i` + lookup + pluginJoin + `
      WHERE i.playlist_id=p.id AND (pi.library_id=? OR (pi.seq IS NULL AND (` + mediaFilter + `))) ORDER BY i.position LIMIT 1) IS NOT NULL)))`
		args = append(args, path, "%"+path, core.PluginKeyOffset, core.PluginKeyOffset, library)
		args = append(args, membershipArgs...)
	}
	viewedArgs := append([]any{userID}, args...)
	viewedArgs = append(viewedArgs, limit)
	pageArgs := append(append([]any(nil), args...), limit)
	pageArgs = append(pageArgs, viewedArgs...)
	pageArgs = append(pageArgs, limit, core.PluginKeyOffset, core.PluginKeyOffset)
	base := strconv.FormatInt(playlistKeyBase, 10)
	upper := strconv.FormatInt(playlistKeyUpper, 10)
	// SQLite's CROSS JOIN keeps the page on the outside of the member loop.
	// PostgreSQL can reorder that join and scan the whole member table. Keep
	// the member lookup correlated to each page ID with OFFSET 0, and use
	// position order so the (playlist_id, position) index can serve it.
	membersFrom := `page p CROSS JOIN state_playlist_items i`
	membersWhere := ` WHERE i.playlist_id=p.id`
	if store.DialectOf(db) == store.Postgres {
		membersFrom = `page p CROSS JOIN LATERAL (
  SELECT item_id,rating_key FROM state_playlist_items
  WHERE playlist_id=p.id ORDER BY position OFFSET 0
 ) i`
		membersWhere = ""
	}
	query := `WITH additions AS (
 SELECT p.*,` + playlistAdded + ` AS recency FROM state_playlists p WHERE p.user_id=?` + sectionFilter + `
 AND NOT EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=p.user_id AND w.rating_key=` + base + `+p.id)
 ORDER BY ` + playlistAdded + ` DESC,p.updated_at DESC,p.id DESC LIMIT ?
 ), viewed AS (
 SELECT p.*,w.last_viewed_at AS recency FROM state_watch w JOIN state_playlists p ON p.id=w.rating_key-` + base + `
 WHERE w.user_id=? AND w.rating_key>` + base + ` AND w.rating_key<` + upper + ` AND p.user_id=?` + sectionFilter + `
 ORDER BY w.last_viewed_at DESC,p.updated_at DESC,p.id DESC LIMIT ?
 ), page AS (
 SELECT p.* FROM (SELECT * FROM additions UNION ALL SELECT * FROM viewed) p ORDER BY ` + order + ` LIMIT ?
 ), summaries AS (
 SELECT p.id,COUNT(i.item_id) AS members,COALESCE(SUM(COALESCE(t.runtime_sec,part.duration_sec,(SELECT MAX(f.v_int) FROM plugin_item_fields f WHERE f.item_ref=pi.item_ref AND f.field IN ('duration','runtime','length')),0)),0) AS runtime,
  SUM(CASE WHEN part.seq IS NOT NULL OR pi.level IN ('track','part') THEN 1 ELSE 0 END) AS tracks,
  SUM(CASE WHEN part.seq IS NULL AND (pi.seq IS NULL OR pi.level NOT IN ('track','part')) THEN 1 ELSE 0 END) AS other
 FROM ` + membersFrom + `
 LEFT JOIN catalog_titles t ON t.key=i.rating_key` + pluginJoin + membersWhere + ` GROUP BY p.id
 )
 SELECT p.id,p.title,p.smart,p.updated_at,p.smart_uri,p.guid,p.summary,p.added_at,p.title_sort,p.poster_tag,
 COALESCE(s.members,0),CAST(ROUND(COALESCE(s.runtime,0)*1000) AS BIGINT),COALESCE(s.tracks>0 AND s.other=0,FALSE)
 FROM page p LEFT JOIN summaries s ON s.id=p.id ORDER BY ` + order
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, db), query, pageArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []core.HomePlaylistCard
	for rows.Next() {
		var id, updated, added int64
		var smart int
		var card core.HomePlaylistCard
		p := &card.Playlist
		if err := rows.Scan(&id, &p.Title, &smart, &updated, &p.SmartURI, &p.GUID, &p.Summary, &added, &p.TitleSort, &p.PosterTag, &card.Count, &card.Duration, &card.Audio); err != nil {
			return nil, err
		}
		p.Key, p.UserID, p.Smart = core.PlaylistKey(id), userID, smart != 0
		if updated > 0 {
			p.UpdatedAt = time.Unix(0, updated).UTC()
		}
		if added > 0 {
			p.AddedAt = time.Unix(0, added).UTC()
		}
		if p.GUID == "" {
			p.GUID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("ether:playlist:%d", id))).String()
		}
		result = append(result, card)
	}
	return result, rows.Err()
}
