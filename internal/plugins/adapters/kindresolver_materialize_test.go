package adapters

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/clientlaunch"
	"github.com/braedonsaunders/ether/internal/segcache"
)

type materializeFixture struct {
	*bytes.Reader
	closed bool
}

func (f *materializeFixture) Name() string { return "payload.bin" }
func (f *materializeFixture) MIME() string { return "application/octet-stream" }
func (f *materializeFixture) Close() error { f.closed = true; return nil }

func TestMaterializeSelectedReleaseCacheAdmission(t *testing.T) {
	const capacity = int64(8)
	cache, err := blobcache.Open(filepath.Join(t.TempDir(), "files"), blobcache.Options{
		Unified: true, PoolCapacity: func() int64 { return capacity },
		MakeFileRoom: func(accounted, unwritten, additional int64, candidates segcache.FileCandidates) error {
			if accounted+additional > capacity {
				return blobcache.ErrTooLarge
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	ctx := context.Background()
	ns := cache.Namespace("library", blobcache.Quota{})
	openCount := 0
	var source *materializeFixture
	open := func(context.Context) (kindstream.ByteSource, error) {
		openCount++
		payload := "bytes"
		if openCount > 2 {
			payload = "other"
		}
		source = &materializeFixture{Reader: bytes.NewReader([]byte(payload))}
		return source, nil
	}
	ref, err := cacheSelectedLaunchRelease(ctx, ns, "release", 6, nil, open)
	if err != nil || !source.closed || openCount != 1 {
		t.Fatalf("first materialization: ref %s, open count %d, error %v", ref, openCount, err)
	}
	if reuse, err := cacheSelectedLaunchRelease(ctx, ns, "release", 6, nil, open); reuse != ref || err != nil || openCount != 1 {
		t.Fatalf("cache hit opened upstream: %s %d %v", reuse, openCount, err)
	}
	playing, err := ns.Open(ref)
	if err != nil {
		t.Fatal(err)
	}
	defer playing.Close()
	// A second alias for the same verified bytes fits even with a live reader.
	if _, err = cacheSelectedLaunchRelease(ctx, ns, "alias", 6, nil, open); err != nil {
		t.Fatalf("deduplicated materialization: %v", err)
	}
	if _, err = cacheSelectedLaunchRelease(ctx, ns, "another", 6, nil, open); !errors.Is(err, blobcache.ErrTooLarge) {
		t.Fatalf("inadequate cache: %v", err)
	}
	if _, ok := ns.LookupKey("release"); !ok {
		t.Fatal("materialization displaced active content")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = cacheSelectedLaunchRelease(cancelled, ns, "cancelled", 6, nil, open); !errors.Is(err, context.Canceled) || openCount != 3 {
		t.Fatalf("cancelled materialization opened upstream: %d, %v", openCount, err)
	}
}

func TestMaterializedReleaseUsesExactArchiveSelection(t *testing.T) {
	usenet := selectedLaunchRelease(clientlaunch.ReleaseSpec{NZBRef: "opaque", File: "outer.rar", Member: "directory/file.bin", MaxBytes: 1024})
	torrent := selectedLaunchRelease(clientlaunch.ReleaseSpec{TorrentRef: "opaque", InfoHash: "abcd", File: "outer.zip", Member: "directory/file.bin", MaxBytes: 1024})
	if usenet.Release.File != "outer.rar" || usenet.Release.FileHint != "directory/file.bin" || usenet.Container != nil {
		t.Fatalf("incorrect Usenet selector: %+v", usenet)
	}
	if torrent.Release.TorrentRef != "opaque" || torrent.Release.InfoHash != "" || torrent.Release.File != "outer.zip" || torrent.Release.FileHint != "" || torrent.Container == nil || torrent.Container.Member != "directory/file.bin" {
		t.Fatalf("incorrect torrent selector: %+v", torrent)
	}
}

func TestMaterializeSingleZIPMemberRejectsAmbiguity(t *testing.T) {
	zipSource := func(files ...string) *materializeFixture {
		t.Helper()
		var buf bytes.Buffer
		writer := zip.NewWriter(&buf)
		for _, name := range files {
			file, err := writer.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = io.WriteString(file, name); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return &materializeFixture{Reader: bytes.NewReader(buf.Bytes())}
	}
	src := zipSource("notes.txt", "path/payload.bin")
	member, _, err := singleMaterializedZIPMember(src, "bin", 128)
	if err != nil {
		t.Fatal(err)
	}
	defer member.Close()
	got, err := io.ReadAll(member)
	if err != nil || string(got) != "path/payload.bin" {
		t.Fatalf("selected bytes: %q, %v", got, err)
	}
	if _, _, err := singleMaterializedZIPMember(zipSource("a.bin", "b.bin"), "bin", 128); err == nil {
		t.Fatal("accepted two possible payloads")
	}
	if _, _, err := singleMaterializedZIPMember(src, "bin", 4); !errors.Is(err, blobcache.ErrTooLarge) {
		t.Fatalf("oversized member: %v", err)
	}
}

func TestMaterializedArchiveSelectsExactPayloadFromPack(t *testing.T) {
	ctx := context.Background()
	limits := plugins.RuntimeLimits{FetchBytes: 8 << 20, ArchiveMemberBytes: 8 << 20, ArchiveExpandedBytes: 16 << 20, ArchiveMembers: 512}
	for _, file := range []string{"7z/store_multi.7z", "altmount/compressed.rar"} {
		t.Run(file, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "archive", "testdata", file))
			if err != nil {
				t.Fatal(err)
			}
			source := &materializeFixture{Reader: bytes.NewReader(data)}
			members, err := plugins.ListFrontendArchiveMembers(ctx, bytes.NewReader(data), limits)
			if err != nil {
				t.Fatal(err)
			}
			var chosen plugins.ArchiveMember
			for _, member := range members {
				if !member.Unsafe && member.Size > 0 {
					chosen = member
					break
				}
			}
			if chosen.Name == "" {
				t.Fatal("fixture has no regular payload")
			}
			release := clientlaunch.ReleaseSpec{ArchiveMemberName: chosen.Name}
			reader, size, err := selectedMaterializedArchiveMember(ctx, source, release, limits, int64(chosen.Size))
			if err != nil {
				t.Fatal(err)
			}
			payload, err := io.ReadAll(reader)
			reader.Close()
			if err != nil || int64(len(payload)) != size || uint64(size) != chosen.Size {
				t.Fatalf("size=%d read=%d err=%v", size, len(payload), err)
			}
			release.ArchiveMemberExtensions = []string{"rejected"}
			if _, _, err := selectedMaterializedArchiveMember(ctx, source, release, limits, int64(chosen.Size)); !errors.Is(err, core.ErrSourceUnavailable) {
				t.Fatalf("wrong extension: %v", err)
			}
		})
	}
}

func TestDeferredLaunchPayloadSelectsZIPMember(t *testing.T) {
	var archive bytes.Buffer
	zipper := zip.NewWriter(&archive)
	for _, path := range []string{"Payload (Europe).bin", "Payload (USA).bin", "Other (USA).bin"} {
		member, err := zipper.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(member, path); err != nil {
			t.Fatal(err)
		}
	}
	if err := zipper.Close(); err != nil {
		t.Fatal(err)
	}
	limits := plugins.RuntimeLimits{FetchBytes: 1 << 20, ArchiveMemberBytes: 1 << 20, ArchiveExpandedBytes: 1 << 20, ArchiveMembers: 10}
	source := namedMaterializeFixture{
		materializeFixture: materializeFixture{Reader: bytes.NewReader(archive.Bytes())},
		name:               "Collection.zip",
	}
	selector := &core.ReleaseFileSelector{Title: "payload", Extensions: []string{"bin"}, PreferredTags: []string{"usa"}}
	member, _, err := deferredLaunchPayload(context.Background(), &source, selector, limits, 32)
	if err != nil {
		t.Fatal(err)
	}
	defer member.Close()
	data, err := io.ReadAll(member)
	if err != nil || string(data) != "Payload (USA).bin" {
		t.Fatalf("wrong member %q: %v", data, err)
	}
	selector.Title = "missing"
	if _, _, err := deferredLaunchPayload(context.Background(), &source, selector, limits, 32); !errors.Is(err, core.ErrNoMatchingReleaseFile) {
		t.Fatalf("missing payload: %v", err)
	}
}

type namedMaterializeFixture struct {
	materializeFixture
	name string
}

func (f namedMaterializeFixture) Name() string { return f.name }

func TestLaunchQueuePolicyDoesNotChangeMaterializedCacheIdentity(t *testing.T) {
	item := core.NewItemRef("example.plugin", "books", "example")
	source := clientlaunch.ReleaseSpec{TorrentRef: "opaque", File: "payload.bin", MaxBytes: 64}
	key := materializedKey(item, source)
	source.CandidateRef = "attempt-1"
	source.Queue = &clientlaunch.ReleaseQueue{}
	if got := materializedKey(item, source); got != key {
		t.Fatal("queue policy or retry correlation displaced previously materialized bytes")
	}
}
