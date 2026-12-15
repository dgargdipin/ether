package localmedia

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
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

func (s *Service) readEpisodeSidecarBatch(ctx context.Context, batch []EpisodeSidecarTarget, allowed []core.LibraryID, restricted bool, out map[EpisodeSidecarTarget][]core.StreamInfo) error {
	var queries []string
	var args []any
	for i, target := range batch {
		out[target] = nil
		cte, identityArgs, ok := identityMatchCTE(target.Identity)
		if !ok || (restricted && len(allowed) == 0) {
			continue
		}
		q := cte + `SELECT ` + strconv.Itoa(i) + ` AS episode_index, f.id, f.size, sc.relpath, sc.language, sc.forced, sc.sdh, sc.is_default, i.sidecar_id
			FROM matches m
			JOIN local_files f ON f.id=m.id
			JOIN local_roots r ON r.id=f.root_id` + RootNodeJoinSQL + `
			JOIN local_sidecars sc ON sc.file_id=f.id
			JOIN local_sidecar_ids i ON i.file_id=sc.file_id AND i.relpath=sc.relpath
			WHERE ` + RootOnlineSQL + `<>0 AND f.match_state='matched' AND f.missing_since=0 AND f.unreadable=0 AND (f.size>0 OR f.kind=?)
			AND f.kind IN (?, ?, ?) AND f.match_kind='episode'
			AND EXISTS (SELECT 1 FROM local_file_episodes e WHERE e.file_id=f.id AND e.season=? AND e.episode=?)`
		args = append(args, identityArgs...)
		args = append(args, s.nodeID, int(KindDisc), int(KindVideo), int(KindDisc), int(KindStrm), target.Season, target.Episode)
		if restricted {
			q += ` AND r.library_id IN (` + personalPlaceholders(len(allowed)) + `)`
			for _, library := range allowed {
				args = append(args, int64(library))
			}
		}
		queries = append(queries, `SELECT * FROM (`+q+`) AS matched`)
	}
	if len(queries) == 0 {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, strings.Join(queries, " UNION ALL ")+`
		ORDER BY episode_index, size DESC, id, relpath`, args...)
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
