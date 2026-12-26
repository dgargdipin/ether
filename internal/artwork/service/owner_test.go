package service

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestOwnerArtworkPriorityAndAuthorization(t *testing.T) {
	key := core.MovieKey(550)
	owner := &core.User{ID: 1, IsOwner: true}
	policy := &artworkPolicy{viewer: owner}
	source := Source{OwnerDir: t.TempDir(), Catalog: storedArtwork{key: {Key: key, Type: core.TypeMovie, PosterPath: "/remote.jpg", Released: time.Unix(1, 0)}}, Visibility: experience.Visibility{Policy: policy}}
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	var jb bytes.Buffer
	if err := jpeg.Encode(&jb, image.NewRGBA(image.Rect(0, 0, 2, 3)), nil); err != nil {
		t.Fatal(err)
	}
	req := frontend.ArtworkRequest{Viewer: owner, Item: key}
	viewer := *owner
	viewer.IsOwner = false
	denied := req
	denied.Viewer = &viewer
	if err := source.Upload(context.Background(), denied, frontend.ImagePoster, b.Bytes(), "image/png"); err == nil {
		t.Fatal("viewer upload accepted")
	}
	if err := source.Upload(context.Background(), req, frontend.ImagePoster, b.Bytes(), "image/jpeg"); err == nil {
		t.Fatal("mismatched type accepted")
	}
	if err := source.Upload(context.Background(), req, frontend.ImagePoster, b.Bytes(), "image/png"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ct      string
		setCT   bool
		body    []byte
		wantErr bool
	}{
		{body: jb.Bytes(), wantErr: false},
		{ct: "application/octet-stream", setCT: true, body: jb.Bytes(), wantErr: false},
		{body: []byte("not an image"), wantErr: true},
		{ct: "image/png", setCT: true, body: jb.Bytes(), wantErr: true},
	} {
		hr := httptest.NewRequest(http.MethodPost, "/library/metadata/1000000000000550/arts", bytes.NewReader(tc.body))
		if tc.setCT {
			hr.Header.Set("Content-Type", tc.ct)
		}
		err := source.UploadRequest(httptest.NewRecorder(), hr, req, frontend.ImageBackdrop, false)
		if (err != nil) != tc.wantErr {
			t.Fatalf("UploadRequest(ct=%q, set=%v) err = %v, wantErr %v", tc.ct, tc.setCT, err, tc.wantErr)
		}
	}
	entries, _, err := source.List(context.Background(), req)
	if err != nil || len(entries) == 0 {
		t.Fatalf("list: %v", err)
	}
	data, ct, err := source.Read(context.Background(), req, entries[0], frontend.ArtworkTransform{})
	if err != nil || ct != "image/png" || !bytes.Equal(data, b.Bytes()) {
		t.Fatalf("override not selected: %s %v", ct, err)
	}
	policy.viewer = nil
	if _, _, err = source.Read(context.Background(), req, entries[0], frontend.ArtworkTransform{}); err == nil {
		t.Fatal("revoked viewer read accepted")
	}
}

// List pages read owner uploads from the folder listing. The listing must see
// files left by an earlier run and follow this process's uploads and clears.
func TestOwnerArtworkVersionFollowsFolder(t *testing.T) {
	dir := t.TempDir()
	kept, uploaded, missing := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	if err := os.WriteFile(filepath.Join(dir, kept.String()+"-"+frontend.ImagePoster), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	owner := &core.User{ID: 1, IsOwner: true}
	source := Source{OwnerDir: dir, Catalog: storedArtwork{uploaded: {Key: uploaded, Type: core.TypeMovie, Released: time.Unix(1, 0)}}, Visibility: experience.Visibility{Policy: &artworkPolicy{viewer: owner}}}
	version := func(k core.RatingKey) string {
		return source.OwnerArtworkVersion(&core.Title{Key: k, Type: core.TypeMovie}, frontend.ImagePoster)
	}
	if version(kept) == "" || version(uploaded) != "" || version(missing) != "" {
		t.Fatalf("listing: kept=%q uploaded=%q missing=%q", version(kept), version(uploaded), version(missing))
	}
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	if err := source.Upload(context.Background(), frontend.ArtworkRequest{Viewer: owner, Item: uploaded}, frontend.ImagePoster, b.Bytes(), "image/png"); err != nil {
		t.Fatal(err)
	}
	if version(uploaded) == "" {
		t.Fatal("upload after the folder was listed is not visible")
	}
	if _, err := source.ClearOwner(); err != nil {
		t.Fatal(err)
	}
	if version(kept) != "" || version(uploaded) != "" {
		t.Fatalf("clear: kept=%q uploaded=%q", version(kept), version(uploaded))
	}
}
