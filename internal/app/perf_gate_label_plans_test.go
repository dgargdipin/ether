package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var perfShareLabelIndexes = []string{
	"catalog_owner_tags_value",
	"sqlite_autoindex_catalog_owner_tags_1",
	"collections_members_title",
	"collections_members_title_match",
	"collections_members_profile_lookup",
}

// logPerfShareLabelPlans runs after the request replay. It uses the stored
// restricted viewer and a bounded title page from the same database, then
// explains the actual batch SQL with the arguments captured in memory.
func logPerfShareLabelPlans(t *testing.T, parent context.Context, a *App, scale string, viewerID int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	viewer, err := a.users.PolicyUser(ctx, viewerID)
	if err != nil || viewer == nil {
		t.Logf("%s share-label plan unavailable: restricted viewer", scale)
		return
	}
	var statTable bool
	if err := a.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='sqlite_stat1')`).Scan(&statTable); err != nil {
		t.Logf("%s share-label planner statistics unavailable", scale)
	} else {
		t.Logf("%s share-label sqlite_stat1 present=%t", scale, statTable)
	}
	if statTable {
		for _, table := range []string{"catalog_owner_tags", "collections_members", "collections_specs"} {
			var hasStats bool
			if err := a.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_stat1 WHERE tbl=?)`, table).Scan(&hasStats); err != nil {
				t.Logf("%s share-label table=%s stats unavailable", scale, table)
				continue
			}
			t.Logf("%s share-label table=%s stats=%t", scale, table, hasStats)
		}
	}
	for _, index := range perfShareLabelIndexes {
		var present, hasStats bool
		err := a.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='index' AND name=?)`, index).Scan(&present)
		if err == nil && present && statTable {
			err = a.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_stat1 WHERE idx=?)`, index).Scan(&hasStats)
		}
		if err != nil {
			t.Logf("%s share-label index=%s inventory unavailable", scale, index)
			continue
		}
		t.Logf("%s share-label index=%s present=%t stats=%t", scale, index, present, hasStats)
	}
	for _, sample := range []struct {
		media core.MediaType
		first core.RatingKey
	}{
		{core.TypeMovie, core.MovieKey(1)},
		{core.TypeEpisode, core.EpisodeKey(1, 1, 1)},
	} {
		if !logPerfShareLabelSample(t, ctx, a, scale, viewer, sample.media, sample.first) {
			t.Logf("%s share-label plan media=%s unavailable", scale, sample.media)
		}
	}
}

func logPerfShareLabelSample(t *testing.T, ctx context.Context, a *App, scale string, viewer *core.User, media core.MediaType, first core.RatingKey) bool {
	t.Helper()
	rows, err := a.db.QueryContext(ctx, `SELECT key,show_key,collection_name FROM catalog_titles WHERE key>=? AND type=? ORDER BY key LIMIT 12`, first, media)
	if err != nil {
		return false
	}
	var titles []core.Title
	for rows.Next() {
		title := core.Title{Type: media}
		if err := rows.Scan(&title.Key, &title.ShowKey, &title.CollectionName); err != nil {
			rows.Close()
			return false
		}
		titles = append(titles, title)
	}
	if err := rows.Close(); err != nil || rows.Err() != nil || len(titles) == 0 {
		return false
	}
	captureCtx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	statsCtx, stats := store.WithQueryStats(captureCtx)
	func() {
		store.CaptureStatementArgs(true)
		defer store.CaptureStatementArgs(false)
		a.safety.PrepareTitlePolicy(statsCtx, viewer, titles)
	}()
	cancel()
	for _, statement := range stats.Statements() {
		if !strings.HasPrefix(statement.SQL, "WITH facts(name,title_key,show_key) AS (") || len(statement.Args) == 0 {
			continue
		}
		plan, err := a.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+statement.SQL, statement.Args[0]...)
		if err != nil {
			return false
		}
		defer plan.Close()
		printed := false
		for plan.Next() {
			var node, parent, unused int
			var detail string
			if err := plan.Scan(&node, &parent, &unused, &detail); err != nil {
				return false
			}
			t.Logf("%s share-label plan media=%s node=%d parent=%d %s", scale, media, node, parent, safeShareLabelPlanDetail(detail))
			printed = true
		}
		return printed && plan.Err() == nil
	}
	return false
}

func safeShareLabelPlanDetail(detail string) string {
	fields := strings.Fields(detail)
	if len(fields) >= 2 && (fields[0] == "SEARCH" || fields[0] == "SCAN") {
		relation := "other"
		switch fields[1] {
		case "ot", "cm", "cs", "label", "facts", "json_each":
			relation = fields[1]
		}
		index := "none"
		if strings.Contains(detail, "USING INTEGER PRIMARY KEY") {
			index = "integer-primary-key"
		}
		if strings.Contains(detail, "USING AUTOMATIC") {
			index = "automatic"
		}
		for _, word := range fields[2:] {
			for _, name := range perfShareLabelIndexes {
				if word == name {
					index = name
				}
			}
		}
		return fmt.Sprintf("%s %s index=%s key-equality=%t tag-equality=%t", fields[0], relation, index,
			strings.Contains(detail, "key=?") || strings.Contains(detail, "rowid=?"), strings.Contains(detail, "tag=?"))
	}
	for _, operation := range []string{"CORRELATED SCALAR SUBQUERY", "SCALAR SUBQUERY", "LIST SUBQUERY", "CO-ROUTINE", "MATERIALIZE", "USE TEMP B-TREE"} {
		if strings.HasPrefix(detail, operation) {
			return operation
		}
	}
	return "other"
}

func TestPerfShareLabelPlanDetailOmitsValues(t *testing.T) {
	for detail, want := range map[string]string{
		"SEARCH ot USING COVERING INDEX sqlite_autoindex_catalog_owner_tags_1 (key=? AND tag=?)": "SEARCH ot index=sqlite_autoindex_catalog_owner_tags_1 key-equality=true tag-equality=true",
		"SEARCH cs USING INTEGER PRIMARY KEY (rowid=?)":                                          "SEARCH cs index=integer-primary-key key-equality=true tag-equality=false",
		"SEARCH private_table USING INDEX private_name (key='private-value')":                    "SEARCH other index=none key-equality=false tag-equality=false",
		"CORRELATED SCALAR SUBQUERY 8":                                                           "CORRELATED SCALAR SUBQUERY",
	} {
		if got := safeShareLabelPlanDetail(detail); got != want {
			t.Errorf("normalized plan = %q, want %q", got, want)
		}
	}
}
