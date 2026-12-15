package catalog

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia/rootsql"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog", 92, `CREATE INDEX catalog_release_evidence_resolution ON catalog_release_evidence(policy,height,verified_until,rating_key) WHERE height>0;`)
}

// Recorded release heights carry nominal dimensions. The bounds also admit
// estimates between the common release heights without admitting zero.
var releaseResolutionBounds = map[int][2]int{
	240:  {1, 400},
	480:  {400, 560},
	576:  {560, 700},
	720:  {700, 1000},
	1080: {1000, 1200},
	1440: {1200, 1800},
	2160: {1800, 4320},
	4320: {4320, 0},
}

func (c *Catalog) playableResolutionSQL(alias string, f core.Filter) (string, []any) {
	if len(f.PlayableResolutions) == 0 && len(f.ExcludePlayableResolutions) == 0 {
		return "", nil
	}
	var predicates []string
	var args []any
	add := func(tiers []int, negate bool) {
		keys, values := c.playableResolutionKeys(tiers, f)
		op := " IN "
		if negate {
			op = " NOT IN "
		}
		predicates = append(predicates, alias+".key"+op+"("+keys+")")
		args = append(args, values...)
	}
	// A negative filter still requires at least one known playable version.
	// A version with no recorded resolution is unknown in either direction.
	add(f.PlayableResolutions, false)
	if len(f.ExcludePlayableResolutions) > 0 {
		add(f.ExcludePlayableResolutions, true)
	}
	return strings.Join(predicates, " AND "), args
}

func (c *Catalog) playableResolutionKeys(tiers []int, f core.Filter) (string, []any) {
	if libraryID, ok := parseLocalLibrarySource(localLibrarySource(f)); ok {
		return c.localPlayableResolutionKeys(f.Type, tiers, libraryID)
	}
	from, key := " FROM catalog_release_evidence ev", "ev.rating_key"
	switch f.Type {
	case core.TypeShow:
		key = "e.show_key"
		from += " JOIN catalog_titles e ON e.key=ev.rating_key AND e.type='episode' AND e.adult=0"
	case core.TypeSeason:
		key = "s.key"
		from += " JOIN catalog_titles e ON e.key=ev.rating_key AND e.type='episode' AND e.adult=0" +
			" JOIN catalog_titles s ON s.show_key=e.show_key AND s.season=e.season AND s.type='season'"
	}
	evidence := "SELECT " + key + from + " WHERE ev.policy=? AND ev.height>0 AND ev.verified_until>?"
	policy, now := c.evidencePolicy(), c.now().Unix()
	if len(tiers) == 0 {
		return evidence, []any{policy, now}
	}
	var queries []string
	var args []any
	for _, tier := range tiers {
		bounds, ok := releaseResolutionBounds[tier]
		if !ok {
			continue
		}
		query := evidence + " AND ev.height>=?"
		args = append(args, policy, now, bounds[0])
		if bounds[1] != 0 {
			query += " AND ev.height<?"
			args = append(args, bounds[1])
		}
		queries = append(queries, query)
	}
	if len(queries) == 0 {
		return "SELECT NULL WHERE 1=0", nil
	}
	return strings.Join(queries, " UNION ALL "), args
}

// The local library already defines the access scope. Read only eligible files
// with a recorded tier and map their stored episode coordinates to title keys.
func (c *Catalog) localPlayableResolutionKeys(typ core.MediaType, tiers []int, libraryID int64) (string, []any) {
	columns, join, matchKind := "lf.title_key", "", "movie"
	switch typ {
	case core.TypeEpisode, core.TypeSeason:
		columns, matchKind = "child.key", "episode"
		join = " JOIN local_file_episodes ep ON ep.file_id=lf.id" +
			" JOIN catalog_titles child ON child.show_key=lf.title_key AND child.season=ep.season"
		if typ == core.TypeEpisode {
			join += " AND child.type='episode' AND child.episode=ep.episode"
		} else {
			join += " AND child.type='season'"
		}
	case core.TypeShow:
		matchKind = "episode"
	}
	keys := "SELECT " + columns + " FROM local_files lf JOIN local_roots r ON r.id=lf.root_id" + rootsql.NodeJoin + join +
		" WHERE r.library_id=? AND " + rootsql.Online + "<>0 AND lf.match_state='matched' AND lf.title_key<>0" +
		" AND lf.video_resolution>0 AND lf.missing_since=0 AND lf.unreadable=0 AND lf.extra_type=''" +
		" AND lf.match_kind=? AND (lf.size>0 OR lf.kind=5) AND lf.kind IN (1,5,6)"
	args := []any{c.localMediaNodeID, libraryID, matchKind}
	if len(tiers) > 0 {
		keys += " AND lf.video_resolution IN (" + placeholders(len(tiers)) + ")"
		for _, tier := range tiers {
			args = append(args, tier)
		}
	}
	return keys, args
}
