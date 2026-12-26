package debrid

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// The sweep with the database in each state, against the request
// sequences recorded on the code before claims. With the database working,
// stuck or failing, every case sends the same requests and ends with the
// same torrent and error as before claims, and finishes while the writer
// is still stuck. Each add leaves one row once the writer runs (none when
// the table fails).
func TestClaimsSweep(t *testing.T) {
	raw, err := os.ReadFile("testdata/claims_sweep.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]sweepResult
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	for _, c := range sweepCases() {
		t.Run(c.name(), func(t *testing.T) {
			t.Parallel()
			want, ok := golden[c.name()]
			if !ok {
				t.Fatal("no recorded sequence")
			}
			for _, db := range []string{"ok", "stuck", "failing"} {
				t.Run(db, func(t *testing.T) {
					var release func()
					parked := func() string { return "" }
					t.Cleanup(func() { parked() })
					seeded := 0
					before := func(env *sweepEnv) {
						flushClaims(t, env.svc.claims)
						seeded = countClaims(t, env.db)
						switch db {
						case "stuck":
							release = stallWriter(t, env.svc.claims)
							parked = watchClaimHooks() // no add may wait in a claim hook
						case "failing":
							if _, err := env.db.Exec(`DROP TABLE debrid_claims`); err != nil {
								t.Fatal(err)
							}
						}
					}
					env, got := runSweepCase(t, c, func(o *Options) { o.InstallID = claimTestInstall }, before)
					if where := parked(); where != "" {
						t.Fatalf("an add waited in a claim hook with the writer stuck:\n%s", where)
					}
					if release != nil {
						// Finished with the writer still stuck: nothing waited for it.
						if n := countClaims(t, env.db); n != seeded {
							t.Errorf("%d rows written while the writer was stuck", n-seeded)
						}
						release()
					}
					if !slices.Equal(got.Requests, want.Requests) || got.Torrent != want.Torrent || got.Err != want.Err {
						t.Fatalf("got %+v\nwant %+v", got, want)
					}
					if db == "failing" {
						return
					}
					flushClaims(t, env.svc.claims)
					adds := 0
					for _, line := range want.Requests {
						if isAddRequest(line) {
							adds++
						}
					}
					if n := countClaims(t, env.db) - seeded; n != adds {
						t.Fatalf("%d claims for %d adds", n, adds)
					}
				})
			}
		})
	}
}

func init() {
	baseClaimCheck = func(t *testing.T, svc *Service, adds int) {
		t.Helper()
		flushClaims(t, svc.claims)
		if n := countClaims(t, svc.claims.db); n != adds {
			t.Errorf("%d claims, want %d", n, adds)
		}
	}
}

func isAddRequest(line string) bool {
	method, path, _ := strings.Cut(requestPath(line), " ")
	return endpointClass(apiRequest{method: method, path: path}) == "add" || path == "/v1/streams"
}
