package debrid

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDeferredAnswerFilesFollowTheirVerdict(t *testing.T) {
	ctx := core.WithPlaybackDelivery(t.Context())
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &Service{db: db, log: slog.Default()}
	var fills []answerFileWrite
	p := &accountPacer{identity: "account", answers: &answerStore{
		db: db, queueFiles: func(fill answerFileWrite) { fills = append(fills, fill) },
	}}
	now := time.Now()
	key := answerKey{hash: "torrent"}
	files := []answerFile{{ID: "1", Path: strings.Repeat("folder/", 1000) + "episode.mkv"}}

	p.writeAnswer(ctx, key, learnedAnswer{verdict: answerCached, torrentID: "first", files: files}, now)
	if len(fills) != 1 {
		t.Fatalf("queued %d file lists", len(fills))
	}
	if a := p.answer(ctx, key, now); len(a.files) != 1 || a.files[0].Path != files[0].Path {
		t.Fatal("the local account lost its file list while the write was pending")
	}
	s.flushAnswerFiles(db, fills)
	peer := &accountPacer{identity: p.identity, answers: &answerStore{db: db}}
	if a := peer.answer(ctx, key, now); len(a.files) != 1 || a.files[0].Path != files[0].Path {
		t.Fatal("the file list did not become durable")
	}

	fills = nil
	p.writeAnswer(ctx, key, learnedAnswer{verdict: answerCached, torrentID: "second", files: files}, now)
	p.writeAnswer(ctx, key, learnedAnswer{verdict: answerCold}, now)
	s.flushAnswerFiles(db, fills)
	if a := peer.answer(ctx, key, now); a.verdict != answerCold || len(a.files) != 0 {
		t.Fatal("a delayed file list overwrote a newer provider verdict")
	}
}

func TestPayloadWriterDrainsCapturedDatabase(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := &Service{db: db, log: slog.Default()}
	p := Payload{Key: "release", ReleaseID: "release", Provider: "account", TorrentID: "file", InfoHash: strings.Repeat("a", 40), Size: 1}
	s.verdictWriter.enqueuePayload(s, p.Key, payloadWrite{raw: string(p.Encode()), at: time.Now().Unix()})
	s.db = nil
	s.Close()

	var raw string
	if err := db.QueryRowContext(ctx, `SELECT payload FROM debrid_payloads WHERE release_key=?`, p.Key).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if got, err := DecodePayload([]byte(raw)); err != nil || got.TorrentID != p.TorrentID {
		t.Fatalf("payload after Close: %v, %v", got.TorrentID, err)
	}
}
