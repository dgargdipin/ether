package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

func TestViewerGrantedRespectsLiveGrantAndRevocation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.m.deps.Backends.ViewerNames = func(_ context.Context, ids []int64) (json.RawMessage, error) { return json.Marshal(ids) }
	man := baseManifest()
	man.Ether.Permissions.Viewers.WatchHistory = "granted_viewers"
	raw, _ := json.Marshal(man)
	p, e := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// fixture")}})
	if e != nil {
		t.Fatal(e)
	}
	rec, e := env.m.Install(ctx, p, InstallOptions{Grants: Grants{Viewers: []int64{3, 4}}})
	if e != nil {
		t.Fatal(e)
	}
	h := env.m.HostFor(rec.ID)
	got, e := h.ViewerGranted(ctx)
	if e != nil || string(got) != "[3,4]" {
		t.Fatalf("got %s %v", got, e)
	}
	if e = env.m.SetGrants(ctx, rec.ID, Grants{Viewers: []int64{4}, Revoked: []string{"viewers.watch_history"}}); e != nil {
		t.Fatal(e)
	}
	got, e = h.ViewerGranted(ctx)
	if e != nil || string(got) != "[]" {
		t.Fatalf("revoked %s %v", got, e)
	}
}

func TestOwnItemHistoryRequiresAuthenticatedMatchingScreenViewer(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	manifest := baseManifest()
	manifest.Ether.Permissions.Viewers.WatchHistory = "own_items"
	raw, _ := json.Marshal(manifest)
	preview, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// fixture")}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(preview.PermissionLines, "See what each viewer recently played from this plugin") {
		t.Fatalf("permission summary: %+v", preview)
	}
	rec, err := env.m.Install(ctx, preview, InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	env.m.deps.Backends.ViewerHistory = func(context.Context, int64, int, int) (json.RawMessage, error) {
		t.Fatal("own_items used unrestricted history")
		return nil, nil
	}
	calls := 0
	env.m.deps.Backends.OwnItemHistory = func(_ context.Context, pluginID string, viewer int64, limit, offset int) (json.RawMessage, error) {
		calls++
		if pluginID != rec.ID || viewer != 7 || limit != 4 || offset != 2 {
			t.Fatalf("scope: %s %d %d %d", pluginID, viewer, limit, offset)
		}
		return json.RawMessage(`[{"id":"visible"}]`), nil
	}
	host := env.m.HostFor(rec.ID)
	source := withCallPath(ctx, "/ether/v1/screens/section/sources/recent")
	scoped := WithScreenViewer(source, rec.ID, 7)
	if got, err := host.ViewerHistory(scoped, 7, 4, 2); err != nil || string(got) != `[{"id":"visible"}]` {
		t.Fatalf("history without manual viewer grants: %s, %v", got, err)
	}
	for _, attempt := range []struct {
		ctx    context.Context
		viewer int64
	}{
		{source, 7},
		{WithViewer(source, 7), 7},
		{scoped, 8},
		{WithScreenViewer(source, "org.other.fixture", 7), 7},
		{withCallPath(scoped, "/ether/v1/kinds/content/resolve"), 7},
	} {
		if _, err := host.ViewerHistory(attempt.ctx, attempt.viewer, 4, 2); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("history accepted a broader scope: %v", err)
		}
	}
	if err := env.m.SetGrants(ctx, rec.ID, Grants{Revoked: []string{"viewers.watch_history"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := host.ViewerHistory(scoped, 7, 4, 2); !errors.Is(err, ErrPermissionDenied) || calls != 1 {
		t.Fatalf("revoked history: err=%v backend calls=%d", err, calls)
	}
}
