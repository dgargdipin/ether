package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// Catalog migration 60 upgrades person-name indexing so searching a cast or
// crew member's name (including accented Latin names typed without accents)
// hits an index on both SQLite and PostgreSQL without scanning or sorting the
// catalogue at read time. Existing rows in catalog_person_names are backfilled
// in place during the migration.
func init() {
	store.Register("catalog", 60, `SELECT 1;`)
	store.RegisterSQLiteApply("catalog", 60, func(ctx context.Context, tx *sql.Tx) error {
		for _, stmt := range []string{
			`DROP TABLE IF EXISTS catalog_person_names_fts`,
			`CREATE VIRTUAL TABLE catalog_person_names_fts USING fts5(name, content='catalog_person_names', content_rowid='person_tmdb', tokenize='unicode61 remove_diacritics 2', prefix='1 2 3', detail=none, columnsize=0)`,
			`INSERT INTO catalog_person_names_fts(catalog_person_names_fts) VALUES('rebuild')`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("catalog: rebuild person search index: %w", err)
			}
		}
		return nil
	})
	store.RegisterDialect("catalog", 60, store.Postgres, `
CREATE OR REPLACE FUNCTION catalog_fold_person_name(text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
 SELECT translate(
  lower($1),
  'àáâãäåāăąçćĉċčďđèéêëēĕėęěğĝġģĥħìíîïĩīĭįıĵķĺļľŀłñńņňòóôõöøōŏőŕŗřśŝşšţťŧùúûüũūŭůűųŵýÿŷźżž',
  'aaaaaaaaacccccddeeeeeeeeegggghhiiiiiiiiiijklllllnnnnooooooooorrrsssstttuuuuuuuuuuwyyyzzz'
 )
$$;
CREATE INDEX IF NOT EXISTS catalog_person_names_folded_exact
 ON catalog_person_names ((catalog_fold_person_name(name) COLLATE "C"), credits DESC, person_tmdb);`+
		store.PostgresTrigramDDL(`CREATE INDEX IF NOT EXISTS catalog_person_names_folded_trgm
  ON catalog_person_names USING gin (catalog_fold_person_name(name) %1$s)`))
}

const (
	// peopleSearchCandidateCap bounds how many person rows one FTS or trigram
	// candidate probe reads before Go-side ranking.
	peopleSearchCandidateCap = 192
	// maxPeopleForTitles bounds how many matched people expand to credits on a
	// single search.
	maxPeopleForTitles = 4
	// primaryPersonCreditCap and secondaryPersonCreditCap bound the credit rows
	// read per matched person so even a prolific career stays well inside the
	// search row budget with zero SQL sorting.
	primaryPersonCreditCap   = 360
	secondaryPersonCreditCap = 120
)

type personMatchTier uint8

const (
	personTierNone personMatchTier = iota
	personTierPrefix
	personTierWord
	personTierNearExact
	personTierExact
)

type scoredPersonMatch struct {
	PersonMatch
	tier personMatchTier
}

func (m scoredPersonMatch) exactOrNear() bool {
	return m.tier >= personTierNearExact
}

func foldPersonQueryTerm(s string) string { return namematch.Fold(s) }

// matchPeople ranks both probes before applying the caller's limit.
func (c *Catalog) matchPeople(ctx context.Context, terms namematch.Terms, limit int) ([]scoredPersonMatch, error) {
	if len(terms.Split) == 0 {
		return nil, nil
	}
	fetchLimit := min(max(max(limit, core.SearchPeopleLimit(ctx))*4, 64), peopleSearchCandidateCap)
	memo := core.SearchMemoFrom(ctx)
	key := "people:ranked:" + strconv.Itoa(fetchLimit) + "\x00" + terms.IndexText()
	load := sync.OnceValues(func() ([]scoredPersonMatch, error) {
		return c.readPeopleMatches(ctx, terms, fetchLimit)
	})
	if memo != nil {
		load = memo.LoadOrStore(key, load).(func() ([]scoredPersonMatch, error))
	}
	out, err := load()
	return slices.Clone(out[:min(limit, len(out))]), err
}

func (c *Catalog) readPeopleMatches(ctx context.Context, terms namematch.Terms, fetchLimit int) ([]scoredPersonMatch, error) {
	joined := sqlitePersonJoined
	if store.DialectOf(c.db) == store.Postgres {
		joined = postgresPersonJoined
	}
	exact := `SELECT person_tmdb,name,credits FROM catalog_person_names WHERE ` + joined + `=? AND credits>0
		ORDER BY credits DESC, person_tmdb LIMIT ?`
	prefix, args := c.personPrefixSQL(terms, fetchLimit)
	reader, cleanup, err := store.CustomPlanReader(ctx, c.db)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	rows, err := reader.QueryContext(ctx, `SELECT * FROM (`+exact+`) AS exact_names
		UNION ALL SELECT * FROM (`+prefix+`) AS prefix_names`, append([]any{terms.Joined, fetchLimit}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]scoredPersonMatch, 0, fetchLimit)
	seen := make(map[int64]bool, fetchLimit)
	var scratch []int
	for rows.Next() {
		var person PersonMatch
		if err := rows.Scan(&person.TMDB, &person.Name, &person.Credits); err != nil {
			return nil, err
		}
		if seen[person.TMDB] {
			continue
		}
		seen[person.TMDB] = true
		if tier := scorePersonName(terms, namematch.Parse(person.Name), &scratch); tier != personTierNone {
			out = append(out, scoredPersonMatch{PersonMatch: person, tier: tier})
		}
	}
	sortPersonMatches(out)
	return out, rows.Err()
}

// hasExactPersonMatch reports whether sq names a credited person by exact or
// near-exact full name, allowing searchTitlesOpts to answer immediately
// without waiting on TMDB's live title search.
func (c *Catalog) hasExactPersonMatch(ctx context.Context, sq searchQuery) bool {
	if len(sq.words) == 0 {
		return false
	}
	matches, err := c.peopleSearchMatches(ctx, sq, true)
	if err == nil && len(matches) > 0 {
		return true
	}
	if sq.yearless != nil {
		matches, err = c.peopleSearchMatches(ctx, *sq.yearless, true)
		return err == nil && len(matches) > 0
	}
	return false
}

func (c *Catalog) peopleSearchMatches(ctx context.Context, sq searchQuery, exactOnly bool) ([]scoredPersonMatch, error) {
	terms := namematch.Parse(sq.personText)
	if utf8.RuneCountInString(terms.Joined) < 3 {
		return nil, nil
	}
	scored, err := c.matchPeople(ctx, terms, 64)
	if err != nil {
		return nil, err
	}
	// A bounded retry admits one-letter typos that the exact prefixes missed.
	if len(terms.Split) >= 2 && !slices.ContainsFunc(scored, scoredPersonMatch.exactOrNear) {
		first, last := []rune(terms.Split[0]), []rune(terms.Split[len(terms.Split)-1])
		if len(first) >= 3 && len(last) >= 3 {
			short := namematch.Parse(string(first[:3]) + " " + string(last[:3]))
			more, err := c.matchPeople(ctx, short, 64)
			if err == nil {
				seen := make(map[int64]bool, len(scored))
				for _, m := range scored {
					seen[m.TMDB] = true
				}
				var scratch []int
				for _, m := range more {
					if !seen[m.TMDB] {
						if tier := scorePersonName(terms, namematch.Parse(m.Name), &scratch); tier != personTierNone {
							m.tier = tier
							scored = append(scored, m)
						}
					}
				}
				sortPersonMatches(scored)
			}
		}
	}
	if exactOnly {
		scored = slices.DeleteFunc(scored, func(m scoredPersonMatch) bool { return !m.exactOrNear() })
	}
	return scored, nil
}

func sortPersonMatches(matches []scoredPersonMatch) {
	slices.SortFunc(matches, func(a, b scoredPersonMatch) int {
		if c := cmp.Compare(b.tier, a.tier); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Credits, a.Credits); c != 0 {
			return c
		}
		return cmp.Compare(a.TMDB, b.TMDB)
	})
}

func isPersonSuffix(w string) bool {
	switch w {
	case "jr", "sr", "ii", "iii", "iv":
		return true
	}
	return false
}

func stripPersonAffixes(words []string) []string {
	if len(words) <= 2 {
		if len(words) == 2 && isPersonSuffix(words[1]) {
			return words[:1]
		}
		return words
	}
	out := make([]string, 0, len(words))
	for i, w := range words {
		if i == len(words)-1 && isPersonSuffix(w) {
			continue
		}
		// Drop single-letter middle initials ("Samuel L. Jackson" -> "samuel jackson").
		if i > 0 && i < len(words)-1 && utf8.RuneCountInString(w) == 1 {
			continue
		}
		out = append(out, w)
	}
	return out
}

// scorePersonName classifies how closely sq matches a credited person's name.
func scorePersonName(query, name namematch.Terms, scratch *[]int) personMatchTier {
	if query.Exact(name) {
		return personTierExact
	}
	best := personTierNone
	if len(query.Split) > 1 && strings.HasPrefix(name.Joined, query.Joined) {
		best = personTierPrefix
	}
	for _, qWords := range [][]string{query.Split, query.Compact} {
		if len(qWords) == 0 {
			continue
		}
		for _, pWords := range [][]string{name.Split, name.Compact} {
			if len(pWords) > 0 {
				best = max(best, scorePersonWords(qWords, pWords))
			}
		}
	}
	if best < personTierNearExact && len(query.Split) >= 2 && len(query.Joined) >= 6 {
		if qr := []rune(query.Joined); len(qr) >= 6 && editDistance(qr, []rune(name.Joined), 1, scratch) == 1 {
			return personTierNearExact
		}
	}
	return best
}

func scorePersonWords(qWords, pWords []string) personMatchTier {
	// 2. Near-exact full name:
	//    - Dropped suffix or middle initial ("robert downey" -> "Robert Downey Jr.",
	//      "samuel jackson" -> "Samuel L. Jackson")
	//    - Multi-word full name with last word nearly complete ("brad pit" -> "Brad Pitt")
	//    - 1-edit typo on a multi-word full name ("brad pittt", "quentin tarentino")
	if len(qWords) >= 2 {
		stripped := stripPersonAffixes(pWords)
		if len(stripped) >= 2 && slices.Equal(stripped, qWords) {
			return personTierNearExact
		}
		if len(qWords) == len(pWords) {
			allLead := true
			for i := 0; i < len(qWords)-1; i++ {
				if qWords[i] != pWords[i] {
					allLead = false
					break
				}
			}
			lastQ, lastP := qWords[len(qWords)-1], pWords[len(pWords)-1]
			if allLead && strings.HasPrefix(lastP, lastQ) && len(lastQ) >= max(3, len(lastP)-2) {
				return personTierNearExact
			}
		}
	}
	if namematch.MatchWords(qWords, pWords, false) {
		return personTierWord
	}
	if namematch.MatchWords(qWords, pWords, true) {
		return personTierPrefix
	}
	return personTierNone
}

// personSearchBand keeps credits below exact title matches and places
// partial names below ordinary title words.
func personSearchBand(tier personMatchTier) (base, weight, rankPenalty, ceiling float64) {
	switch tier {
	case personTierExact:
		return 0.946, 0.009, 0.0015, 0.9558
	case personTierNearExact:
		return 0.935, 0.006, 0.0010, 0.9558
	case personTierWord:
		return 0.420, 0.065, 0.0050, 0.490
	default:
		return 0.320, 0.065, 0.0050, 0.490
	}
}

// creditRoleWeight weights a credit by billing importance so starring roles
// and directed features rank ahead of cameos, talk-show "Self" appearances,
// and minor crew credits.
func creditRoleWeight(kind string, ord int64, role string) float64 {
	switch kind {
	case "director":
		return 1.00
	case "cast":
		if isMinorSelfOrCameoRole(role) {
			return 0.15
		}
		switch {
		case ord <= 2:
			return 1.00 - float64(max(ord, int64(0)))*0.03
		case ord <= 7:
			return 0.82 - float64(ord-3)*0.04
		case ord <= 15:
			return 0.48
		default:
			return 0.20
		}
	case "writer":
		return 0.86
	case "crew":
		return 0.70
	default:
		return 0.40
	}
}

func isMinorSelfOrCameoRole(role string) bool {
	if role == "" {
		return false
	}
	r := strings.ToLower(strings.TrimSpace(role))
	if r == "self" || r == "himself" || r == "herself" || r == "themselves" {
		return true
	}
	for _, prefix := range []string{"self -", "self (", "himself -", "himself (", "herself -", "herself ("} {
		if strings.HasPrefix(r, prefix) {
			return true
		}
	}
	return strings.Contains(r, "archive footage") || strings.Contains(r, "uncredited")
}

// PeopleTitles returns up to limit catalogue titles credited to people whose
// names match query, applying catalogue visibility and viewer context rules.
// Exact and near-exact full-name matches score right below exact title matches
// (0.935..0.956); partial surname/prefix matches score below title matches
// (< 0.50) so title search is never pushed down.
func (c *Catalog) PeopleTitles(ctx context.Context, viewer *core.User, query string, limit int) ([]core.Title, error) {
	defer core.MeasureSearch(ctx, "people")()
	query = strings.TrimSpace(query)
	if query == "" || limit <= 0 {
		return nil, nil
	}
	if viewer != nil && core.CatalogViewerID(ctx) == 0 && !core.CatalogViewerRestricted(ctx) {
		ctx = core.WithCatalogViewer(ctx, viewer)
	}
	types := core.SearchTypesFrom(ctx)
	if len(types) == 0 {
		types = []core.MediaType{core.TypeMovie, core.TypeShow}
	}
	var creditTypes []core.MediaType
	for _, t := range types {
		switch t {
		case core.TypeMovie, core.TypeShow, core.TypeEpisode:
			if !slices.Contains(creditTypes, t) {
				creditTypes = append(creditTypes, t)
			}
		}
	}
	if len(creditTypes) == 0 {
		return nil, nil
	}

	sq := parseSearchQuery(query)
	exactOnly := core.ExactPeopleOnly(ctx)
	yearFilter := 0
	matches, err := c.peopleSearchMatches(ctx, sq, exactOnly)
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 && sq.yearless != nil {
		matches, err = c.peopleSearchMatches(ctx, *sq.yearless, exactOnly)
		if err != nil {
			return nil, err
		}
		yearFilter = sq.year
	}
	if len(matches) == 0 {
		return nil, nil
	}
	// Matches are sorted strongest first. A name typed in full expands up to
	// maxPeopleForTitles people sharing it; a partial name ("star" inside
	// "Starr") only adds its best match's titles under the title results,
	// so a short word never reads several whole filmographies.
	if !matches[0].exactOrNear() {
		matches = matches[:1]
	} else if n := slices.IndexFunc(matches, func(m scoredPersonMatch) bool { return !m.exactOrNear() }); n > 0 {
		matches = matches[:n]
	}
	if len(matches) > maxPeopleForTitles {
		matches = matches[:maxPeopleForTitles]
	}

	personRankByID := make(map[int64]int, len(matches))
	personMatchByID := make(map[int64]scoredPersonMatch, len(matches))
	typePlaceholders := make([]string, len(creditTypes))
	typeArgs := make([]any, len(creditTypes))
	for i, mt := range creditTypes {
		typePlaceholders[i] = "?"
		typeArgs[i] = string(mt)
	}
	inTypes := strings.Join(typePlaceholders, ",")
	cols := qualifiedTitleCols("t")
	memoRatings := reqmemo.Active(ctx)
	if memoRatings {
		cols += ", " + storedEnforcementSQL("t")
	}
	scope, localLibrary := localSearchScope(ctx)
	gateWhere := ""
	var gateArgs []any
	if gc, ga := c.searchGateConds(ctx, "t"); !localLibrary && gc != "" {
		gateWhere = " AND " + gc
		gateArgs = ga
	}

	// Keep each person's credit cap inside its index seek. Combine those
	// narrow rows by title before reading the catalogue projection, so a
	// tile with several credits or matched people travels to Go once.
	var parts []string
	var args []any
	for i, m := range matches {
		personRankByID[m.TMDB] = i
		personMatchByID[m.TMDB] = m
		capRows := secondaryPersonCreditCap
		if i == 0 && m.exactOrNear() {
			capRows = primaryPersonCreditCap
		}
		parts = append(parts, `SELECT * FROM (SELECT t.key, cr.person_tmdb, cr.kind, cr.ord, cr.role
			FROM catalog_credits cr`+c.orderedJoin()+`catalog_titles t ON t.key=cr.key
			WHERE cr.person_tmdb=? AND t.adult=0 AND `+searchWithoutAlias("t.key")+` AND t.type IN (`+inTypes+`)`+gateWhere+`
			LIMIT ?) AS person_`+strconv.Itoa(i))
		args = append(args, m.TMDB)
		args = append(args, typeArgs...)
		args = append(args, gateArgs...)
		args = append(args, capRows)
	}

	creditJSON := `json_group_array(json_object('person',person_tmdb,'kind',kind,'order',ord,'role',role))`
	if store.DialectOf(c.db) == store.Postgres {
		creditJSON = `CAST(json_agg(json_build_object('person',person_tmdb,'kind',kind,'order',ord,'role',role)) AS TEXT)`
	}
	querySQL := `WITH credits AS MATERIALIZED (` + strings.Join(parts, "\nUNION ALL\n") + `),
		by_title AS (SELECT key, ` + creditJSON + ` AS credits FROM credits GROUP BY key)
		SELECT ` + cols + `, b.credits FROM by_title b` + c.orderedJoin() + `catalog_titles t ON t.key=b.key`
	gen := c.writeGen.Load()
	rows, err := c.db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, err
	}
	type candidateEntry struct {
		title      core.Title
		tier       personMatchTier
		personRank int
		leadRank   float64
	}
	byKey := make(map[core.RatingKey]*candidateEntry, 64)
	var ratings map[core.RatingKey]storedRatingFacts
	if memoRatings {
		ratings = make(map[core.RatingKey]storedRatingFacts)
	}
	type matchedCredit struct {
		Person int64  `json:"person"`
		Kind   string `json:"kind"`
		Order  int64  `json:"order"`
		Role   string `json:"role"`
	}
	now := c.now()
	for rows.Next() {
		var encoded []byte
		dest := []any{&encoded}
		var enforcement string
		if memoRatings {
			dest = append([]any{&enforcement}, dest...)
		}
		st, err := scanTitle(extraScan{rows, dest})
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		t := st.t
		if t.Adult || (!localLibrary && !t.IsReleased(now) && !c.upcomingMovie(&t)) || t.Key == 0 {
			continue
		}
		if memoRatings {
			ratings[t.Key] = storedRatingFacts{
				found: true, content: t.ContentRating, enforcement: enforcement, certifications: t.ContentRatings,
			}
		}
		var credits []matchedCredit
		if err := json.Unmarshal(encoded, &credits); err != nil {
			_ = rows.Close()
			return nil, err
		}
		// Combine billing prominence with popularity so iconic lead and
		// directed works surface ahead of cameos or minor credits.
		popNorm := popularityPrior(t.Popularity, t.VoteCount) / 0.10
		var best *candidateEntry
		for _, credit := range credits {
			pm := personMatchByID[credit.Person]
			pr := personRankByID[credit.Person]
			weight := creditRoleWeight(credit.Kind, credit.Order, credit.Role)
			leadRank := weight * (0.30 + 0.70*popNorm)
			if best == nil || pm.tier > best.tier ||
				pm.tier == best.tier && (pr < best.personRank || pr == best.personRank && leadRank > best.leadRank) {
				best = &candidateEntry{title: t, tier: pm.tier, personRank: pr, leadRank: leadRank}
			}
		}
		if best != nil {
			byKey[t.Key] = best
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	c.rememberStoredRatings(ctx, gen, ratings)
	if len(byKey) == 0 {
		return nil, nil
	}

	if localLibrary {
		items := make([]core.Title, 0, len(byKey))
		for _, e := range byKey {
			items = append(items, e.title)
		}
		items, err = c.filterLocalSearchTitles(ctx, scope, items)
		if err != nil {
			return nil, err
		}
		admitted := make(map[core.RatingKey]*candidateEntry, len(items))
		for _, t := range items {
			admitted[t.Key] = byKey[t.Key]
		}
		byKey = admitted
	}

	// Hydrate visibility-relevant facts on movie/show candidates before
	// checking viewer/library visibility rules.
	cand := core.SearchCandidatesFrom(ctx)
	if cand == nil && core.SearchSummaryFacts(ctx) {
		cand = &core.SearchCandidates{Facts: core.VisibilityFacts}
	}
	windowFacts := c.policyFacts(c.visibilityFor(ctx))
	entries := make([]*candidateEntry, 0, len(byKey))
	var factRows []core.Title
	var factIdx []int
	for _, e := range byKey {
		idx := len(entries)
		entries = append(entries, e)
		if windowFacts != 0 && (e.title.Type == core.TypeMovie || e.title.Type == core.TypeShow) {
			factRows = append(factRows, e.title)
			factIdx = append(factIdx, idx)
		}
	}
	if len(factRows) > 0 {
		if err := c.hydrateFacts(ctx, factRows, windowFacts); err != nil {
			return nil, err
		}
		for j, idx := range factIdx {
			entries[idx].title = factRows[j]
		}
	}

	if !localLibrary && viewer != nil {
		policyRows := make([]core.Title, 0, len(entries))
		for _, entry := range entries {
			policyRows = append(policyRows, entry.title)
		}
		ctx = c.PrepareVisibilityEvidence(ctx, viewer, policyRows)
	}

	visFilter := c.visibilityFor(ctx)
	visible := entries[:0]
	for _, e := range entries {
		if localLibrary || c.visibleFor(ctx, visFilter, &e.title) {
			visible = append(visible, e)
		}
	}
	entries = visible
	if len(entries) == 0 {
		return nil, nil
	}

	if yearFilter != 0 {
		var yrMatched []*candidateEntry
		for _, e := range entries {
			if e.title.Year == yearFilter {
				yrMatched = append(yrMatched, e)
			}
		}
		if len(yrMatched) > 0 {
			entries = yrMatched
		}
	}

	// Optional viewer affinity tie-break kept strictly inside the person tier
	// band so it never crosses above exact title matches or pushes down titles.
	var affinity map[core.RatingKey]int
	if fn := core.SearchAffinity(ctx); fn != nil {
		akeys := make([]core.RatingKey, 0, len(entries))
		for _, e := range entries {
			if e.title.Type == core.TypeMovie || e.title.Type == core.TypeShow {
				akeys = append(akeys, e.title.Key)
			}
		}
		affinity = fn(ctx, akeys)
	}

	for _, e := range entries {
		normLead := min(max(e.leadRank, 0), 1.0)
		base, weight, rankPenalty, ceiling := personSearchBand(e.tier)
		score := base + weight*normLead - float64(e.personRank)*rankPenalty
		switch affinity[e.title.Key] {
		case core.AffinityViewer:
			score += 0.0006
		case core.AffinityServer:
			score += 0.0003
		}
		score = min(score, ceiling)
		if !c.inLibrary(e.title.Key) {
			score = outsideScore(score)
		}
		e.title.SearchScore = score
	}

	slices.SortFunc(entries, func(a, b *candidateEntry) int {
		if c := cmp.Compare(b.title.SearchScore, a.title.SearchScore); c != 0 {
			return c
		}
		if c := cmp.Compare(b.title.Popularity, a.title.Popularity); c != 0 {
			return c
		}
		return cmp.Compare(a.title.Key, b.title.Key)
	})
	if len(entries) > limit {
		entries = entries[:limit]
	}

	items := make([]core.Title, len(entries))
	partial := make(map[core.RatingKey]bool, len(entries))
	for i, e := range entries {
		items[i] = e.title
		if e.title.Type == core.TypeMovie || e.title.Type == core.TypeShow {
			partial[e.title.Key] = true
		}
	}

	if cand != nil {
		if err := c.finishCandidates(ctx, cand, items, partial, windowFacts, false); err != nil {
			return nil, err
		}
	} else {
		var keys []core.RatingKey
		var epIdx []int
		var eps []core.Title
		for i, t := range items {
			switch t.Type {
			case core.TypeMovie, core.TypeShow:
				keys = append(keys, t.Key)
			case core.TypeEpisode:
				epIdx = append(epIdx, i)
				eps = append(eps, t)
			}
		}
		if len(keys) > 0 {
			if core.SearchListFacts(ctx) {
				loaded, err := c.searchListRows(ctx, keys)
				if err != nil {
					return nil, err
				}
				for i, t := range items {
					if full, ok := loaded[t.Key]; ok {
						full.SearchScore = t.SearchScore
						items[i] = full
					}
				}
			} else {
				c.PreloadStored(ctx, keys)
				for i, t := range items {
					if t.Type != core.TypeMovie && t.Type != core.TypeShow {
						continue
					}
					if st, err := c.loadByKey(ctx, t.Key); err == nil {
						full := st.t
						full.SearchScore = t.SearchScore
						items[i] = full
					} else if !errors.Is(err, core.ErrNotFound) {
						return nil, err
					}
				}
			}
		}
		if len(eps) > 0 {
			if err := c.hydrateSlice(ctx, eps); err != nil {
				return nil, err
			}
			for j, idx := range epIdx {
				eps[j].SearchScore = items[idx].SearchScore
				items[idx] = eps[j]
			}
		}
	}
	if gateWhere != "" {
		c.rememberSearchShowEvidence(ctx, gen, items)
	}
	return items, nil
}
