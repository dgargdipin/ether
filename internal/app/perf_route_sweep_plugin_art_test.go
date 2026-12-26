package app

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRouteSweepPluginArtworkSurvivesColdOpen(t *testing.T) {
	for _, factor := range []int{1, 10} {
		t.Run(fmt.Sprintf("x%d", factor), func(t *testing.T) {
			ctx := t.Context()
			target, postgres := store.NewTestPostgresTarget(t)
			if postgres {
				t.Setenv(config.DatabaseURLEnv, target)
			}
			dir := t.TempDir()
			opts := Options{fixtureNow: perfGateNow}
			initial := setupTestAppIn(t, dir, true, opts, nil)
			if err := initial.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
				t.Fatal(err)
			}
			owner, err := initial.users.Owner(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var poster bytes.Buffer
			if err := jpeg.Encode(&poster, image.NewRGBA(image.Rect(0, 0, 10, 16)), nil); err != nil {
				t.Fatal(err)
			}
			viewer := perfharness.Viewer{ID: owner.ID, PlexToken: "test-owner"}
			if err := installPerfMatrixVelaCatalogue(ctx, initial, viewer, poster.Bytes(), factor); err != nil {
				t.Fatal(err)
			}
			item, library, err := initial.pluginsRT.pluginitems.GetByExternal(ctx, "community.example.matrixcatalogue", "music", "track-1")
			if err != nil {
				t.Fatal(err)
			}
			path := fmt.Sprintf("/ether/api/libraries/%d/item/%s/art/poster", library, url.PathEscape(item.Ref.String()))
			initial.Close()

			replica := t.TempDir()
			if err := copyRouteSweepFiles(dir, replica); err != nil {
				t.Fatal(err)
			}
			if !postgres {
				if err := cloneFile(filepath.Join(dir, "ether.db"), filepath.Join(replica, "ether.db")); err != nil {
					t.Fatal(err)
				}
			}
			app := setupTestAppIn(t, replica, true, opts, nil)
			for _, method := range []string{http.MethodHead, http.MethodGet, http.MethodHead, http.MethodGet} {
				req := httptest.NewRequest(method, path, nil).WithContext(ctx)
				req.RemoteAddr = "127.0.0.1:1234"
				req.Header.Set("X-Ether-Admin-Token", viewer.PlexToken)
				req.Header.Set("X-Ether-Request", "1")
				w := httptest.NewRecorder()
				app.Handler().ServeHTTP(w, req)
				if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/jpeg" ||
					w.Header().Get("Content-Length") != strconv.Itoa(poster.Len()) {
					t.Fatalf("%s returned %d, content type %q, length %q", method, w.Code,
						w.Header().Get("Content-Type"), w.Header().Get("Content-Length"))
				}
				if method == http.MethodHead && w.Body.Len() != 0 || method == http.MethodGet && !bytes.Equal(w.Body.Bytes(), poster.Bytes()) {
					t.Fatalf("%s returned unexpected body (%d bytes)", method, w.Body.Len())
				}
			}
		})
	}
}
