package cardigann

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepSolvePreservesSession(t *testing.T) {
	for _, who := range []string{"Play", "Keep"} {
		for _, restored := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restored=%t", who, restored), func(t *testing.T) { renewClearance(t, who, restored) })
		}
	}
}
func renewClearance(t *testing.T, who string, restored bool) {
	var mu sync.Mutex
	var seenSessions []string
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess := ""
		if c, err := r.Cookie("session"); err == nil {
			sess = c.Value
		}
		mu.Lock()
		seenSessions = append(seenSessions, fmt.Sprintf("%s ua=%s", sess, r.UserAgent()))
		mu.Unlock()
		c, err := r.Cookie("cf_clearance")
		if err != nil || c.Value != "solved" || r.UserAgent() != "SolverBrowser/1.0" {
			w.Header().Set("Server", "cloudflare")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, challengePage)
			return
		}
		fmt.Fprint(w, `<ul><li><span>Film 2020 1080p</span><a href="magnet:?xt=urn:btih:abababababababababababababababababababab">m</a></li></ul>`)
	}))
	defer site.Close()
	flareCalls := 0
	flare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		flareCalls++
		mu.Unlock()
		host := strings.TrimPrefix(site.URL, "http://")
		host = host[:strings.IndexByte(host, ':')]
		// The solver's browser is not signed in: the site hands it a fresh
		// anonymous session cookie alongside the clearance cookie.
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "solution": map[string]any{
			"url": in["url"], "status": 200, "userAgent": "SolverBrowser/1.0", "response": "<html></html>",
			"cookies": []map[string]any{
				{"name": "cf_clearance", "value": "solved", "domain": "." + host, "path": "/"},
				{"name": "session", "value": "anonymous", "domain": "." + host, "path": "/"},
			},
		}})
	}))
	defer flare.Close()
	r := testRunner(t, loadDef(t, "cf.yml"), site.URL, runnerSetup{flare: flare.URL})
	r.http.importCookies(r.site, []savedCookie{{Name: "session", Value: "signed-in"}})
	r.setLoggedIn(true)
	if restored {
		r.http.importCookies(r.site, []savedCookie{{Name: "cf_clearance", Value: "stale"}})
	} else {
		r.http.jar.SetCookies(r.site, []*http.Cookie{{Name: "cf_clearance", Value: "stale", Path: "/", MaxAge: 3600}})
	}

	keep := core.WithIndexerPurpose(core.WithKeptBackground(t.Context()), core.IndexerPurposeKeep)
	if who == "Play" {
		keep = core.WithExplicitPlay(t.Context())
	}
	rows, err := r.Search(keep, core.SearchRequest{Type: core.TypeMovie, Title: "Film"}, nil, nil, nil)
	if err != nil || len(rows) != 1 {
		t.Fatalf("%s rows %d, err %v", who, len(rows), err)
	}
	rows, err = r.Search(core.WithExplicitPlay(t.Context()), core.SearchRequest{Type: core.TypeMovie, Title: "Film 2"}, nil, nil, nil)
	mu.Lock()
	defer mu.Unlock()
	if err != nil || len(rows) != 1 || flareCalls != 1 || len(seenSessions) != 3 || seenSessions[1] != "signed-in ua=SolverBrowser/1.0" || seenSessions[2] != seenSessions[1] {
		t.Fatalf("Play rows %d, err %v, solves %d, sessions %v", len(rows), err, flareCalls, seenSessions)
	}
}

func TestSolverCookieMerge(t *testing.T) {
	for _, who := range []string{"Play", "Keep"} {
		for _, logged := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/logged=%t", who, logged), func(t *testing.T) {
				r := testRunner(t, loadDef(t, "cf.yml"), "https://sub.site.invalid/", runnerSetup{})
				r.http.importCookies(r.site, []savedCookie{{Name: "session", Value: "existing"}, {Name: "cf_old", Value: "existing"}})
				r.http.jar.SetCookies(r.site, []*http.Cookie{
					{Name: "hidden", Value: "signed", Path: "/account"},
					{Name: "__cf_old", Value: "stale", Path: "/"},
					{Name: "__ddg_old", Value: "stale", Path: "/"},
				})
				r.setLoggedIn(logged)
				r.http.flareHC = &http.Client{Transport: keepTransport(func(*http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					w.WriteString(`{"status":"ok","solution":{"cookies":[
 {"name":"session","value":"anonymous","path":"/"},
 {"name":"session","value":"scoped","path":"/catalog"},
 {"name":"session","value":"parent","domain":".site.invalid","path":"/"},
 {"name":"hidden","value":"shadow","path":"/catalog"},
 {"name":"__cf_old","value":"fresh","path":"/"},
 {"name":"__ddg_old","value":"fresh","path":"/"},
 {"name":"cf_old","value":"replacement","path":"/"},
 {"name":"new_cookie","value":"new","path":"/"}
 ]}}`)
					return w.Result(), nil
				})}
				ctx := core.WithExplicitPlay(t.Context())
				if who == "Keep" {
					ctx = core.WithKeptBackground(t.Context())
				}
				if _, err := r.http.solve(ctx, "https://solver.invalid", r.site.String()); err != nil {
					t.Fatal(err)
				}
				req, _ := http.NewRequest(http.MethodGet, "https://sub.site.invalid/catalog", nil)
				got := map[string]string{}
				for _, c := range r.http.jar.Cookies(req.URL) {
					got[c.Name] += c.Value
				}
				session, hidden := "scopedanonymousparent", "shadow"
				if logged {
					session, hidden = "existing", ""
				}
				if got["session"] != session || got["hidden"] != hidden || got["cf_old"] != "replacement" || got["__cf_old"] != "fresh" || got["__ddg_old"] != "fresh" || got["new_cookie"] != "new" {
					t.Errorf("cookies %v", got)
				}
			})
		}
	}
}

// A solve looks only at remembered cookie scopes that the solved host can
// see. A login kept for another host is neither dropped nor used to protect
// a name on this one, so a later solve on that host still keeps it.
func TestSolverCookieMergeOtherHost(t *testing.T) {
	// A sibling host, and the parent's own host-only cookie, which the
	// solved subdomain cannot see either.
	for _, host := range []string{"other.site.invalid", "site.invalid"} {
		for _, who := range []string{"Play", "Keep"} {
			t.Run(host+"/"+who, func(t *testing.T) {
				solverCookieMergeOtherHost(t, host, who)
			})
		}
	}
}

// solverCookieMergeOtherHost keeps a login on host through solves on the
// runner's own subdomain and then on host.
func solverCookieMergeOtherHost(t *testing.T, host, who string) {
	r := testRunner(t, loadDef(t, "cf.yml"), "https://sub.site.invalid/", runnerSetup{})
	other, _ := url.Parse("https://" + host + "/")
	r.http.jar.SetCookies(other, []*http.Cookie{{Name: "remember", Value: "login", Path: "/"}})
	r.setLoggedIn(true)
	solves := 0
	r.http.flareHC = &http.Client{Transport: keepTransport(func(*http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		solves++
		if solves == 1 {
			w.WriteString(`{"status":"ok","solution":{"cookies":[{"name":"cf_clearance","value":"fresh","path":"/"}]}}`)
		} else {
			w.WriteString(`{"status":"ok","solution":{"cookies":[{"name":"remember","value":"anonymous","path":"/"}]}}`)
		}
		return w.Result(), nil
	})}
	ctx := core.WithExplicitPlay(t.Context())
	if who == "Keep" {
		ctx = core.WithKeptBackground(t.Context())
	}
	value := func(u string, name string) string {
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		for _, c := range r.http.jar.Cookies(req.URL) {
			if c.Name == name {
				return c.Value
			}
		}
		return ""
	}
	if _, err := r.http.solve(ctx, "https://solver.invalid", r.site.String()); err != nil {
		t.Fatal(err)
	}
	if got := value("https://sub.site.invalid/", "cf_clearance"); got != "fresh" {
		t.Errorf("this host: cf_clearance=%q", got)
	}
	if _, err := r.http.solve(ctx, "https://solver.invalid", other.String()); err != nil {
		t.Fatal(err)
	}
	if got := value(other.String(), "remember"); got != "login" {
		t.Errorf("other host lost its login: remember=%q", got)
	}
}
