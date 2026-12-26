package keep

import (
	"fmt"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"strings"
	"testing"
	"time"
)

func TestInventoryBatches(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: "abc"}))
	// More than one chunk per status, plus a late upgrade and an absent item.
	items := map[string]RouteStatus{}
	tx := must(db.BeginTx(ctx, nil))
	defer tx.Rollback()
	for i := range 1802 {
		id := fmt.Sprint(i)
		_, err := tx.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,status,origin,updated_at) VALUES(?,'p','a',?,'pending','added',1)`, h.ID, id)
		check(t, err)
		if i < 1800 {
			items[id] = routeStatuses[i%3]
		}
	}
	check(t, tx.Commit())
	start := must(s.StartRead(ctx, "p", "a"))
	items["1800"] = RoutePending
	check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "1800", Status: RoutePresent, Origin: OriginAdded}))
	check(t, s.CompleteRead(ctx, start, items))
	rs := must(s.Routes(ctx, h.ID, map[string]string{"p": "a"}))
	if len(rs) != 1802 {
		t.Fatal(len(rs))
	}
	for _, r := range rs {
		switch r.ItemID {
		case "1800":
			if r.Status != RoutePresent || r.Misses != 0 {
				t.Error("lost in-flight upgrade", r)
			}
		case "1801":
			if r.Status != RoutePending || r.Misses != 1 {
				t.Error("first miss", r)
			}
		default:
			if r.Status != items[r.ItemID] || r.SeenGeneration != 1 || r.Misses != 0 {
				t.Fatal(r)
			}
		}
	}
	ageRoutes(t, db)
	items["1800"] = RoutePresent
	check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), items))
	for _, r := range must(s.AllRoutes(ctx, h.ID)) {
		if (r.ItemID == "1801") != (r.Status == RouteGone) {
			t.Fatal("second miss", r)
		}
	}
}

func TestDueClock(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	now := must(s.DatabaseTime(ctx))
	add := func(n int64, status JobStatus, retry, wait time.Time) Job {
		k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(n)}, owner))
		return must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: status, RetryAt: retry, WaitUntil: wait}))
	}
	due := add(1, JobParked, now.Add(-time.Hour), now.Add(-time.Hour))
	add(2, JobQueued, now.Add(time.Hour), time.Time{})
	add(3, JobParked, time.Time{}, now.Add(time.Hour))
	for _, skew := range []time.Duration{-24 * time.Hour, 24 * time.Hour} {
		clock.t = now.Add(skew)
		jobs := must(s.DueJobs(ctx, 10))
		if len(jobs) != 1 || jobs[0].ID != due.ID {
			t.Errorf("skew %s: %v", skew, jobs)
		}
	}
	for _, limit := range []int{0, -1} {
		if jobs, err := s.DueJobs(ctx, limit); err != nil || len(jobs) != 0 {
			t.Errorf("limit %d: %v %v", limit, jobs, err)
		}
	}
}

func TestDuePlan(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobDone}))
	for range 11 {
		_, err := db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,created_at,updated_at)
 SELECT keep_id,title_key,keep_revision,binding_revision,kind,status,created_at,updated_at FROM keep_jobs`)
		check(t, err)
	}
	must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	_, err := db.ExecContext(ctx, "ANALYZE keep_jobs")
	check(t, err)
	pg := store.DialectOf(db) == store.Postgres
	explain := "EXPLAIN QUERY PLAN "
	if pg {
		explain = "EXPLAIN "
	}
	query := dueJobsSQL + limit(10)
	rows := must(db.QueryContext(ctx, explain+query))
	defer rows.Close()
	var plan string
	for rows.Next() {
		var line string
		if pg {
			check(t, rows.Scan(&line))
		} else {
			var id, parent, unused int
			check(t, rows.Scan(&id, &parent, &unused, &line))
		}
		plan += line + "\n"
	}
	check(t, rows.Err())
	t.Log(plan)
	if !strings.Contains(plan, "keep_jobs_due_at") || !strings.Contains(plan, "due_at") {
		t.Error("missing due index range")
	}
}
