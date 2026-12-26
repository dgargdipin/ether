package catalog

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"

	"github.com/braedonsaunders/ether/internal/store"
)

// searchCreditRanks supplies key and relevance columns to the title-page
// union. People-name candidates are bounded by the existing name index.
func (c *Catalog) searchCreditRanks(ctx context.Context, query string, types []core.MediaType) (string, []any, int, error) {
	var creditTypes []core.MediaType
	var mediaArgs []any
	for _, typ := range types {
		if (typ == core.TypeMovie || typ == core.TypeShow || typ == core.TypeEpisode) && !slices.Contains(creditTypes, typ) {
			creditTypes = append(creditTypes, typ)
			mediaArgs = append(mediaArgs, string(typ))
		}
	}
	if len(creditTypes) == 0 {
		return "", nil, 0, nil
	}
	sq := parseSearchQuery(query)
	matches, err := c.peopleSearchMatches(ctx, sq, false)
	year := 0
	if err == nil && len(matches) == 0 && sq.yearless != nil {
		matches, err = c.peopleSearchMatches(ctx, *sq.yearless, false)
		year = sq.year
	}
	if err != nil || len(matches) == 0 {
		return "", nil, 0, err
	}
	var sources []string
	var args []any
	postgres := store.DialectOf(c.db) == store.Postgres
	creditTitle := c.orderedJoin() + "catalog_titles t ON t.key=cr.key"
	winnerTitle := " JOIN catalog_titles t ON t.key=winner.key"
	if postgres {
		// The name match supplies the person, and the credit index supplies
		// their title keys. Keep both title joins as point lookups so the
		// planner cannot drive the capped credit read from the catalogue.
		creditTitle = " CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=cr.key OFFSET 0) AS t"
		winnerTitle = " CROSS JOIN LATERAL (SELECT popularity,vote_count FROM catalog_titles WHERE key=winner.key OFFSET 0) AS t"
	}
	gate, gateArgs := c.searchGateConds(ctx, "t")
	if _, local := localSearchScope(ctx); local || gate == "" {
		gate, gateArgs = "", nil
	} else {
		gate = " AND " + gate
	}
	for i, m := range matches {
		if i == maxPeopleForTitles || i != 0 && !m.exactOrNear() || i != 0 && !matches[0].exactOrNear() {
			break
		}
		base, weight, penalty, ceiling := personSearchBand(m.tier)
		capRows := secondaryPersonCreditCap
		if i == 0 && m.exactOrNear() {
			capRows = primaryPersonCreditCap
		}
		sources = append(sources, `SELECT * FROM (
			SELECT cr.key,CAST(? AS INTEGER) AS person_rank,
			CAST(? AS INTEGER) AS tier,cr.kind,cr.ord,cr.role,
			CAST(? AS DOUBLE PRECISION) AS base,CAST(? AS DOUBLE PRECISION) AS scale,
			CAST(? AS DOUBLE PRECISION) AS penalty,CAST(? AS DOUBLE PRECISION) AS ceiling
			FROM catalog_credits cr`+creditTitle+`
			WHERE cr.person_tmdb=? AND t.adult=0 AND `+searchWithoutAlias("t.key")+`
			AND t.type IN (`+placeholders(len(mediaArgs))+`)`+gate+`
			ORDER BY cr.key LIMIT ?
		) AS person_`+strconv.Itoa(i))
		args = append(args, i, int(m.tier), base, weight, penalty, ceiling, m.TMDB)
		args = append(args, mediaArgs...)
		args = append(args, gateArgs...)
		args = append(args, capRows)
	}
	// LOG is base ten in both engines. Scalar min/max vary by dialect.
	minimum, maximum := "MIN", "MAX"
	if postgres {
		minimum, maximum = "LEAST", "GREATEST"
	}
	popularity := minimum + "(1,LOG(1+" + maximum + "(0,t.popularity))/2.5)*0.02+" +
		minimum + "(1,LOG(1+" + maximum + "(0,t.vote_count))/4.6)*0.08"
	lead := "(" + popularity + ")*7.0+0.30"
	role := "LOWER(TRIM(role))"
	roleWeight := `CASE kind
		WHEN 'director' THEN 1.00
		WHEN 'writer' THEN 0.86
		WHEN 'crew' THEN 0.70
		WHEN 'cast' THEN CASE
			WHEN ` + role + ` IN ('self','himself','herself','themselves')
				OR ` + role + ` LIKE 'self -%' OR ` + role + ` LIKE 'self (%'
				OR ` + role + ` LIKE 'himself -%' OR ` + role + ` LIKE 'himself (%'
				OR ` + role + ` LIKE 'herself -%' OR ` + role + ` LIKE 'herself (%'
				OR ` + role + ` LIKE '%archive footage%' OR ` + role + ` LIKE '%uncredited%' THEN 0.15
			WHEN ord<=2 THEN 1.00-` + maximum + `(ord,0)*0.03
			WHEN ord<=7 THEN 0.82-(ord-3)*0.04
			WHEN ord<=15 THEN 0.48 ELSE 0.20 END
		ELSE 0.40 END`
	sql := `credit_hits AS (
		` + strings.Join(sources, " UNION ALL ") + `
	), credit_roles AS (
		SELECT key,person_rank,tier,base,scale,penalty,ceiling,MAX(` + roleWeight + `) AS weight
		FROM credit_hits GROUP BY key,person_rank,tier,base,scale,penalty,ceiling
	), credit_winners AS (
		SELECT credit_roles.*,
			ROW_NUMBER() OVER (PARTITION BY key ORDER BY tier DESC,person_rank) AS pick
		FROM credit_roles
	), credit_ranks AS (
		SELECT winner.key, CAST(0 AS INTEGER) AS name_rank,winner.tier,winner.ceiling,
			winner.base+winner.scale*winner.weight*(` + lead + `)-winner.person_rank*winner.penalty AS score
		FROM credit_winners winner` + winnerTitle + ` WHERE winner.pick=1
	)`
	return sql, args, year, nil
}

// searchCreditFilter follows the search card's credit kind and displayed
// name. Negative predicates still admit titles with no such credits.
func (c *Catalog) searchCreditFilter(credit core.CreditFilter) (string, []any) {
	var match []string
	var args []any
	if len(credit.People) > 0 {
		match = append(match, "cr.person_tmdb IN ("+placeholders(len(credit.People))+")")
		for _, person := range credit.People {
			args = append(args, person)
		}
	}
	if len(credit.Names) > 0 {
		var names []string
		d := store.DialectOf(c.db)
		for _, name := range credit.Names {
			folded := strings.ToLower(strings.TrimSpace(name))
			names = append(names, store.FoldEqSQL(d, "TRIM(cr.name)", folded))
			args = append(args, folded)
		}
		match = append(match, "("+strings.Join(names, " OR ")+")")
	}
	if len(match) == 0 {
		return "", nil
	}
	where := "cr.key=t.key AND (" + strings.Join(match, " OR ") + ")"
	switch credit.Kind {
	case "cast", "writer", "director", "crew":
		where += " AND cr.kind=?"
		args = append(args, credit.Kind)
	}
	op := "EXISTS"
	if credit.Exclude {
		op = "NOT EXISTS"
	}
	return op + " (SELECT 1 FROM catalog_credits cr WHERE " + where + " LIMIT 1 OFFSET 0)", args
}
