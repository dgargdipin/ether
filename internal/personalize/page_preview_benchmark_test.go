package personalize

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func BenchmarkPagePreviewViewerSwitch(b *testing.B) {
	h := newHarness(b, nil)
	const shows = 10000
	for i := range shows {
		show := h.cat.titles[showKey(i%len(testGenres), 0)]
		show.IDs.TMDB = int64(100000 + i)
		show.Key = core.ShowKey(show.IDs.TMDB)
		h.cat.add(show)
	}
	if _, err := h.e.buildAndStore(b.Context(), genericID); err != nil {
		b.Fatal(err)
	}
	key := core.LibraryPage(2, "recommended")
	req := core.PagePreviewRequest{Device: core.DeviceWeb, At: testNow}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		viewer := &core.User{ID: int64(100 + i), Username: "preview"}
		if _, err := h.e.PreviewPage(b.Context(), viewer, key, req); err != nil {
			b.Fatal(err)
		}
	}
}
