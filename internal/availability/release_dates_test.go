package availability

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

// datedCatalog answers for a film's release dates when it is asked.
type datedCatalog struct {
	*fakeCatalog
	theatrical bool
	asked      int
}

func (c *datedCatalog) ReadReleaseDates(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	c.asked++
	title := c.titles[key]
	title.HomeReleaseChecked, title.TheatricalReleaseKnown = true, c.theatrical
	c.titles[key] = title
	return &title, nil
}

type publicationValidator struct{ fakeValidator }

func (v *publicationValidator) FeedCandidate(_ context.Context, t *core.Title, r core.Release) (core.Release, string, error) {
	r.Info.Source = core.SourceWEBDL // the stored copy does not keep it
	return r, releasepolicy.MoviePublicationFor(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)).Reject(r), nil
}

// A copy of a recent film is judged with the film's dates, which are read
// first when nobody has yet.
func TestFoundCopiesReadTheFilmsDatesFirst(t *testing.T) {
	for _, theatrical := range []bool{true, false} {
		x := setup(t)
		for key, title := range x.cat.titles {
			title.Year = 0 // the fixture's year is years before its date
			x.cat.titles[key] = title
		}
		cat := &datedCatalog{fakeCatalog: x.cat, theatrical: theatrical}
		x.s.d.Catalog, x.s.d.Validator = cat, &publicationValidator{}
		x.f.pages = [][]core.Release{{x.release("web")}}
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		status, err := x.s.Status(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		want := "verified"
		if theatrical {
			want = "policy"
		}
		if cat.asked != 1 || status.Counts[want] != 1 {
			t.Fatalf("in cinemas=%v: asked %d times, %v, want one %s", theatrical, cat.asked, status.Counts, want)
		}
	}
}

// Updating from v0.4.1 closes only films known to be in cinemas, in both
// rechecks. A film whose dates were never read, or that ran long ago, plays as
// before and keeps an earlier mark that it is out at home.
func TestUpgradeKeepsFilmsWithUnreadDates(t *testing.T) {
	const day = 86400
	now := time.Now().Unix()
	recent, old := now-7*day, now-40*365*day
	films := []struct {
		name             string
		released, home   int64
		year             int
		read, theatrical bool
		open, marked     bool // marked: a new home copy may be noted
	}{
		{name: "never read", released: recent, open: true},
		{name: "in cinemas", released: recent, read: true, theatrical: true},
		{name: "only on TV", released: recent, read: true, open: true, marked: true},
		{name: "out in two days", released: recent, read: true, theatrical: true, home: now + 2*day, open: true, marked: true},
		{name: "out later", released: recent, read: true, theatrical: true, home: now + 9*day},
		{name: "out later, long after cinemas", released: now - 200*day, read: true, theatrical: true, home: now + 9*day},
		{name: "old, no home date", released: old, read: true, theatrical: true, open: true, marked: true},
		{name: "old, only back in cinemas", released: recent, year: 1985, read: true, theatrical: true, open: true, marked: true},
		{name: "old, new edition ahead", released: old, read: true, theatrical: true, home: now + 90*day, open: true, marked: true},
	}
	for name, recheck := range map[string]func(store.Dialect) store.BackfillChunk{
		"publication": moviePublicationChunk, "cache answers without files": torrentFileEvidenceChunk,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, db := t.Context(), store.OpenTest(t)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			for i, film := range films {
				key := int64(core.MovieKey(int64(i + 1)))
				exec(`INSERT INTO catalog_titles(key,type,title,released_ts,year) VALUES(?,'movie','Film',?,?)`, key, film.released, film.year)
				if film.read {
					theatrical := 0
					if film.theatrical {
						theatrical = 1
					}
					exec(`INSERT INTO catalog_home_release(key,checked,theatrical) VALUES(?,1,?)`, key, theatrical)
				}
				if film.home != 0 {
					exec(`INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',4,?)`, key, film.home)
				}
				exec(`INSERT INTO catalog_home_release_sources(key) VALUES(?)`, key)
				exec(`INSERT INTO availability_gate(policy,rating_key,source_id,first_playable_at,updated_at,closed) VALUES('p',?,1,?,?,0)`, key, now, now)
				exec(`INSERT INTO availability_releases(id,rating_key,source_id,generation,payload,title,name,protocol,first_seen,last_seen,first_verified,verified_at,policy,state,reason,next_check,priority,policy_digest)
 VALUES(?,?,1,'g','{}','Film','Film','torrent',?,?,?,?,'p','verified','Cached by a configured debrid provider',0,0,'')`, film.name, key, now, now, now, now)
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			d := store.DialectOf(db)
			if _, _, err := recheck(d)(ctx, tx, ""); err != nil {
				t.Fatal(err)
			}
			for i, film := range films {
				key := int64(core.MovieKey(int64(i + 1)))
				var gates, marks, verified int
				if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM availability_gate WHERE rating_key=?),(SELECT COUNT(*) FROM catalog_home_release_sources WHERE key=?),
 (SELECT COUNT(*) FROM availability_releases WHERE rating_key=? AND state='verified')`, key, key, key).Scan(&gates, &marks, &verified); err != nil {
					t.Fatal(err)
				}
				kept, err := withoutPendingMovies(ctx, tx, d, []int64{key})
				if err != nil {
					t.Fatal(err)
				}
				if (gates == 1) != film.open || (len(kept) == 1) != film.marked {
					t.Errorf("%s: open=%v may be marked=%v, want %v and %v", film.name, gates == 1, len(kept) == 1, film.open, film.marked)
				}
				if name == "publication" && (marks == 1) != film.open {
					t.Errorf("%s: earlier home copy mark kept=%v, want %v", film.name, marks == 1, film.open)
				}
				if name != "publication" && (verified == 1) != film.open {
					t.Errorf("%s: saved cache answer kept=%v, want %v", film.name, verified == 1, film.open)
				}
			}
		})
	}
}

// Some debrid services say only that a torrent is cached, not which files it
// holds. That is not enough for a film in cinemas, and enough for any other.
func TestCacheAnswerWithoutFilesIsRefusedOnlyInCinemas(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	recent, old := now.AddDate(0, 0, -7), now.AddDate(-41, 0, 0)
	for _, film := range []struct {
		name           string
		released, home time.Time
		unread         bool
		refused        bool
	}{
		{name: "in cinemas", released: recent, refused: true},
		{name: "in cinemas, home date ahead", released: recent, home: now.AddDate(0, 0, 20), refused: true},
		{name: "dates never read", released: recent, unread: true},
		{name: "out at home", released: recent, home: now.AddDate(0, 0, -1)},
		{name: "old, no home date", released: old},
		{name: "old, new edition ahead", released: old, home: now.AddDate(0, 5, 0)},
	} {
		title := core.Title{Type: core.TypeMovie, Released: film.released, HomeVideoReleased: film.home,
			HomeReleaseChecked: !film.unread, TheatricalReleaseKnown: !film.unread}
		if got := cachedTorrentRejection(title, nil, nil, now); (got != "") != film.refused {
			t.Errorf("%s: %q, want refused=%v", film.name, got, film.refused)
		}
	}
}

// editionValidator judges by the film's dates alone. With oldRule set it
// refuses as beta 10 did, which took every home date for the first one.
type editionValidator struct {
	publicationValidator
	oldRule bool
	judged  int
}

func (v *editionValidator) FeedCandidate(ctx context.Context, t *core.Title, r core.Release) (core.Release, string, error) {
	v.judged++
	if v.oldRule {
		return r, releasepolicy.PostedBeforeHomeRelease, nil
	}
	return v.publicationValidator.FeedCandidate(ctx, t, r)
}

func (v *editionValidator) FeedEvaluation(context.Context) (core.FeedEvaluation, error) {
	return editionEvaluation{v}, nil
}

type editionEvaluation struct{ v *editionValidator }

func (editionEvaluation) Key() string             { return "same policy" }
func (editionEvaluation) Transient(string) string { return "" }
func (editionEvaluation) Close()                  {}
func (e editionEvaluation) Evaluate(ctx context.Context, t *core.Title, rs []core.Release) ([]core.FeedVerdict, error) {
	out := make([]core.FeedVerdict, len(rs))
	for i, r := range rs {
		_, out[i].Reason, _ = e.v.FeedCandidate(ctx, t, r)
	}
	return out, nil
}

// A copy of an old film that was refused for the date of a new edition is
// playable after the update from what is stored, without another search.
func TestUpdateJudgesARefusedOldFilmAgain(t *testing.T) {
	x := setup(t)
	ctx := t.Context()
	film := x.cat.titles[core.MovieKey(1)]
	film.Year = 1985
	film.Released, film.HomeVideoReleased = time.Date(1985, 6, 1, 0, 0, 0, 0, time.UTC), x.now.AddDate(0, 0, 90)
	film.HomeReleaseChecked, film.TheatricalReleaseKnown = true, true
	x.cat.titles[film.Key] = film
	v := &editionValidator{oldRule: true}
	x.s.d.Validator = v
	copyOf := x.release("web")
	copyOf.PubDate = x.now.AddDate(-1, 0, 0)
	x.f.pages = [][]core.Release{{copyOf}}
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if status, err := x.s.Status(ctx); err != nil || status.Counts["policy"] != 1 {
		t.Fatalf("before the update: %v, %v, want one refused copy", status.Counts, err)
	}

	// The limits read from the dates are part of a stored judgement's key: for
	// the same film it changes when only they do. So a refusal stored by the
	// old rule does not answer for the new one.
	recent := film
	recent.HomeVideoReleased = film.Released.AddDate(0, 4, 0)
	if titleDigest(&recent, film.Released) == titleDigest(&recent, x.now) {
		t.Fatal("the limits are not part of a stored judgement")
	}

	v.oldRule, v.judged = false, 0
	x.f.pages = nil // the feed is read as always and has nothing new
	searches := 0
	x.s.d.Search = func(context.Context, core.SearchRequest) ([]core.Release, error) {
		searches++
		return nil, nil
	}
	x.now = x.now.Add(25 * time.Hour)
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	status, err := x.s.Status(ctx)
	if err != nil || status.Counts["verified"] != 1 || status.Counts["policy"] != 0 || v.judged == 0 || searches != 0 {
		t.Fatalf("after the update: %v, judged %d times, %d searches, %v, want one playable copy without a search", status.Counts, v.judged, searches, err)
	}
}
