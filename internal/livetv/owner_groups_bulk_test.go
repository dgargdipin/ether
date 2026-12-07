package livetv

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestBulkGuideTabsThroughRefresh(t *testing.T) {
	ctx := t.Context()
	var playlist atomic.Value
	playlist.Store(guideTabPlaylist("Sports", "News", "Kids"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, playlist.Load().(string))
	}))
	t.Cleanup(server.Close)
	s := testService(t, Options{HTTPClient: server.Client()})
	src, err := s.ImportSource(ctx, Source{ID: "sports-feed", Name: "Sports feed", PlaylistURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(src.Groups, func(g SourceGroup) bool { return g.NewGuideTab }) {
		t.Fatal("initial import announced new tabs")
	}
	if err := s.SaveOwnerGroups(ctx, []OwnerGroup{
		{ID: "existing", Name: "Existing news", Groups: []OwnerGroupSource{{SourceID: src.ID, Name: "News"}}},
	}); err != nil {
		t.Fatal(err)
	}

	call := func(path string, value any, out any, status int) {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body))))
		if rec.Code != status {
			t.Fatalf("%s = %d: %s", path, rec.Code, rec.Body)
		}
		if out != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}

	req := GuideTabSelection{SourceID: src.ID, Names: []string{"Kids", "News", "Sports", "Sports"}}
	var result GuideTabResult
	call("/groups/guide-tabs", req, &result, http.StatusOK)
	if result.Added != 2 || result.Skipped != 1 || !slices.Equal(ownerGroupNames(result.Groups), []string{"Existing news", "Sports", "Kids"}) {
		t.Fatalf("bulk result = %+v", result)
	}
	sportsID, kidsID := result.Groups[1].ID, result.Groups[2].ID
	call("/groups/guide-tabs", req, &result, http.StatusOK)
	if result.Added != 0 || result.Skipped != 3 || result.Groups[1].ID != sportsID {
		t.Fatalf("repeat result = %+v", result)
	}
	playlist.Store(guideTabPlaylist("Sports", "News", "Kids", "Music", "Sports"))
	for range 2 {
		src, err = s.RefreshSource(ctx, src.ID)
		if err != nil || !src.Groups[3].NewGuideTab || src.Groups[0].NewGuideTab {
			t.Fatalf("pending discovery after refresh = %+v, %v", src.Groups, err)
		}
	}
	// Channels reloads discovery state from the source list after refresh.
	listed := sourceByID(t, s, src.ID)
	if !slices.ContainsFunc(listed.Groups, func(g SourceGroup) bool {
		return g.Name == "Music" && g.NewGuideTab
	}) {
		t.Fatalf("source list lost pending discovery: %+v", listed.Groups)
	}
	host := liveTVHost{s: s}
	viewer := &core.User{ID: 1, IsOwner: true}
	members, err := host.GroupChannels(ctx, viewer, sportsID)
	if err != nil || len(members) != 2 {
		t.Fatalf("dynamic group channels = %v, %v", members, err)
	}
	groups, err := s.OwnerGroups(ctx)
	if err != nil || len(groups) != 3 {
		t.Fatalf("opt-in was bypassed: %v, %v", groups, err)
	}
	autoAdd := true
	call("/groups/guide-tabs", GuideTabSelection{SourceID: src.ID, Names: []string{"Music"}, AutoAdd: &autoAdd}, &result, http.StatusOK)
	if result.Added != 1 || !result.AutoAdd {
		t.Fatalf("add and follow = %+v", result)
	}
	playlist.Store(guideTabPlaylist("Sports", "News", "Kids", "Music", "Sports", "Movies", "Events"))
	src, err = s.RefreshSource(ctx, src.ID)
	if err != nil || !src.AutoAddGuideTabs || slices.ContainsFunc(src.Groups, func(g SourceGroup) bool { return g.NewGuideTab }) {
		t.Fatalf("automatically mirrored source = %+v, %v", src.Groups, err)
	}
	groups, err = s.OwnerGroups(ctx)
	if err != nil || !slices.Equal(ownerGroupNames(groups), []string{"Existing news", "Sports", "Kids", "Music", "Movies", "Events"}) {
		t.Fatalf("auto-add ordering = %v, %v", groups, err)
	}

	var batchResult struct{ Groups []OwnerGroup }
	call("/groups/bulk", OwnerGroupBatch{IDs: []string{kidsID, sportsID}, Action: "top"}, &batchResult, http.StatusOK)
	if got := ownerGroupNames(batchResult.Groups); !slices.Equal(got[:3], []string{"Sports", "Kids", "Existing news"}) {
		t.Fatalf("bulk order = %v", got)
	}
	call("/groups/bulk", OwnerGroupBatch{IDs: []string{kidsID, sportsID}, Action: "hide", App: "plex"}, &batchResult, http.StatusOK)
	if batchResult.Groups[0].Apps["plex"] || batchResult.Groups[1].Apps["plex"] {
		t.Fatalf("bulk Plex hide failed: %+v", batchResult.Groups[:2])
	}
	call("/groups/bulk", OwnerGroupBatch{IDs: []string{kidsID, sportsID}, Action: "show", App: "plex"}, &batchResult, http.StatusOK)
	if !batchResult.Groups[0].Apps["plex"] || !batchResult.Groups[1].Apps["plex"] {
		t.Fatalf("bulk Plex show failed: %+v", batchResult.Groups[:2])
	}
	call("/groups/bulk", OwnerGroupBatch{IDs: []string{kidsID, sportsID}, Action: "delete"}, &batchResult, http.StatusOK)
	if got := ownerGroupNames(batchResult.Groups); !slices.Equal(got, []string{"Existing news", "Music", "Movies", "Events"}) {
		t.Fatalf("bulk delete = %v", got)
	}
	all, err := host.Channels(ctx, viewer)
	if err != nil || len(all) != 7 {
		t.Fatalf("bulk delete affected channel lineup: %v, %v", all, err)
	}
	// Independently named playlists can have the same provider group label.
	second, err := s.ImportSource(ctx, Source{ID: "second", Name: "Second feed", Playlist: guideTabPlaylist("Music")})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Groups) != 1 || second.Groups[0].NewGuideTab {
		t.Fatalf("another source's existing group was marked new: %+v", second.Groups)
	}
	call("/groups/guide-tabs", GuideTabSelection{SourceID: second.ID, All: true}, &result, http.StatusOK)
	if result.Added != 1 || result.Skipped != 0 || len(result.Groups) != 5 ||
		result.Groups[4].Name != "Music" || result.Groups[4].Groups[0].SourceID != second.ID {
		t.Fatalf("same label in another playlist = %+v", result)
	}

}

func TestBulkGuideTabsCapIsAtomic(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	src, err := s.ImportSource(ctx, Source{ID: "large", Name: "Large panel", Playlist: guideTabPlaylist("Sports", "News")})
	if err != nil {
		t.Fatal(err)
	}
	preexisting := make([]OwnerGroup, MaxOwnerGroups-1)
	for i := range preexisting {
		preexisting[i] = OwnerGroup{ID: fmt.Sprintf("g%d", i), Name: fmt.Sprintf("Group %d", i)}
	}
	if err := s.SaveOwnerGroups(ctx, preexisting); err != nil {
		t.Fatal(err)
	}
	autoAdd := true
	if _, err := s.AddGuideTabs(ctx, GuideTabSelection{SourceID: src.ID, All: true, AutoAdd: &autoAdd}); err == nil || !strings.Contains(err.Error(), "room for 1") {
		t.Fatalf("cap did not reject the whole request: %v", err)
	}
	if src = sourceByID(t, s, src.ID); src.AutoAddGuideTabs {
		t.Fatal("failed request changed the auto-add preference")
	}
	if _, err := s.AddGuideTabs(ctx, GuideTabSelection{SourceID: src.ID, AutoAdd: &autoAdd}); err != nil {
		t.Fatal(err)
	}
	src.Playlist = guideTabPlaylist("Sports", "News", "Local", "Music")
	refreshed, err := s.ImportSource(ctx, src)
	if err != nil || !refreshed.Groups[2].NewGuideTab || !refreshed.Groups[3].NewGuideTab {
		t.Fatalf("cap did not leave the full batch pending: %v, %v", refreshed.Groups, err)
	}
	groups, err := s.OwnerGroups(ctx)
	if err != nil || len(groups) != len(preexisting) {
		t.Fatalf("cap allowed a partial write: %d groups, %v", len(groups), err)
	}
}

func guideTabPlaylist(groups ...string) string {
	var out strings.Builder
	out.WriteString("#EXTM3U\n")
	for i, group := range groups {
		fmt.Fprintf(&out, "#EXTINF:-1 tvg-id=%q group-title=%q,Channel %d\nhttps://example.invalid/%d\n", fmt.Sprint(i), group, i, i)
	}
	return out.String()
}

func ownerGroupNames(groups []OwnerGroup) []string {
	out := make([]string, len(groups))
	for i, group := range groups {
		out[i] = group.Name
	}
	return out
}
