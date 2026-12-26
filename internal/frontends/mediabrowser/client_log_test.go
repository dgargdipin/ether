package mediabrowser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func mountClientLogs(t *testing.T, keep func(context.Context, frontend.ClientLog) (string, error)) http.Handler {
	t.Helper()
	ident := frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
		if token != "grant" {
			return nil, errors.New("unknown token")
		}
		return &frontend.Viewer{ID: 1, Username: "anna"}, nil
	}}
	inst, err := Jellyfin{MachineID: "test"}.Mount(context.Background(), frontend.Host{Identity: ident, Experience: frontendtest.Experience{}, KeepClientLog: keep})
	if err != nil {
		t.Fatal(err)
	}
	return inst.Handler()
}

func postClientLog(h http.Handler, token string, body io.Reader) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/ClientLog/Document", body)
	r.Header.Set("Authorization", `MediaBrowser Client="../Jellyfin Android TV", Device="Shield", DeviceId="tv", Version="0.19.10", Token="`+token+`"`)
	h.ServeHTTP(w, r)
	return w
}

func clientLogReply(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body) != 1 {
		t.Fatalf("client log reply: %d %s", w.Code, w.Body.String())
	}
	name, _ := body["FileName"].(string)
	return name
}

func TestClientLogDocumentKeepsUpload(t *testing.T) {
	var got []frontend.ClientLog
	h := mountClientLogs(t, func(_ context.Context, in frontend.ClientLog) (string, error) {
		got = append(got, in)
		return "clientlog-stored.log", nil
	})
	if name := clientLogReply(t, postClientLog(h, "grant", strings.NewReader("FATAL EXCEPTION\n"))); name != "clientlog-stored.log" {
		t.Fatalf("reply names %q, not the stored file", name)
	}
	if len(got) != 1 {
		t.Fatalf("kept %d uploads", len(got))
	}
	in := got[0]
	if string(in.Body) != "FATAL EXCEPTION\n" || in.Viewer != "anna" || in.Client != "../Jellyfin Android TV" || in.Version != "0.19.10" {
		t.Fatalf("upload = %+v", in)
	}
	if !regexp.MustCompile(`^clientlog-jellyfin-android-tv-\d{14}\.log$`).MatchString(in.Name) {
		t.Fatalf("name = %q", in.Name)
	}

	// The chunked upload has no Content-Length to refuse it by.
	big := io.MultiReader(bytes.NewReader(make([]byte, 1_000_000)), strings.NewReader("x"))
	if w := postClientLog(h, "grant", big); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize upload: %d", w.Code)
	}
	if w := postClientLog(h, "wrong", strings.NewReader("x")); w.Code != http.StatusUnauthorized {
		t.Fatalf("upload without a session: %d", w.Code)
	}
	if len(got) != 1 {
		t.Fatalf("kept a refused upload")
	}
}

func TestClientLogDocumentHidesStorageFailure(t *testing.T) {
	h := mountClientLogs(t, func(context.Context, frontend.ClientLog) (string, error) {
		return "", errors.New("no space left on device")
	})
	if name := clientLogReply(t, postClientLog(h, "grant", strings.NewReader("x"))); !strings.HasPrefix(name, "clientlog-jellyfin-android-tv-") {
		t.Fatalf("reply = %q", name)
	}
}

func TestClientLogDocumentBoundsUploadsInMemory(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	h := mountClientLogs(t, func(_ context.Context, in frontend.ClientLog) (string, error) {
		entered <- struct{}{}
		<-release
		return in.Name, nil
	})
	done := make(chan int, maxClientLogUploads)
	for range maxClientLogUploads {
		go func() { done <- postClientLog(h, "grant", strings.NewReader("x")).Code }()
	}
	for range maxClientLogUploads {
		<-entered
	}
	// One more is answered at once and not kept.
	clientLogReply(t, postClientLog(h, "grant", strings.NewReader("x")))
	close(release)
	for range maxClientLogUploads {
		if code := <-done; code != http.StatusOK {
			t.Fatalf("held upload: %d", code)
		}
	}
	go func() { <-entered }()
	clientLogReply(t, postClientLog(h, "grant", strings.NewReader("x")))
}
