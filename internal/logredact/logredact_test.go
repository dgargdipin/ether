package logredact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"
)

const secret = "s3cr3tVALUE42"

func TestStringRemovesCredentials(t *testing.T) {
	for _, in := range []string{
		"GET /library/sections?X-Plex-Token=" + secret + "&type=1",
		"GET /ether/?setup=" + secret,
		"GET /ether/?%73etup=" + secret,
		"GET /library/sections?%58-Plex-Token=" + secret,
		"GET /library/sections?x%2Dplex%2Dtoken=" + secret,
		"GET /library/sections?%2558-Plex-Token=" + secret,
		"GET /library/sections?X_PLEX_TOKEN=" + secret,
		`Get "https://indexer.example/api?t=search&apikey=` + secret + `&q=x": dial tcp: i/o timeout`,
		"https://api.themoviedb.org/3/movie/1?api_key=" + secret,
		"nntps://user:" + secret + "@news.example:563",
		"https://user:" + secret + "@debrid.example/api",
		"Authorization: Bearer " + secret,
		"request headers map[Authorization:[Bearer " + secret + "] Accept:[*/*]]",
		"Authorization: " + secret,
		"authorization=Basic " + secret,
		"X-Plex-Token: " + secret,
		"map[X-Plex-Token:[" + secret + "]]",
		"Cookie: session=" + secret + "; theme=dark",
		`{"username":"owner","password":"` + secret + `","port":563}`,
		`{"apiKey": "` + secret + `"}`,
		"login failed token=" + secret,
		"exchanged for ether-admin-" + secret,
		"delegated ether-cast-" + secret,
		"recovery session ether-recovery-" + secret,
		"X-Ether-Recovery-Token: " + secret,
		"map[X-Ether-Recovery-Token:[" + secret + "]]",
		"rss https://tracker.example/rss?passkey=" + secret,
		"url=https://x.example/?apikey=" + secret,
		`time=2026-10-30T09:00:00Z level=WARN msg=fetch url="https://x.example/api?t=search&apikey=` + secret + `"`,
	} {
		out := String(in)
		if strings.Contains(out, secret) {
			t.Errorf("leaked: %q -> %q", in, out)
		}
		if !strings.Contains(out, Mask) {
			t.Errorf("no mask: %q -> %q", in, out)
		}
	}
}

func TestStringLeavesBenignTextAlone(t *testing.T) {
	for _, in := range []string{
		"listening on :32400",
		"GET /library/metadata/4000013990010003?includeGuids=1&X-Plex-Product=Plex%20Web",
		"https://api.themoviedb.org/3/tv/1399?language=en-US&append_to_response=credits",
		"token=",
		"tokens=12 remaining=3",
		"tokenRejected=false",
		"plex.tv authorization: unauthorized",
		"https://news.example:563 user=owner",
		"segment cache over budget: used=10 budget=5",
		"cookie banner dismissed",
		"Bearer",
		`{"title":"Breaking: the key=value story"}`,
		"",
	} {
		if out := String(in); out != in {
			t.Errorf("changed benign text: %q -> %q", in, out)
		}
	}
}

func TestStringIsIdempotent(t *testing.T) {
	in := "GET /x?X-Plex-Token=" + secret + " Authorization: Bearer " + secret
	once := String(in)
	if twice := String(once); twice != once {
		t.Fatalf("%q then %q", once, twice)
	}
}

type stringer string

func (s stringer) String() string { return string(s) }

func TestHandlerScrubsEveryPart(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(Handler(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	u, _ := url.Parse("https://indexer.example/api?apikey=" + secret)
	log = log.With("password", secret, slog.Group("conn", "url", "nntp://u:"+secret+"@h"))
	log.WithGroup("req").Info("request to https://x.example/?token="+secret+" failed",
		"err", errors.New(`Get "https://x.example/?X-Plex-Token=`+secret+`": EOF`),
		"wrapped", fmt.Errorf("retry: %w", errors.New("Authorization: Bearer "+secret)),
		"url", u,
		"stringer", stringer("ether-admin-"+secret),
		"body", []byte(`{"token":"`+secret+`"}`),
		"X-Plex-Token", secret,
		slog.Group("headers", "Authorization", "Bearer "+secret, "Accept", "*/*"),
		"token", false,
		"tokens", 3,
		"elapsed", time.Second,
		"path", "/library/sections",
	)
	out := buf.String()
	if strings.Contains(out, secret) {
		t.Fatalf("leaked:\n%s", out)
	}
	for _, keep := range []string{"req.token=false", "req.tokens=3", "req.elapsed=1s", "req.path=/library/sections", "req.headers.Accept=*/*", "conn.url=nntp://u:[redacted]@h"} {
		if !strings.Contains(out, keep) {
			t.Errorf("lost %q:\n%s", keep, out)
		}
	}
}

func TestHandlerKeepsLevelsAndBenignAttrs(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(Handler(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	log.Info("dropped")
	log.Warn("kept", "count", 2, "title", "The Show S01E03")
	if out := buf.String(); strings.Contains(out, "dropped") || !strings.Contains(out, `msg=kept count=2 title="The Show S01E03"`) {
		t.Fatalf("%s", out)
	}
}

func TestEtherCredentialNames(t *testing.T) {
	for _, name := range []string{"X-Ether-Stream-Token", "X-Ether-Read-Token", "X-Ether-Resolve-Token", "X-Ether-Viewer-Token", "stream_token", "read_token", "resolve_token", "viewer_token", "X-Plex-Token", "api_key", "X-Ether-Admin-Token", "X-Ether-Recovery-Token", "plugin_token", "share_token", "download_token"} {
		for _, input := range []string{"/path?" + name + "=credential123", name + "=credential123", `{"` + name + `":"credential123"}`} {
			if got := String(input); strings.Contains(got, "credential123") {
				t.Errorf("%q leaked: %q", input, got)
			}
		}
	}
}

func TestCapabilityShapesAreRedacted(t *testing.T) {
	const secret = "sensitiveValue_12345"
	inputs := []string{
		"/stremio/" + secret + "/manifest.json", "/m3u/" + secret + "/playlist.m3u",
		"/stremio/image/" + secret, "/m3u/image/" + secret, "/silo/api/v2/images/" + secret,
		"/ether/api/addon-relay/" + secret + "/configure", "/src/session/" + secret,
		"/sessions/lazy/" + secret + "/file", "/sessions/media/session/" + secret + "/file",
		"https://adapter.example/prefix/kodi/.ether-art/" + secret,
		"X-Ether-Plugin-Credential: " + secret, "X-Ether-Resolve-Token: " + secret, "map[X-Ether-Resolve-Token:[" + secret + "]]",
		"X-Ether-Viewer-Token: " + secret, "map[X-Ether-Viewer-Token:[" + secret + "]]",
		"X-Ether-Backup-Password: " + secret, "X-Ether-Pick: " + secret,
		"X-Emby-Token: " + secret, "X-MediaBrowser-Token: " + secret, "X-Room-Token: " + secret,
		"Authorization: MediaBrowser Client=TV, Token=\"" + secret + "\"",
		"Sec-WebSocket-Protocol: ether-credential." + secret,
		"Sec-WebSocket-Protocol: silo.ticket." + secret,
		"credential=eg1_" + secret, "refresh_token=er1_" + secret, "ea1_" + secret,
		"?tag=" + secret, `{"ImageTags":{"Primary":"` + secret + `"}}`, `{"BackdropImageTags":["` + secret + `"]}`, `{"device_code":"` + secret + `"}`, "?OpenToken=" + secret, "?code=" + secret, "?code_verifier=" + secret,
		"#invite=" + secret, `{"join_token":"` + secret + `","room_access_token":"` + secret + `","ticket":"` + secret + `"}`,
	}
	for _, input := range inputs {
		if got := String(input); strings.Contains(got, secret) {
			t.Errorf("%q leaked: %q", input, got)
		}
	}
}

func TestMagnetAndTrackerCredentials(t *testing.T) {
	const (
		infoHash = "0123456789abcdef0123456789abcdef01234567"
		hexKey   = "deadbeefcafebabe0123456789abcdefdeadbeef"
		host     = "tracker.example.com"
	)
	cases := []struct {
		name      string
		in        string
		leak      []string
		keepHosts []string
	}{
		{
			name:      "encoded tr passkey",
			in:        "magnet:?xt=urn:btih:" + infoHash + "&dn=Movie.2024&tr=" + url.QueryEscape("https://"+host+":8443/announce?passkey="+secret+"&compact=1"),
			leak:      []string{secret},
			keepHosts: []string{host, infoHash},
		},
		{
			name:      "encoded tr pass and numbered xs authkey torrent_pass",
			in:        "magnet:?xt=urn:btih:" + infoHash + "&tr.0=" + url.QueryEscape("https://"+host+"/announce?pass="+secret) + "&xs.0=" + url.QueryEscape("https://"+host+"/download.php?id=9&authkey="+secret+"&torrent_pass="+hexKey),
			leak:      []string{secret, hexKey},
			keepHosts: []string{host, infoHash},
		},
		{
			name:      "encoded path passkeys after and before announce",
			in:        "magnet:?xt=urn:btih:" + infoHash + "&tr=" + url.QueryEscape("https://"+host+"/announce/"+hexKey) + "&tr=" + url.QueryEscape("https://b."+host+"/"+hexKey+"/announce"),
			leak:      []string{hexKey},
			keepHosts: []string{host, "b." + host, infoHash},
		},
		{
			name:      "plain error string and pass query key",
			in:        `Get "https://` + host + `/rss?uid=7&pass=` + secret + `": EOF; announce https://` + host + `/announce/` + hexKey,
			leak:      []string{secret, hexKey},
			keepHosts: []string{host},
		},
		{
			name:      "double encoded magnet and pre-masked support bundle host",
			in:        "form magnets%5B%5D=" + url.QueryEscape("magnet:?xt=urn:btih:"+infoHash+"&tr="+url.QueryEscape("https://"+host+"/announce?torrent_pass="+secret)) + " bundle=magnet:?xt=urn:btih:" + infoHash + "&tr=https%3A%2F%2F[redacted]%2Fannounce%3Fpasskey%3D" + secret,
			leak:      []string{secret},
			keepHosts: []string{host, infoHash},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := String(tc.in)
			for _, bad := range tc.leak {
				if strings.Contains(out, bad) {
					t.Fatalf("leaked %q in %q", bad, out)
				}
			}
			if !strings.Contains(out, Mask) {
				t.Fatalf("missing mask in %q", out)
			}
			for _, keep := range tc.keepHosts {
				if !strings.Contains(out, keep) {
					t.Fatalf("lost %q in %q", keep, out)
				}
			}
			if twice := String(out); twice != out {
				t.Fatalf("not idempotent:\n once: %s\ntwice: %s", out, twice)
			}
		})
	}

	benign := "magnet:?xt=urn:btih:" + infoHash + "&dn=Basic%20Instinct%201992%201080p&tr=" + url.QueryEscape("udp://tracker.opentrackr.org:1337/announce")
	if got := String(benign); got != benign {
		t.Fatalf("benign magnet modified:\n in: %s\ngot: %s", benign, got)
	}
}

func TestStringRemovesAPIKeysAndMediaBrowserPasswords(t *testing.T) {
	apiKey := "ek1_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef0123456"
	for _, in := range []string{
		"X-Emby-Token: " + apiKey,
		"X-MediaBrowser-Token: " + apiKey,
		`Authorization: MediaBrowser Token="` + apiKey + `"`,
		"GET /System/Info?api_key=" + apiKey,
		"DELETE /Auth/Keys/" + apiKey,
		"POST /Auth/Keys/" + apiKey + "/Delete",
		"DELETE /Auth/Keys/" + secret,
		`{"AccessToken":"` + apiKey + `"}`,
		`{"NewPw":"` + secret + `","CurrentPw":"` + secret + `"}`,
		`{"CurrentPassword":"` + secret + `","Pw":"` + secret + `"}`,
	} {
		out := String(in)
		if strings.Contains(out, apiKey) || strings.Contains(out, secret) {
			t.Errorf("leaked credential: %q -> %q", in, out)
		}
		if !strings.Contains(out, Mask) {
			t.Errorf("missing mask: %q -> %q", in, out)
		}
	}
}

func TestStringRemovesLeadingMediaBrowserToken(t *testing.T) {
	for in, want := range map[string]string{
		`Authorization: MediaBrowser Token="` + secret + `", Client="x", Device="y"`:            `Authorization: [redacted], Client="x", Device="y"`,
		`Authorization: Emby token="` + secret + `"`:                                            `Authorization: [redacted]`,
		`X-Emby-Authorization: MediaBrowser Token="` + secret + `", Client="x"`:                 `X-Emby-Authorization: [redacted], Client="x"`,
		`map[X-Emby-Authorization:[MediaBrowser Token="` + secret + `", Client="x"] Accept:[]]`: `map[X-Emby-Authorization:[[redacted], Client="x"] Accept:[]]`,
		`Authorization: MediaBrowser Token="` + secret:                                          `Authorization: [redacted]`,
		// Unchanged: a token after another field.
		`Authorization: MediaBrowser Client="x", Token="` + secret + `"`: `Authorization: [redacted]"x", Token=[redacted]`,
	} {
		got := String(in)
		if got != want {
			t.Errorf("String(%q) = %q, want %q", in, got, want)
		}
		if twice := String(got); twice != got {
			t.Errorf("not idempotent: %q then %q", got, twice)
		}
	}
}

func TestStringRemovesColonSeparatedAccessToken(t *testing.T) {
	for in, want := range map[string]string{
		"accessToken: " + secret:                         "accessToken: [redacted]",
		`accessToken: "` + secret + `"`:                  "accessToken: [redacted]",
		"access_token: " + secret:                        "access_token: [redacted]",
		"{AccessToken:" + secret + " UserID:1}":          "{AccessToken:[redacted] UserID:1}",
		`X-Emby-Token: "` + secret + `"`:                 "X-Emby-Token: [redacted]",
		`{"AccessToken":"` + secret + `","UserID":"1"}`:  `{"AccessToken":"[redacted]","UserID":"1"}`,
		`{"error":"no accessToken: ","detail":"signed"}`: `{"error":"no accessToken: ","detail":"signed"}`,
	} {
		got := String(in)
		if got != want {
			t.Errorf("String(%q) = %q, want %q", in, got, want)
		}
		if twice := String(got); twice != got {
			t.Errorf("not idempotent: %q then %q", got, twice)
		}
	}
}

func TestStringRemovesEscapedAndSchemedTokens(t *testing.T) {
	headers := []string{
		`Authorization: MediaBrowser Token="` + secret + `", Client="x"`,
		`Authorization: MediaBrowser Client="x", Token="` + secret + `"`,
		`X-Emby-Authorization: MediaBrowser Token="` + secret + `", Client="x"`,
		`X-Emby-Token: "` + secret + `"`,
		`accessToken: "` + secret + `"`,
		`{"AccessToken":"` + secret + `"}`,
	}
	inputs := []string{
		"accessToken: Bearer " + secret,
		"accessToken: Basic " + secret,
		"accessToken: Bearer abc42",
		`accessToken: "Bearer ` + secret + `"`,
		"accessToken: Authorization: " + secret,
		`accessToken: token="` + secret + `"`,
		`{"error":"Authorization: Token=","password":"` + secret + `"}`,
		// An empty Token= at the end of a JSON string must not swallow the
		// quote and bracket that follow it.
		`{"req":{"error":"Authorization: Token="},"password":"` + secret + `"}`,
		`{"req":["Authorization: Token="],"password":"` + secret + `"}`,
		`{"req":[{"error":"Authorization: MediaBrowser Token="}],"password":"` + secret + `"}`,
		`{"req":{"error":"X-Emby-Token: "},"password":"` + secret + `"}`,
	}
	for _, header := range headers {
		encoded, err := json.Marshal(header)
		if err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, fmt.Sprintf("%q", header), string(encoded))
	}
	dump, err := json.Marshal(map[string][]string{"Authorization": {`MediaBrowser Token="` + secret + `", Client="x"`}})
	if err != nil {
		t.Fatal(err)
	}
	inputs = append(inputs, string(dump))
	for _, in := range inputs {
		got := String(in)
		if strings.Contains(got, secret) || strings.Contains(got, "abc42") || !strings.Contains(got, Mask) {
			t.Errorf("leaked: %q -> %q", in, got)
		}
		if twice := String(got); twice != got {
			t.Errorf("not idempotent: %q then %q", got, twice)
		}
	}
}

type countHandler struct {
	slog.Handler
	calls int
}

func (c *countHandler) Handle(ctx context.Context, r slog.Record) error {
	c.calls++
	return c.Handler.Handle(ctx, r)
}

func TestSinglePassRedactionAndUnwrap(t *testing.T) {
	var buf bytes.Buffer
	leaf := &countHandler{Handler: slog.NewTextHandler(&buf, nil)}

	// Wrapping a handler that is already wrapped by Handler is a no-op.
	wrappedOnce := Handler(leaf)
	wrappedTwice := Handler(wrappedOnce)
	if wrappedOnce != wrappedTwice {
		t.Fatalf("Handler(Handler(h)) created a second wrapper")
	}

	// Unwrap strips the redaction layer so callers teeing to multiple sinks
	// can scrub once at the outside.
	if got := Unwrap(wrappedOnce); got != slog.Handler(leaf) {
		t.Fatalf("Unwrap(wrappedOnce) = %T, want leaf", got)
	}

	// Simulate app.New: base was wrapped by main.go, then unwrapped before teeing
	// and wrapped once at the outer logger.
	outer := slog.New(Handler(Unwrap(wrappedOnce)))
	outer.Info("auth check", "token", "secret-token-value")

	if leaf.calls != 1 {
		t.Fatalf("leaf Handle calls = %d, want 1", leaf.calls)
	}
	if strings.Contains(buf.String(), "secret-token-value") {
		t.Fatalf("secret leaked: %s", buf.String())
	}
	if !strings.Contains(buf.String(), Mask) {
		t.Fatalf("expected redaction mask in %s", buf.String())
	}
}

// A body or a header map quoted into a message keeps its form, but no
// credential, however often it was quoted.
func TestStringRemovesNestedCredentials(t *testing.T) {
	quote := func(s string) string {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, name := range []string{"X-Plex-Token", "token", "password", "refreshToken", "api_key", "AccessToken"} {
		body := `{"` + name + `":"` + secret + `","id":"7"}`
		want := `{"` + name + `":"[redacted]","id":"7"}`
		for depth := range 3 {
			if got := String(body); got != want || String(got) != got {
				t.Errorf("quoted %d times: %q -> %q, want %q", depth, body, got, want)
			}
			body, want = quote(body), quote(want)
		}
		header := map[string][]string{name: {secret}}
		list, err := json.Marshal(header)
		if err != nil {
			t.Fatal(err)
		}
		for _, in := range []string{string(list), quote(string(list)), fmt.Sprintf("%q", header), fmt.Sprintf("%#v", header)} {
			if got := String(in); strings.Contains(got, secret) || String(got) != got {
				t.Errorf("%q -> %q", in, got)
			}
		}
	}
	for _, in := range []string{`"{\"title\":\"Copper Harbor\",\"id\":\"7\"}"`, `{"names":["Copper Harbor","b"]}`, `"{\"token\":\"\"}"`} {
		if got := String(in); got != in {
			t.Errorf("changed %q to %q", in, got)
		}
	}
}

// An object under a credential's name keeps its field names, and loses the
// credentials in it.
func TestStringLooksIntoQuotedObjects(t *testing.T) {
	for in, want := range map[string]string{
		`{\"credential\":{\"token\":\"` + secret + `\",\"id\":\"7\"}}`: `{\"credential\":{\"token\":\"[redacted]\",\"id\":\"7\"}}`,
		`{"setup":{"step":"music"}}`:                                   `{"setup":{"step":"music"}}`,
	} {
		if got := String(in); got != want || String(got) != got {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}
