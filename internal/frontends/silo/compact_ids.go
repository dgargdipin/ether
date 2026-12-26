package silo

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

const (
	compactSplit int64 = 1 << 30
	derivedStart int64 = 3 << 29
	// Leave the largest signed 32-bit ID for the virtual Catch-up library.
	derivedCount int64 = 1<<29 - 1
)

func derivedWireID(kind, ref string) int64 {
	hash := sha256.Sum256([]byte("ether-silo-id-v1\x00" + kind + "\x00" + ref))
	return derivedStart + int64(binary.BigEndian.Uint64(hash[:8])%uint64(derivedCount))
}

func (i *instance) wireID(ctx context.Context, kind, ref string) (string, error) {
	if kind == "library" && ref == nowAvailableLibraryID {
		return ref, nil
	}
	if n, err := ids.ParseDecimal(ref); err == nil && n > 0 && n < compactSplit {
		return ref, nil
	}
	if ref == "" {
		return "", ids.ErrInvalid
	}
	// Subtitle offers are created by a POST. Their reference is the provider's
	// opaque download offer, so keep the existing allocation for that flow.
	if kind == "subtitle" {
		n, err := i.host.IDs.Compact(ctx, "silo", kind, ref)
		if err != nil {
			return "", err
		}
		if n <= 0 || int64(n) >= compactSplit {
			return "", ids.ErrInvalid
		}
		return ids.Decimal(compactSplit + int64(n)), nil
	}
	return reqmemo.Do(ctx, "silo:wire-id:"+kind+":"+ref, func() (string, error) {
		if wire, err := i.legacyWireID(ctx, kind, ref); wire != "" || err != nil {
			return wire, err
		}
		n := derivedWireID(kind, ref)
		existing, err := i.host.IDs.Resolve(ctx, "silo", kind, int32(n-compactSplit))
		if err == nil && existing != ref {
			return "", ids.ErrInvalid
		}
		if err != nil && !errors.Is(err, frontend.ErrNotFound) && !errors.Is(err, ids.ErrInvalid) {
			return "", err
		}
		return ids.Decimal(n), nil
	})
}

func (i *instance) legacyWireID(ctx context.Context, kind, ref string) (string, error) {
	legacy, err := i.host.IDs.LookupCompactBatch(ctx, "silo", kind, []string{ref})
	if err != nil && !errors.Is(err, ids.ErrInvalid) {
		return "", err
	}
	n := legacy[ref]
	if n <= 0 || int64(n) >= compactSplit {
		return "", nil
	}
	wire := ids.Decimal(compactSplit + int64(n))
	if kind == "library" && isCatchUpLibrary(wire) {
		return "", nil
	}
	return wire, nil
}

func (i *instance) nativeID(ctx context.Context, kind, wire string) (string, error) {
	n, err := ids.ParseDecimal(wire)
	if err != nil || n <= 0 || n > 1<<31-1 || n == compactSplit || (kind == "library" && isCatchUpLibrary(wire)) {
		return "", ids.ErrInvalid
	}
	if n < compactSplit {
		return wire, nil
	}
	ref, err := i.host.IDs.Resolve(ctx, "silo", kind, int32(n-compactSplit))
	if err == nil || kind != "library" || n < derivedStart || i.host.Experience == nil {
		return ref, err
	}
	if !errors.Is(err, frontend.ErrNotFound) && !errors.Is(err, ids.ErrInvalid) {
		return "", err
	}
	// PublishedViews reads existing library records on every node. Resolve
	// independently of viewer visibility, then let the caller apply the usual
	// library access checks. Reject collisions rather than redirect a client.
	views, err := reqmemo.Do(ctx, "silo:published-views", func() ([]frontend.View, error) {
		return i.host.Experience.PublishedViews(ctx)
	})
	if err != nil {
		return "", err
	}
	ref = ""
	for _, view := range views {
		if derivedWireID(kind, view.ID) != n {
			continue
		}
		candidate, err := i.wireID(ctx, kind, view.ID)
		if err != nil {
			return "", err
		}
		if candidate != wire {
			continue
		}
		if ref != "" && ref != view.ID {
			return "", ids.ErrInvalid
		}
		ref = view.ID
	}
	if ref == "" {
		return "", ids.ErrInvalid
	}
	return ref, nil
}

func (i *instance) viewerWireID(ctx context.Context, id int64) string {
	if id <= 0 {
		return ""
	}
	wire, _ := i.wireID(ctx, "viewer", ids.Decimal(id))
	return wire
}
