package safety

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresTitlePolicyBatchSeeksLiveKeys(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("PostgreSQL title policy batch")
	}
	ctx := t.Context()
	db := store.OpenTest(t)
	db.SetMaxOpenConns(1)
	db.SetConnMaxIdleTime(0)
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`CREATE TEMP TABLE collections_specs (id BIGINT PRIMARY KEY, owner_user_id BIGINT NOT NULL, builtin INTEGER NOT NULL, spec_json TEXT NOT NULL)`)
	exec(`CREATE TEMP TABLE collections_members (spec_id BIGINT NOT NULL, pos INTEGER NOT NULL, key BIGINT NOT NULL, shared INTEGER NOT NULL, PRIMARY KEY (spec_id,pos))`)
	exec(`CREATE INDEX collections_members_title ON collections_members(key)`)
	exec(`CREATE TEMP TABLE catalog_owner_tags (key BIGINT NOT NULL, tag TEXT NOT NULL, PRIMARY KEY(key,tag))`)
	exec(`CREATE INDEX catalog_owner_tags_value ON catalog_owner_tags(tag,key)`)
	exec(`INSERT INTO collections_specs VALUES (1,0,0,'{"name":" FaMiLy "}'), (2,0,0,'{"name":"Other"}')`)
	exec(`INSERT INTO collections_members VALUES (1,0,21,1)`)
	exec(`INSERT INTO collections_members SELECT 2,n,21,1 FROM generate_series(1,256) n`)
	exec(`INSERT INTO collections_members SELECT 2,n,10000+n,1 FROM generate_series(257,8192) n`)
	exec(`INSERT INTO catalog_owner_tags VALUES (102,'hidden'), (999,'family')`)
	exec(`INSERT INTO catalog_owner_tags SELECT 10000+n,'hidden' FROM generate_series(1,8192) n`)
	exec(`ANALYZE pg_temp.collections_specs, pg_temp.collections_members, pg_temp.catalog_owner_tags`)

	facts := make([]labelFacts, 128)
	for i := range facts {
		facts[i] = labelFacts{key: core.RatingKey(100 + i), parent: 21, name: "Family"}
	}
	facts[0].name = "Other"
	facts[1].name = ""
	s := Service{db: db, ownerCollectionLabels: true}
	filter := compiledFilter{allowLabels: []string{" FAMILY "}, denyLabels: []string{"Hidden"}}
	check := func(member, blank bool) {
		t.Helper()
		batch, err := s.queryLabelDecisions(ctx, filter, facts)
		if err != nil || len(batch) != len(facts) {
			t.Fatalf("batch returned %d decisions: %v", len(batch), err)
		}
		for i, fact := range facts {
			want := i != 2
			if i == 0 {
				want = member
			} else if i == 1 {
				want = blank
			}
			if batch[fact] != want {
				t.Errorf("episode %d allowed = %t, want %t", fact.key, batch[fact], want)
			}
		}
	}
	check(true, true)

	query, args := s.labelBatchQuery(filter, facts)
	var raw []byte
	if err := db.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	type node struct {
		Relation string  `json:"Relation Name"`
		Loops    float64 `json:"Actual Loops"`
		Rows     float64 `json:"Actual Rows"`
		Filtered float64 `json:"Rows Removed by Filter"`
		Recheck  float64 `json:"Rows Removed by Index Recheck"`
		Plans    []node
	}
	var plan []struct{ Plan node }
	if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 {
		t.Fatalf("invalid label batch plan %s: %v", raw, err)
	}
	var memberLoops, memberReads, tagReads float64
	var visit func(node)
	visit = func(n node) {
		reads := n.Loops * (n.Rows + n.Filtered + n.Recheck)
		switch n.Relation {
		case "collections_members":
			memberLoops += n.Loops
			memberReads += reads
		case "catalog_owner_tags":
			tagReads += reads
		}
		for _, child := range n.Plans {
			visit(child)
		}
	}
	visit(plan[0].Plan)
	if memberLoops != 2 || memberReads > 2*257 || tagReads > 128 {
		t.Fatalf("expected one membership probe per clause and keyed tag probes, got %.0f member loops, %.0f member reads, %.0f tag reads in %s",
			memberLoops, memberReads, tagReads, raw)
	}

	exec(`UPDATE collections_members SET shared=0 WHERE spec_id=1 AND key=21`)
	check(false, false)
	exec(`DELETE FROM catalog_owner_tags WHERE key=999 AND tag='family'`)
	check(false, true)
	exec(`INSERT INTO catalog_owner_tags VALUES (21,'family')`)
	check(true, true)
}
