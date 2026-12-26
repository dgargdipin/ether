package experience

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// HomeRevision is the frontend host contract type.
type HomeRevision = frontend.HomeRevision

const watchRevisionSQL = `COALESCE((SELECT committed FROM state_watch_listing WHERE user_id=?),0)`
const watchMembershipSQL = `COALESCE((SELECT membership FROM state_watch_listing WHERE user_id=?),0)`
const watchlistRevisionSQL = `COALESCE((SELECT generation FROM watchlist_items_revision WHERE user_id=?),0)`

type WatchlistRevision struct {
	Generation, Revision, Count int64
}

func ReadWatchlistRevision(ctx context.Context, db *sql.DB, id int64) (WatchlistRevision, error) {
	var rev WatchlistRevision
	err := db.QueryRowContext(ctx, `SELECT `+watchlistRevisionSQL+`,
COALESCE((SELECT revision FROM watchlist_revisions WHERE user_id=?),0),
COALESCE((SELECT item_count FROM watchlist_revisions WHERE user_id=?),0)`, id, id, id).
		Scan(&rev.Generation, &rev.Revision, &rev.Count)
	return rev, err
}

type WatchRevision struct {
	Persisted int64
	Pending   uint64
}

func ReadWatchRevision(ctx context.Context, db *sql.DB, id int64, pending uint64) (WatchRevision, error) {
	rev := WatchRevision{Pending: pending}
	err := db.QueryRowContext(ctx, `SELECT `+watchRevisionSQL, id).Scan(&rev.Persisted)
	return rev, err
}

// ReadCachedRowRevision reads all of the row cache's database inputs from
// one statement snapshot. Publication still checks policy again after build.
func ReadCachedRowRevision(ctx context.Context, db *sql.DB, id int64, pending uint64) (int64, WatchRevision, WatchlistRevision, error) {
	watch := WatchRevision{Pending: pending}
	var policy int64
	var list WatchlistRevision
	err := db.QueryRowContext(ctx, `SELECT generation,`+watchMembershipSQL+`,`+watchlistRevisionSQL+`,
COALESCE((SELECT revision FROM watchlist_revisions WHERE user_id=?),0),
COALESCE((SELECT item_count FROM watchlist_revisions WHERE user_id=?),0)
FROM viewer_policy_generation WHERE id=1`, id, id, id, id).Scan(
		&policy, &watch.Persisted, &list.Generation, &list.Revision, &list.Count)
	return policy, watch, list, err
}

// ViewerRevision holds all the viewer-level inputs to Home and row visits.
// Membership is shared by both keys. Committed playheads only refresh cards.
type ViewerRevision struct {
	Watch      WatchRevision
	Membership ViewerMembershipRevision
	Policy     int64
}

type ViewerMembershipRevision struct {
	Watch, Hidden, Playlists, Watchlist, Favorites, Exclusions, Rules int64
	PendingWatch                                                      uint64
}

func ReadViewerRevision(ctx context.Context, db *sql.DB, id int64, pending uint64) (ViewerRevision, error) {
	return readViewerRevision(ctx, db, id, pending, nil, nil, nil)
}

type velaHomeInputs struct {
	viewer         ViewerRevision
	layout         string
	recommendation uint64
}

func velaHomeInputsKey(db *sql.DB, id int64, pending uint64) string {
	return fmt.Sprintf("experience:vela-home:%p:%d:%d", db, id, pending)
}

// ReadVelaHomeRevision reads the wire and row-view inputs together. Row
// validation can reuse the exact membership and layout observed by this
// phase. Bootstrap opens a new memo for the final check after assembly.
func ReadVelaHomeRevision(ctx context.Context, db *sql.DB, id int64, pending uint64) (HomeRevision, error) {
	inputs, err := reqmemo.Do(ctx, velaHomeInputsKey(db, id, pending), func() (velaHomeInputs, error) {
		var inputs velaHomeInputs
		var err error
		inputs.viewer, err = readViewerRevision(ctx, db, id, pending, nil, &inputs.layout, &inputs.recommendation)
		return inputs, err
	})
	rev := inputs.viewer.Home()
	rev.Recommendations = inputs.recommendation
	return rev, err
}

// ReadPlexHomeRevision folds the two catalogue counters into the existing
// viewer read, so a warm section response still needs one database query.
func ReadPlexHomeRevision(ctx context.Context, db *sql.DB, id int64, pending uint64, gatePolicy string, sources []string, collectionID int64) (HomeRevision, error) {
	section := sectionHubRead{gatePolicy: gatePolicy, sources: sources, collectionID: collectionID}
	viewer, err := readViewerRevision(ctx, db, id, pending, &section, nil, nil)
	rev := viewer.Home()
	rev.SectionViewer, rev.SectionGatePolicy = rev.Listing, gatePolicy
	rev.MovieHubs, rev.ShowHubs, rev.ScopedSectionHubs = section.media[0], section.media[1], true
	rev.SectionMembership, rev.SectionMembershipLoss = section.membership, section.loss
	rev.SectionCollectionHash = section.collectionHash
	return rev, err
}

type sectionHubRead struct {
	media            [2]frontend.SectionHubRevision
	gatePolicy       string
	sources          []string
	collectionID     int64
	membership, loss int64
	collectionHash   string
}

func readViewerRevision(ctx context.Context, db *sql.DB, id int64, pending uint64, section *sectionHubRead, layout *string, recommendation *uint64) (ViewerRevision, error) {
	rev := ViewerRevision{Watch: WatchRevision{Pending: pending}}
	m := &rev.Membership
	m.PendingWatch = pending
	query := `SELECT
` + watchRevisionSQL + `,
` + watchMembershipSQL + `,
COALESCE((SELECT generation FROM state_continue_hidden_revision WHERE user_id=?),0),
COALESCE((SELECT generation FROM state_playlists_revision WHERE user_id=?),0),
` + watchlistRevisionSQL + `,
COALESCE((SELECT updated_at FROM favorites_mirror WHERE viewer_id=?),0),
COALESCE((SELECT revision FROM notinterested_revisions WHERE viewer_id=?),0),
COALESCE((SELECT revision FROM catalog_viewer_rules WHERE viewer_id=?),0),
COALESCE((SELECT generation FROM viewer_policy_generation WHERE id=1),0)`
	dest := []any{&rev.Watch.Persisted, &m.Watch, &m.Hidden, &m.Playlists, &m.Watchlist, &m.Favorites, &m.Exclusions, &m.Rules, &rev.Policy}
	args := []any{id, id, id, id, id, id, id, id}
	if section != nil {
		dialect := store.DialectOf(db)
		for i, media := range []string{"movie", "show"} {
			query += "," + catalog.SectionHubRevisionSQL(dialect, media, "generation") + "," + catalog.SectionHubRevisionSQL(dialect, media, "visibility")
			query += ",COALESCE((SELECT SUM(generation) FROM availability_section_hub_revision WHERE media='" + media + "' AND policy IN ('',?)),0),COALESCE((SELECT SUM(visibility) FROM availability_section_hub_revision WHERE media='" + media + "' AND policy IN ('',?)),0)"
			args = append(args, section.gatePolicy, section.gatePolicy)
			dest = append(dest, &section.media[i].Generation, &section.media[i].Visibility, &section.media[i].Admissions, &section.media[i].Revocations)
		}
		if len(section.sources) > 0 {
			marks := strings.TrimSuffix(strings.Repeat("?,", len(section.sources)), ",")
			query += ",COALESCE((SELECT SUM(generation) FROM section_hub_membership WHERE source IN (" + marks + ")),0)"
			query += ",COALESCE((SELECT SUM(visibility) FROM section_hub_membership WHERE source IN (" + marks + ")),0)"
			for range 2 {
				for _, source := range section.sources {
					args = append(args, source)
				}
			}
			dest = append(dest, &section.membership, &section.loss)
		} else if section.collectionID > 0 {
			query += ",COALESCE((SELECT build_hash || '/' || CAST(item_count AS TEXT) || '/' || CAST(changed_at AS TEXT) FROM collections_specs WHERE id=?),'')"
			args = append(args, section.collectionID)
			dest = append(dest, &section.collectionHash)
		}
	}
	if layout != nil {
		// Fold the ordered layout signature into the membership read so a
		// reader observes both revisions from the same statement snapshot.
		pairs := "page || ':' || CAST(revision AS TEXT) || ','"
		aggregate := "group_concat(" + pairs + ", '' ORDER BY page)"
		if store.DialectOf(db) == store.Postgres {
			aggregate = "string_agg(" + pairs + ", '' ORDER BY page)"
		}
		query += ",COALESCE((SELECT " + aggregate + " FROM personalize_pages),'')"
		dest = append(dest, layout)
	}
	if recommendation != nil {
		query += ",COALESCE((SELECT revision FROM home_publish_revision WHERE id=1),0)"
		dest = append(dest, recommendation)
	}
	err := store.ScanRead(ctx, store.CatalogueReader(ctx, db), query, args, dest...)
	return rev, err
}

func ReadHomeRevision(ctx context.Context, db *sql.DB, user *core.User) (HomeRevision, error) {
	if db == nil || user == nil {
		return HomeRevision{}, sql.ErrNoRows
	}
	rev, err := ReadViewerRevision(ctx, db, user.ID, 0)
	if err != nil {
		return HomeRevision{}, err
	}
	return rev.Home(), nil
}

func (r ViewerRevision) Home() HomeRevision {
	m := r.Membership
	b := make([]byte, 0, 112)
	for _, n := range []int64{m.Watch, m.Hidden, m.Playlists, m.Watchlist, m.Favorites, m.Exclusions, m.Rules} {
		b = strconv.AppendInt(b, n, 36)
		b = append(b, '.')
	}
	listing := string(strconv.AppendUint(b, m.PendingWatch, 36))
	return HomeRevision{
		Viewer:           listing + "." + strconv.FormatInt(r.Watch.Persisted, 36),
		ViewerVisibility: strconv.FormatInt(m.Rules, 36),
		ViewerHidden:     strconv.FormatInt(m.Hidden, 36) + "." + strconv.FormatInt(m.Exclusions, 36),
		Listing:          listing, Policy: r.Policy,
	}
}
