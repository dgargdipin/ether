package clientlaunch

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"mime/multipart"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
)

func TestResumeCheckpointCASAndViewerIsolation(t *testing.T) {
	root := t.TempDir()
	capacity := int64(1 << 20)
	openBlobs := func() *blobcache.Cache {
		t.Helper()
		files, err := blobcache.Open(filepath.Join(root, "files"), blobcache.Options{
			Unified: true, PoolCapacity: func() int64 { return capacity },
			MakeFileRoom: func(accounted, unwritten, additional int64, files segcache.FileCandidates) error {
				if accounted+additional > capacity {
					return blobcache.ErrTooLarge
				}
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	blobs := openBlobs()
	t.Cleanup(func() { _ = blobs.Close() })
	now := time.Date(2026, 12, 3, 20, 0, 0, 0, time.UTC)
	s := &Service{
		Resume: NewResumeStore(filepath.Join(root, "resume"), blobs),
		Now:    func() time.Time { return now },
		OnLaunch: func(_ context.Context, viewer int64, item, library string, at time.Time) {
			if err := NewResumeStore(filepath.Join(root, "resume"), blobs).RecordLaunch(viewer, item, library, at); err != nil {
				t.Error(err)
			}
		},
		Check: func(context.Context, int64, string) (Access, error) {
			return Access{PluginID: "sample", LibraryKey: "library"}, nil
		},
	}
	spec := ResumeSpec{Format: "runtime", Compatibility: "build-a", MaxStateBytes: 16}
	plan := Plan{Resume: &spec, Script: "main.mjs", Descriptor: json.RawMessage(`{}`)}
	baseFor := func(viewer int64, item string, plan Plan) string {
		t.Helper()
		reply := issueTestLaunch(t, s, viewer, item, plan)
		if !reply.SupportsSuspend {
			t.Fatal("launch did not advertise suspend")
		}
		return strings.TrimSuffix(reply.PlayerURL, "player/")
	}
	item := core.NewItemRef("org.example.fixture", "content", "title")
	base := baseFor(3, item.String(), plan)
	otherViewer := baseFor(4, item.String(), plan)
	otherTitle := baseFor(3, "another title", plan)
	first, second, third := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
	call := func(base, method, route string, body *bytes.Buffer, header map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		if body == nil {
			body = new(bytes.Buffer)
		}
		req := httptest.NewRequest(method, base+route, body)
		req.Header.Set("Origin", "null")
		for name, value := range header {
			req.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}
	wantStatus := func(res *httptest.ResponseRecorder, want int) {
		t.Helper()
		if res.Code != want {
			t.Fatalf("HTTP %d, want %d: %s", res.Code, want, res.Body.String())
		}
	}
	var thumbnail bytes.Buffer
	if err := jpeg.Encode(&thumbnail, image.NewGray(image.Rect(0, 0, 4, 3)), nil); err != nil {
		t.Fatal(err)
	}
	stage := func(gen, state string, spec ResumeSpec, ticket string, withThumbnail bool) *httptest.ResponseRecorder {
		t.Helper()
		body := new(bytes.Buffer)
		m := multipart.NewWriter(body)
		info, _ := json.Marshal(ResumeInfo{Format: spec.Format, Compatibility: spec.Compatibility, DeviceName: "Moon Deck"})
		if err := m.WriteField("metadata", string(info)); err != nil {
			t.Fatal(err)
		}
		part, _ := m.CreateFormFile("state", "state")
		_, _ = part.Write([]byte(state))
		if withThumbnail {
			part, _ = m.CreateFormFile("thumbnail", "snapshot.jpg")
			_, _ = part.Write(thumbnail.Bytes())
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		return call(ticket, "PUT", "resume/staging/"+gen, body, map[string]string{"Content-Type": m.FormDataContentType()})
	}
	commit := func(gen, match, ticket string) *httptest.ResponseRecorder {
		t.Helper()
		headers := map[string]string{"Content-Type": "application/json"}
		if match == "" {
			headers["If-None-Match"] = "*"
		} else {
			headers["If-Match"] = match
		}
		return call(ticket, "POST", "resume/commit", bytes.NewBufferString(`{"generation":"`+gen+`"}`), headers)
	}
	state := func(ticket, tag, want string) {
		t.Helper()
		res := call(ticket, "GET", "resume/state", nil, map[string]string{"If-Match": tag})
		wantStatus(res, 200)
		if res.Body.String() != want {
			t.Fatalf("state: got %q, want %q", res.Body.String(), want)
		}
	}
	wantStatus(call(base, "GET", "resume", nil, nil), 404)
	wantStatus(call(base, "HEAD", "player/", nil, nil), 200)
	wantStatus(call(base, "GET", "player/", nil, map[string]string{"Sec-Purpose": "prefetch"}), 200)
	if got, err := s.Resume.Activity(t.Context(), 3, item.Plugin()); err != nil || len(got) != 0 {
		t.Fatalf("prefetch recorded activity: %v %v", got, err)
	}
	wantStatus(call(base, "GET", "player/", nil, nil), 200)
	if got, err := s.Resume.Activity(t.Context(), 3, item.Plugin()); err != nil || !got[item].Equal(now) {
		t.Fatalf("player launch activity: %v %v", got, err)
	}
	wantStatus(stage(first, "first bytes", spec, base, true), 204)
	wantStatus(call(base, "GET", "resume", nil, nil), 404)
	firstCommit := commit(first, "", base)
	wantStatus(firstCommit, 204)
	firstTag := firstCommit.Header().Get("ETag")
	wantStatus(commit(first, "", base), 204) // keepalive retry
	state(base, firstTag, "first bytes")
	image, err := s.Resume.Thumbnail(3, item.String(), "library", first)
	if err != nil || !bytes.Equal(image, thumbnail.Bytes()) {
		t.Fatalf("thumbnail differs: %v", err)
	}
	wantStatus(call(otherViewer, "GET", "resume", nil, nil), 404)
	wantStatus(call(otherTitle, "GET", "resume", nil, nil), 404)
	wantStatus(stage(second, "second bytes", spec, base, false), 204)
	state(base, firstTag, "first bytes") // uploaded, never committed
	wantStatus(commit(second, resumeETag(third), base), 412)
	state(base, firstTag, "first bytes")
	if _, err := s.Resume.Thumbnail(3, item.String(), "library", second); err == nil {
		t.Fatal("staged thumbnail is readable")
	}

	// Restart and a renewed ticket share the committed viewer/title state.
	now = now.Add(lifetime + time.Second)
	if err := blobs.Close(); err != nil {
		t.Fatal(err)
	}
	blobs = openBlobs()
	s.Resume = NewResumeStore(filepath.Join(root, "resume"), blobs)
	wantStatus(call(base, "GET", "resume", nil, nil), 404)
	renewed := baseFor(3, item.String(), plan)
	state(renewed, firstTag, "first bytes")
	secondCommit := commit(second, firstTag, renewed)
	wantStatus(secondCommit, 204)
	secondTag := secondCommit.Header().Get("ETag")
	state(renewed, secondTag, "second bytes")
	image, err = s.Resume.Thumbnail(3, item.String(), "library", second)
	if err != nil || !bytes.Equal(image, thumbnail.Bytes()) {
		t.Fatalf("background commit lost the preview: %v", err)
	}
	newSpec := spec
	newSpec.Compatibility = "build-b"
	changedPlan := plan
	changedPlan.Resume = &newSpec
	changed := baseFor(3, item.String(), changedPlan)
	wantStatus(call(changed, "GET", "resume/state", nil, map[string]string{"If-Match": secondTag}), 409)
	// A failed admission after replacing an uncommitted generation never
	// removes the previous committed state or its thumbnail.
	capacity = 640
	wantStatus(stage(third, "third bytes", newSpec, changed, true), 507)
	state(renewed, secondTag, "second bytes")
	capacity = 1 << 20
	wantStatus(stage(third, "third bytes", newSpec, changed, true), 204)
	thirdCommit := commit(third, secondTag, changed)
	wantStatus(thirdCommit, 204)
	state(changed, thirdCommit.Header().Get("ETag"), "third bytes")
	if _, err := blobs.ClearFiles(); err != nil {
		t.Fatal(err)
	}
	state(changed, thirdCommit.Header().Get("ETag"), "third bytes")
	info, width, height, ok := s.Resume.Metadata(3, item.String(), "library")
	if !ok || info.Generation != third || info.DeviceName != "Moon Deck" || width != 4 || height != 3 {
		t.Fatalf("wrong resume metadata: %+v %dx%d %t", info, width, height, ok)
	}
	if got, err := s.Resume.Activity(t.Context(), 3, item.Plugin()); err != nil || len(got) != 1 || !got[item].Equal(now) {
		t.Fatalf("wrong recent titles: %v", got)
	}
}
