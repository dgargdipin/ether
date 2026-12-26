package silo

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type compactTestIDs struct {
	legacyLibrary string
}

func (a compactTestIDs) Compact(_ context.Context, _, kind, _ string) (int32, error) {
	if kind != "subtitle" {
		return 0, errors.New("browse attempted to allocate an ID")
	}
	return 1, nil
}

func (a compactTestIDs) LookupBatch(_ context.Context, surface, kind string, refs []string) (map[string]int32, error) {
	if surface == "xtream" && kind == "channel" && len(refs) == 1 && refs[0] == "news" {
		return map[string]int32{"news": 17}, nil
	}
	if kind == "library" && len(refs) == 1 && refs[0] == a.legacyLibrary {
		return map[string]int32{a.legacyLibrary: 1}, nil
	}
	return nil, nil
}

func (a compactTestIDs) Resolve(_ context.Context, surface, kind string, n int32) (string, error) {
	if surface == "xtream" && kind == "channel" && n == 17 {
		return "news", nil
	}
	if n == 1 && kind == "library" && a.legacyLibrary != "" {
		return a.legacyLibrary, nil
	}
	if n == 1 && kind == "subtitle" {
		return "9223372036854775807", nil
	}
	return "", frontend.ErrNotFound
}

func TestSiloCompactIdentifierInvariants(t *testing.T) {
	ctx := context.Background()
	library := strconv.FormatInt(ids.PersonalViewBit|123, 10)
	legacy := strconv.FormatInt(ids.PersonalViewBit|456, 10)
	host := frontend.Host{
		IDs: ids.Codecs{Allocator: compactTestIDs{legacyLibrary: legacy}},
		Experience: frontendtest.Experience{PublishedViewsFunc: func(context.Context) ([]frontend.View, error) {
			return []frontend.View{{ID: library}, {ID: legacy}}, nil
		}},
	}
	i := &instance{host: host}
	other := &instance{host: host}
	for _, tc := range []struct{ kind, ref string }{
		{"library", library}, {"library", legacy}, {"subtitle", "9223372036854775807"},
	} {
		wire, err := i.wireID(ctx, tc.kind, tc.ref)
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.ParseInt(wire, 10, 32)
		if err != nil || n <= 0 || strconv.FormatInt(n, 10) != wire {
			t.Fatalf("%s: %q %v", tc.kind, wire, err)
		}
		if tc.ref == legacy && n != compactSplit+1 {
			t.Fatalf("legacy library ID changed to %q", wire)
		}
		ref, err := other.nativeID(ctx, tc.kind, wire)
		if err != nil || ref != tc.ref {
			t.Fatalf("%s: %q %v", tc.kind, ref, err)
		}
	}
	if wire := i.viewerWireID(ctx, 9223372036854775807); wire == "" || wire != other.viewerWireID(ctx, 9223372036854775807) {
		t.Fatalf("large viewer ID %q is empty or node-dependent", wire)
	}
	guid, _ := ids.StringGUID(ids.Channel, "news")
	wire, err := i.liveChannelFileID(ctx, guid, "news")
	if err != nil || !isLiveChannelFileID(wire) {
		t.Fatalf("live ID %q %v", wire, err)
	}
	resolved := other.resolveLiveChannelFileID(ctx, wire)
	if resolved != guid {
		t.Fatalf("live ID resolved to %q", resolved)
	}
	for _, invalid := range []string{"0", "01", "-1", "2147483648", "1073741824", catchUpLibraryWireID} {
		if _, err := i.nativeID(ctx, "library", invalid); err == nil {
			t.Fatalf("accepted %q", invalid)
		}
	}
}
