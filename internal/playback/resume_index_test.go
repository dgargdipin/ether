package playback

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRepeatResumeWriteSkipsPayloadCommit(t *testing.T) {
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rs, err := newResumeStore(db, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rs.close(context.Background()) })
	rec := resumeRecord{userID: 7, key: 42, release: core.Release{ID: "rel"}, profile: "p", size: 10, duration: time.Second, updatedAt: time.Unix(10, 0)}
	nzb := []byte("same-nzb")
	if err := rs.put(context.Background(), rec, nzb, nil); err != nil {
		t.Fatal(err)
	}
	var commits int
	rs.payload.afterOwnerCommit = func() error {
		commits++
		return nil
	}
	rec.updatedAt = time.Unix(99, 0)
	if err := rs.put(context.Background(), rec, nzb, nil); err != nil {
		t.Fatal(err)
	}
	if commits != 0 {
		t.Fatalf("unchanged resume committed %d times", commits)
	}
	row := &resumeRecord{userID: 7, key: 42, nzbHash: nzbHash(nzb)}
	first, err := rs.readResumeNZB(context.Background(), row)
	if err != nil || string(first) != string(nzb) || commits != 1 {
		t.Fatalf("first read %q err=%v commits=%d", first, err, commits)
	}
	second, err := rs.readResumeNZB(context.Background(), row)
	if err != nil || string(second) != string(nzb) || commits != 1 {
		t.Fatalf("cached read %q err=%v commits=%d", second, err, commits)
	}
	probe := core.MediaInfo{Container: "mp4", Size: 10, Duration: time.Second, Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
	if err := rs.putWithProbe(context.Background(), rec, nzb, nil, probe); err != nil {
		t.Fatal(err)
	}
	if commits != 2 {
		t.Fatalf("first real probe commits=%d", commits)
	}
	if err := rs.putWithProbe(context.Background(), rec, nzb, nil, probe); err != nil {
		t.Fatal(err)
	}
	if commits != 2 {
		t.Fatalf("stored probe committed again: %d", commits)
	}

	// Simulate restart with a stale older-generation probe row on disk:
	// putWithProbe must overwrite it instead of treating COUNT(*)>0 as current.
	staleProbe, err := json.Marshal(probeFactsRecord{FactsVersion: core.ProbeFactsVersion - 1, Info: probe})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `UPDATE playback_probe SET info_json=? WHERE user_id=7 AND rating_key=42 AND release_id='rel'`, string(staleProbe)); err != nil {
		t.Fatal(err)
	}
	rs.freshMu.Lock()
	rs.fresh = nil
	rs.freshMu.Unlock()
	if err := rs.putWithProbe(context.Background(), rec, nzb, nil, probe); err != nil {
		t.Fatal(err)
	}
	if commits != 3 {
		t.Fatalf("stale-version probe rewrite commits=%d, want 3", commits)
	}

	// Upgrading an unproven persisted index row to mp4_stss must also commit,
	// and repeating the identical write must skip.
	pts := []core.KeyframePoint{{Offset: 100, Time: 0}, {Offset: 200, Time: time.Second}}
	if err := rs.putWithProbe(context.Background(), rec, nzb, pts, probe); err != nil {
		t.Fatal(err)
	}
	if commits != 4 {
		t.Fatalf("first index write commits=%d, want 4", commits)
	}
	probe.KeyframesSource = core.KeyframeIndexMP4STSS
	if err := rs.putWithProbe(context.Background(), rec, nzb, pts, probe); err != nil {
		t.Fatal(err)
	}
	if commits != 5 {
		t.Fatalf("index provenance upgrade commits=%d, want 5", commits)
	}
	if err := rs.putWithProbe(context.Background(), rec, nzb, pts, probe); err != nil {
		t.Fatal(err)
	}
	if commits != 5 {
		t.Fatalf("unchanged proven index committed again: %d", commits)
	}
}

func TestResumeKeyframeIndexBoundedAndPersisted(t *testing.T) {
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rs, err := newResumeStore(db, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rs.close(context.Background()) })
	ctx := context.Background()

	want := []core.KeyframePoint{{Offset: 400, Time: 40 * time.Second}}
	for i, src := range []core.KeyframeIndexSource{
		core.KeyframeIndexMP4STSS,
		core.KeyframeIndexMP4SIDX,
		core.KeyframeIndexMKVCues,
		"",
	} {
		key := core.RatingKey(42 + i)
		if err := rs.saveIndex(ctx, 7, key, "release", want, src); err != nil {
			t.Fatal(err)
		}
		got, gotSrc, err := rs.loadIndexWithSource(ctx, 7, key, "release")
		if err != nil || len(got) != 1 || got[0] != want[0] || gotSrc != src {
			t.Fatalf("source %q: loaded index = (%+v, %q), %v", src, got, gotSrc, err)
		}
	}

	// Unknown/corrupt source strings in SQLite must never be trusted.
	if _, err := db.ExecContext(ctx, `UPDATE playback_index SET source='guessed' WHERE user_id=7 AND rating_key=42 AND release_id='release'`); err != nil {
		t.Fatal(err)
	}
	if _, gotSrc, err := rs.loadIndexWithSource(ctx, 7, 42, "release"); err != nil || gotSrc != "" {
		t.Fatalf("unknown source reloaded as %q, %v; want empty", gotSrc, err)
	}

	// Truncating an index drops tail keyframes and must clear mp4_stss
	// provenance so a partial table is never treated as exact.
	points := make([]core.KeyframePoint, maxResumeKeyframes+1)
	for i := range points {
		points[i] = core.KeyframePoint{Offset: int64(i + 1), Time: time.Duration(i + 1)}
	}
	if err := rs.saveIndex(ctx, 7, 100, "bounded", points, core.KeyframeIndexMP4STSS); err != nil {
		t.Fatal(err)
	}
	got, gotSrc, err := rs.loadIndexWithSource(ctx, 7, 100, "bounded")
	if err != nil || len(got) != maxResumeKeyframes {
		t.Fatalf("bounded index length = %d, %v", len(got), err)
	}
	if gotSrc != "" {
		t.Fatalf("truncated mp4_stss index kept source = %q, want empty", gotSrc)
	}

	// Even if a pre-existing DB row holds >maxResumeKeyframes points tagged
	// mp4_stss, truncation on read must also clear source.
	rawOversize, err := json.Marshal(points)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE playback_index SET points_json=?, source=? WHERE user_id=7 AND rating_key=100 AND release_id='bounded'`, string(rawOversize), string(core.KeyframeIndexMP4STSS)); err != nil {
		t.Fatal(err)
	}
	got, gotSrc, err = rs.loadIndexWithSource(ctx, 7, 100, "bounded")
	if err != nil || len(got) != maxResumeKeyframes || gotSrc != "" {
		t.Fatalf("oversized DB row reloaded as (len=%d, source=%q, err=%v), want (%d, \"\", nil)", len(got), gotSrc, err, maxResumeKeyframes)
	}
}
