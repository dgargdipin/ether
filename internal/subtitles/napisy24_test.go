package subtitles

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func zipFiles(t *testing.T, files ...[2]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.Create(f[0])
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(f[1]))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const n24Search = `<subtitle><id>1</id><title>The Matrix</title><imdb>tt0133093</imdb><release>1080p.BluRay</release><language>pl</language><time>02:16:17|||</time><fps>23.976</fps></subtitle>`

func TestNapisy24ConnectionTest(t *testing.T) {
	for search, ok := range map[string]bool{n24Search: true, napisy24NoResults: true, "<html>maintenance</html>": false, "": true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != napisy24SearchPath ||
				r.URL.RawQuery != "imdb="+napisy24TestIMDB || r.Header.Get("Authorization") != "" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, search)
		}))
		if err := testNapisy24(context.Background(), srv.Client(), srv.URL); (err == nil) != ok {
			t.Errorf("%q: %v", search, err)
		}
		srv.Close()
	}
}

func TestProviderKeptCacheByteBudget(t *testing.T) {
	svc := New(Options{CacheDir: t.TempDir()})
	now := time.Unix(1_800_000_000, 0)
	svc.now = func() time.Time { return now }
	item := bytes.Repeat([]byte("x"), providerKeepItemMax)
	n := providerKeepBytes/providerKeepItemMax + 1
	for i := range n {
		now = now.Add(time.Second)
		svc.keepProviderSubtitle(fmt.Sprintf("k%d", i), item)
	}
	total := 0
	for _, v := range svc.providerKept {
		total += len(v.srt)
	}
	if total > providerKeepBytes {
		t.Fatalf("kept %d bytes, budget %d", total, providerKeepBytes)
	}
	if svc.keptProviderSubtitle("k0") != nil || svc.keptProviderSubtitle(fmt.Sprintf("k%d", n-1)) == nil {
		t.Fatal("the oldest entry must go first and the newest stay")
	}
	svc.keepProviderSubtitle("huge", make([]byte, providerKeepItemMax+1))
	if svc.keptProviderSubtitle("huge") != nil {
		t.Fatal("an entry over the per-item limit must not be kept")
	}
}
