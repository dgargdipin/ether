package store

import (
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/perftrace"
)

// A background turn for a write a request waits on is a client's write in
// disguise: the census counts it so its gates can fail it.
func TestCensusCountsBackgroundTurnsARequestWaitsOn(t *testing.T) {
	db, err := OpenPath(t.Context(), filepath.Join(t.TempDir(), "census.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE census_probe(id INTEGER)`); err != nil {
		t.Fatal(err)
	}
	c := StartCensus()
	defer c.Stop()
	write := func(origin string, request bool) {
		ctx := perftrace.WithOrigin(t.Context(), origin)
		if request {
			ctx, _ = WithQueryStats(ctx)
		}
		if _, err := db.ExecContext(MaintenanceWrite(ctx), `INSERT INTO census_probe(id) VALUES(1)`); err != nil {
			t.Fatal(err)
		}
	}
	write("census probe: request", true)
	write("census probe: detached", false)
	counts := map[string]int64{}
	for _, o := range c.Origins() {
		counts[o.Origin] = o.RequestBackgroundTurns
	}
	if counts["census probe: request"] != 1 || counts["census probe: detached"] != 0 {
		t.Fatalf("request background turns = %v", counts)
	}
}
