package localmedia

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// EpisodeSidecarTarget identifies the series and episode for a local subtitle lookup.
type EpisodeSidecarTarget struct {
	Identity        TitleIdentity
	Season, Episode int
}

// EpisodeSidecarPage reads sidecars for the listed episodes in bounded batches.
// Each branch uses the same identity indexes and file admission as LocalReleases.
func (s *Service) EpisodeSidecarPage(ctx context.Context, targets []EpisodeSidecarTarget) (map[EpisodeSidecarTarget][]core.StreamInfo, error) {
	out := make(map[EpisodeSidecarTarget][]core.StreamInfo, len(targets))
	allowed, restricted := s.effectiveAllowedLibraries(ctx, "episode")
	for batch := range slices.Chunk(targets, 80) {
		if err := s.readEpisodeSidecarBatch(ctx, batch, allowed, restricted, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// readEpisodeSidecarBatch reads one batch with fixed SQL text: the targets
// travel as one JSON argument, so the statement does not change with the
// number of episodes or the identifiers each one carries.
func (s *Service) readEpisodeSidecarBatch(ctx context.Context, batch []EpisodeSidecarTarget, allowed []core.LibraryID, restricted bool, out map[EpisodeSidecarTarget][]core.StreamInfo) error {
	type target struct {
		Slot    int    `json:"slot"`
		Key     int64  `json:"title_key"`
		TMDB    int64  `json:"tmdb"`
		IMDB    string `json:"imdb"`
		TVDB    int64  `json:"tvdb"`
		AniDB   int64  `json:"anidb"`
		Season  int    `json:"season"`
		Episode int    `json:"episode"`
	}
	targets := make([]target, 0, len(batch))
	for i, t := range batch {
		out[t] = nil
		id := t.Identity
		if id.Key == 0 && id.TMDB == 0 && id.IMDB == "" && id.TVDB == 0 && id.AniDB == 0 {
			continue
		}
		targets = append(targets, target{i, int64(id.Key), id.TMDB, id.IMDB, id.TVDB, id.AniDB, t.Season, t.Episode})
	}
	if len(targets) == 0 || restricted && len(allowed) == 0 {
		return nil
	}
	encoded, err := json.Marshal(targets)
	if err != nil {
		return err
	}
	libraries, err := json.Marshal(append([]core.LibraryID{}, allowed...))
	if err != nil {
		return err
	}
	postgres := store.DialectOf(s.db) == store.Postgres
	requested := `SELECT json_extract(value,'$.slot'), json_extract(value,'$.title_key'), json_extract(value,'$.tmdb'),
		json_extract(value,'$.imdb'), json_extract(value,'$.tvdb'), json_extract(value,'$.anidb'),
		json_extract(value,'$.season'), json_extract(value,'$.episode') FROM json_each(?)`
	librarySet := `SELECT value FROM json_each(?)`
	unrestricted := `NOT ?`
	if postgres {
		requested = `SELECT * FROM json_to_recordset(CAST(? AS JSON)) AS target(slot INTEGER,title_key BIGINT,tmdb BIGINT,
			imdb TEXT,tvdb BIGINT,anidb BIGINT,season INTEGER,episode INTEGER)`
		librarySet = `SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))`
		// The store's PostgreSQL driver binds Go booleans as integer flags.
		unrestricted = `?=0`
	}
	var matches []string
	for _, column := range []string{"title_key", "tmdb", "imdb", "tvdb", "anidb"} {
		nonzero := "<>0"
		if column == "imdb" {
			nonzero = "<>''"
		}
		where := ` WHERE f.match_state='matched' AND f.` + column + nonzero + ` AND f.` + column + `=w.` + column
		branch := `SELECT w.slot,f.id FROM requested w CROSS JOIN local_files f INDEXED BY local_files_` + column + where
		if postgres {
			branch = `SELECT w.slot,hit.id FROM requested w CROSS JOIN LATERAL (SELECT f.id FROM local_files f` + where + ` OFFSET 0) hit`
		}
		matches = append(matches, branch)
	}
	q := `WITH requested(slot,title_key,tmdb,imdb,tvdb,anidb,season,episode) AS MATERIALIZED (` + requested + `),
		matches(slot,id) AS MATERIALIZED (` + strings.Join(matches, ` UNION `) + `)
		SELECT m.slot AS episode_index, f.id, f.size, sc.relpath, sc.language, sc.forced, sc.sdh, sc.is_default, i.sidecar_id
		FROM matches m
		JOIN requested w ON w.slot=m.slot
		JOIN local_files f ON f.id=m.id
		JOIN local_roots r ON r.id=f.root_id` + RootNodeJoinSQL + `
		JOIN local_sidecars sc ON sc.file_id=f.id
		JOIN local_sidecar_ids i ON i.file_id=sc.file_id AND i.relpath=sc.relpath
		WHERE ` + RootOnlineSQL + `<>0 AND f.match_state='matched' AND f.missing_since=0 AND f.unreadable=0 AND (f.size>0 OR f.kind=?)
		AND f.kind IN (?, ?, ?) AND f.match_kind='episode'
		AND (` + unrestricted + ` OR r.library_id IN (` + librarySet + `))
		AND EXISTS (SELECT 1 FROM local_file_episodes e WHERE e.file_id=f.id AND e.season=w.season AND e.episode=w.episode)
		ORDER BY episode_index, f.size DESC, f.id, sc.relpath`
	rows, err := s.db.QueryContext(ctx, q, string(encoded), s.nodeID, int(KindDisc), int(KindVideo), int(KindDisc), int(KindStrm),
		restricted, string(libraries))
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var episode, forced, sdh, def, id int
		var fileID, size int64
		var sc Sidecar
		if err := rows.Scan(&episode, &fileID, &size, &sc.RelPath, &sc.Language, &forced, &sdh, &def, &id); err != nil {
			return err
		}
		sc.Forced, sc.SDH, sc.Default = forced != 0, sdh != 0, def != 0
		if stream, ok := textSidecarStream(fileID, id, sc); ok {
			target := batch[episode]
			out[target] = append(out[target], stream)
		}
	}
	return rows.Err()
}
