package clientlaunch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCompanionBundleUsesScopedAllowlist(t *testing.T) {
	const base = "https://ether.example/proxy"
	const parent = "https://app.example"
	now := time.Date(2026, 12, 3, 17, 0, 0, 0, time.UTC)
	var opened []string
	allowed := true
	service := Service{
		Now: func() time.Time { return now },
		Check: func(context.Context, int64, string) (Access, error) {
			if !allowed {
				return Access{}, errors.New("revoked")
			}
			return Access{}, nil
		},
		Open: func(_ context.Context, _ Access, _ Plan, name string) (Resource, error) {
			opened = append(opened, name)
			return Resource{Reader: testResource{bytes.NewReader([]byte("test asset"))}}, nil
		},
	}
	var plan Plan
	err := json.Unmarshal([]byte(`{
		"script":"player.mjs",
		"descriptor":{"titleId":"untrusted","data":"{launch}/data/sample","counter":9007199254740993},
		"companion":{"firstSlot":2,"lastSlot":4,"dir":"assets/companion","assets":["layout.css","input.js"],"configuration":{"profile":"wide"}},
		"menuActions":[{"id":"jump","label":"Jump","parameter":{"label":"Position","min":0,"max":10,"default":2}}]
	}`), &plan)
	if err != nil {
		t.Fatal(err)
	}
	response, err := service.Issue(42, "item", "title", plan, base, "https://ether.example", parent, "")
	if err != nil {
		t.Fatal(err)
	}
	var reply launchResponse
	if err := json.Unmarshal(response, &reply); err != nil {
		t.Fatal(err)
	}
	ticketURL := strings.TrimSuffix(reply.PlayerURL, "player/")
	if reply.Version != 1 || reply.TitleID != "title" ||
		!strings.HasPrefix(ticketURL, base+Prefix) || !reply.ExpiresAt.Equal(now.Add(lifetime)) ||
		!strings.Contains(string(reply.Payload), ticketURL+"data/sample") ||
		!strings.Contains(string(reply.Payload), "9007199254740993") ||
		reply.Companion == nil || reply.Companion.PageURL != ticketURL+"companion/index.html" ||
		reply.Companion.FirstSlot != 2 || reply.Companion.LastSlot != 4 ||
		len(reply.Companion.Assets) != 2 || string(reply.Companion.Configuration) != `{"profile":"wide"}` ||
		len(reply.MenuActions) != 1 || *reply.MenuActions[0].Parameter.Default != 2 {
		t.Fatalf("unexpected launch response: %s", response)
	}
	for _, tc := range []struct {
		name, method, origin, cors, mime string
		status                           int
	}{
		{"index.html", "GET", parent, parent, "text/html; charset=utf-8", 200},
		{"layout.css", "HEAD", parent, parent, "text/css; charset=utf-8", 200},
		{"input.js", "GET", "https://other.example", "", "text/javascript; charset=utf-8", 200},
		{"input.js", "GET", "null", "", "text/javascript; charset=utf-8", 200},
		{"other.js", "GET", parent, "", "text/plain; charset=utf-8", 404},
		{"sub/input.js", "GET", parent, "", "text/plain; charset=utf-8", 404},
		{"index.html", "PUT", parent, "", "", 405},
	} {
		req := httptest.NewRequest(tc.method, strings.TrimPrefix(ticketURL, base)+"companion/"+tc.name, nil)
		req.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		service.ServeHTTP(w, req)
		h := w.Header()
		if w.Code != tc.status || h.Get("Access-Control-Allow-Origin") != tc.cors ||
			h.Get("Access-Control-Allow-Credentials") != "" || h.Get("Content-Type") != tc.mime ||
			h.Get("Vary") != "Origin" {
			t.Fatalf("%s %s from %s: HTTP %d, headers %v", tc.method, tc.name, tc.origin, w.Code, h)
		}
	}
	if got := strings.Join(opened, ","); got != "companion/index.html,companion/layout.css,companion/input.js,companion/input.js" {
		t.Fatalf("opened unexpected assets: %s", got)
	}
	allowed = false
	now = now.Add(accessTTL)
	req := httptest.NewRequest("GET", strings.TrimPrefix(reply.Companion.PageURL, base), nil)
	req.Header.Set("Origin", parent)
	w := httptest.NewRecorder()
	service.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("revoked companion remains accessible: %d", w.Code)
	}
}

func TestLaunchRejectsInvalidCompanionAndMenu(t *testing.T) {
	service := Service{}
	for _, invalid := range []string{
		`"companion":{"firstSlot":1,"lastSlot":4,"dir":"assets"}`,
		`"companion":{"firstSlot":2,"lastSlot":4,"dir":"../assets"}`,
		`"companion":{"firstSlot":2,"lastSlot":4,"dir":"assets","assets":["nested/app.js"]}`,
		`"companion":{"firstSlot":2,"lastSlot":4,"dir":"assets","assets":["index.html"]}`,
		`"companion":{"firstSlot":2,"lastSlot":4,"dir":"assets","assets":["app.js","app.js"]}`,
		`"menuActions":[{"id":"action","label":"Action"},{"id":"action","label":"Duplicate"}]`,
		`"menuActions":[{"id":"action","label":"Action","parameter":{"label":"Index","min":1,"max":2,"default":3}}]`,
		`"menuActions":[{"id":"action","label":"Action","parameter":{"label":"Index","min":1,"max":2000,"default":2}}]`,
		`"menuActions":[{"id":"action","label":"Action","parameter":{"label":"Index","min":0,"max":1}}]`,
	} {
		var plan Plan
		if err := json.Unmarshal([]byte(`{"script":"player.mjs","descriptor":{},`+invalid+`}`), &plan); err != nil {
			t.Fatal(err)
		}
		if _, err := service.Issue(1, "item", "title", plan, "https://ether.example", "https://ether.example", "", ""); err == nil {
			t.Fatalf("accepted invalid plan: %s", invalid)
		}
	}
}
