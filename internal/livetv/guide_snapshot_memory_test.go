package livetv

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"
	"unsafe"

	"github.com/braedonsaunders/ether/internal/store"
)

// Use the same 701 channels and 12s/20s programme items as the bulk atomicity
// fixture. Short media must not make a metadata edit re-materialize the guide.
func TestGuideSnapshotBulkMetadataMemory(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	// Use the offline service path so warm saves publish the whole fixture
	// lineup without a live worker or per-channel viewer demand.
	s := &Service{o: Options{DB: db, Now: func() time.Time { return now }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	ids := make([]string, 701)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range ids {
		c := testChannel()
		c.ID = fmt.Sprintf("channel-%04d", i)
		ids[i] = c.ID
		c.StreamURL = "https://provider.invalid/private"
		c.Private = true
		raw, e := json.Marshal(c)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = tx.ExecContext(ctx, "INSERT INTO livetv_channels(id,data) VALUES(?,?)", c.ID, raw); e != nil {
			t.Fatal(e)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// The fixture inserts channels directly and has no service lifecycle
	// worker: read channel existence as a commit would.
	if !s.enabled(ctx) {
		t.Fatal("fixture has no channels enabled")
	}
	if err = s.refreshVirtualGuide(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.refreshTimelineGuide(ctx); err != nil {
		t.Fatal(err)
	}
	// Identical channels must share the backing tables for each horizon.
	// Count retained capacity directly so unrelated allocations and GC cannot
	// affect the memory assertion.
	guide := s.virtualGuide.entries[ids[0]]
	timeline := s.virtualGuide.timeline[ids[0]]
	for _, id := range ids {
		entry := s.virtualGuide.entries[id]
		extended := s.virtualGuide.timeline[id]
		if entry == nil || entry.raw == nil || entry.raw != guide.raw ||
			entry.playback != guide.raw || entry.guide != guide.raw {
			t.Fatalf("channel %s does not share the compact guide table", id)
		}
		if extended == nil || extended.raw == nil || extended.raw != timeline.raw ||
			extended.playback != timeline.raw || extended.guide != timeline.raw {
			t.Fatalf("channel %s does not share the compact timeline table", id)
		}
		if extended.until.Before(now.Add(28 * 24 * time.Hour)) {
			t.Fatalf("short timeline horizon for %s", id)
		}
	}
	const rowBudget = 8 << 20
	rowBytes := uintptr(cap(guide.raw.rows)+cap(timeline.raw.rows)) * unsafe.Sizeof(compactProgrammeRow{})
	if len(guide.raw.rows) == 0 || len(timeline.raw.rows) == 0 || rowBytes > rowBudget {
		t.Fatalf("compact guide and timeline row storage: %d bytes, want populated tables within %d bytes", rowBytes, rowBudget)
	}
	guideTable := guide.raw
	builds := s.virtualGuide.builds.Load()
	first, err := s.Channel(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	windowFrom := now
	windowBefore, _ := json.Marshal(s.virtualProgrammes(first, windowFrom, windowFrom.Add(time.Minute), "raw"))
	// Metadata reuse must also outlive the former thirty-second rebuild TTL.
	now = now.Add(time.Minute)
	favorite := true
	n, err := s.UpdateChannels(ctx, ChannelBatch{IDs: ids, Favorite: &favorite})
	if err != nil || n != len(ids) {
		t.Fatalf("bulk favorite: n=%d err=%v", n, err)
	}
	s.virtualGuide.mu.RLock()
	for _, id := range ids {
		entry := s.virtualGuide.entries[id]
		if entry == nil || entry.raw != guideTable {
			t.Errorf("metadata update rebuilt schedule for %s", id)
			break
		}
		if !entry.channel.Favorite {
			t.Errorf("favorite metadata stale for %s", id)
			break
		}
	}
	s.virtualGuide.mu.RUnlock()
	// The same invariant covers the record editor's other metadata fields.
	c, err := s.Channel(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	c.Name = "Updated station"
	c.Number = "99"
	c.Logo = "/new-logo"
	c.Enabled = false
	c.Private = false
	c.Group = "Updated group"
	c.CustomGroup = true
	if _, err = s.SaveChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	s.virtualGuide.mu.RLock()
	entry := s.virtualGuide.entries[c.ID]
	retained := entry != nil && entry.raw == guideTable
	s.virtualGuide.mu.RUnlock()
	if !retained {
		t.Fatal("record metadata update rebuilt its schedule")
	}
	windowAfter, _ := json.Marshal(s.virtualProgrammes(c, windowFrom, windowFrom.Add(time.Minute), "raw"))
	if string(windowBefore) != string(windowAfter) {
		t.Fatal("metadata update changed programme output")
	}
	if extra := s.virtualGuide.builds.Load() - builds; extra != 0 {
		t.Fatalf("metadata edits compiled %d new schedules", extra)
	}
	if size := unsafe.Sizeof(compactProgrammeRow{}); size > 32 {
		t.Fatalf("compact programme row grew to %d bytes", size)
	}
}
