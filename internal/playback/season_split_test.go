package playback

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// The open-time episode check honours the later-season number the resolver
// proved, and only for that episode.
func TestSeasonSplitPassesOpenCheck(t *testing.T) {
	const name = "Boundary.Bay.S02E13.German.1080p.WEB.H264-GRP"
	title := &core.Title{Key: core.EpisodeKey(1234, 1, 13), Type: core.TypeEpisode, ShowTitle: "Boundary Bay", Season: 1, Episode: 13}
	rel := core.Release{ID: "boundary-bay", Name: name, Info: releaseparse.Parse(name)}
	if releaseMatchesTitle(rel, title) {
		t.Fatal("unmapped release accepted")
	}
	rel.Target = &core.ReleaseTarget{CanonicalSeason: 1, CanonicalEpisode: 13, Season: 2, Episode: 13,
		Aliases: []core.EpisodeNumber{{Season: 2, Episode: 13}}, SeasonSplit: true}
	ctx := context.Background()
	resume := newTestResumeStore(t)
	payload, err := json.Marshal(map[string]any{"path": name + ".mkv", "target": rel.Target})
	if err != nil {
		t.Fatal(err)
	}
	nzb := append([]byte(debridPayloadPrefix), payload...)
	if err := resume.save(ctx, resumeRecord{userID: 7, key: title.Key, release: rel, updatedAt: time.Now()}, nzb); err != nil {
		t.Fatal(err)
	}
	rec, err := resume.get(ctx, 7, title.Key)
	if err != nil || rec == nil || rec.release.Target == nil || !rec.release.Target.SeasonSplit {
		t.Fatalf("split target lost on resume: %+v, %v", rec, err)
	}
	savedPayload, err := resume.readResumeNZB(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	if !releaseMatchesTitle(rec.release, title) || !payloadMatchesTitle(savedPayload, title) {
		t.Fatal("mapped release rejected")
	}
	wrongFile := []byte(strings.Replace(string(savedPayload), name, strings.Replace(name, "S02E13", "S02E14", 1), 1))
	if payloadMatchesTitle(wrongFile, title) {
		t.Fatal("mapping accepted a different release file")
	}
	title.EpisodeOrder.Source = core.MetadataTVDB
	if releaseMatchesTitle(rec.release, title) || payloadMatchesTitle(savedPayload, title) {
		t.Fatal("TMDB split accepted for a TVDB episode")
	}
	title.EpisodeOrder.Source = ""
	title.Episode = 25
	if releaseMatchesTitle(rec.release, title) || payloadMatchesTitle(savedPayload, title) {
		t.Fatal("mapping accepted for another episode")
	}
}
