package cardigann

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPlaySessionParity(t *testing.T) {
	for _, tc := range []struct {
		mode   string
		logins int
	}{{"cold", 1}, {"restored", 1}, {"expired", 2}} {
		t.Run(tc.mode, func(t *testing.T) {
			site := newPrivateSite(t)
			sessions := &sessionStore{now: func() time.Time { return testNow }}
			fresh := func() *Runner {
				return testRunner(t, loadDef(t, "private.yml"), site.srv.URL, runnerSetup{settings: aliceSettings, sessions: sessions})
			}
			search := func(r *Runner) {
				t.Helper()
				rows, err := r.Search(core.WithExplicitPlay(t.Context()), core.SearchRequest{Type: core.TypeMovie, Title: "Private Film", Year: 2020}, nil, nil, nil)
				if err != nil || len(rows) != 1 || rows[0].Name != "Private.Film.2020.1080p" {
					t.Fatal(rows, err)
				}
			}
			r := fresh()
			search(r)
			if tc.mode != "cold" {
				r = fresh()
			}
			if tc.mode == "expired" {
				site.expire()
			}
			search(r)
			if site.loginCount() != tc.logins {
				t.Fatal(site.loginCount())
			}
		})
	}
}
