package plugins

import (
	"context"
	"fmt"
	"io"

	"github.com/braedonsaunders/ether/internal/core"
)

// OpenFrontendArchiveMember shares the data API's bounded archive parser and
// opens any non-directory member by index without using its name as a path.
// The caller owns source and must close it after reader.
func OpenFrontendArchiveMember(ctx context.Context, source io.ReadSeeker, index int, limits RuntimeLimits) (io.ReadCloser, int64, error) {
	archive, err := openDataArchive(ctx, source, limits)
	if err != nil {
		return nil, 0, err
	}
	if index < 0 || index >= len(archive.members) {
		return nil, 0, fmt.Errorf("archive member index outside range")
	}
	member := archive.members[index]
	reader, err := archive.open(index)
	return reader, int64(member.Size), err
}

// ListFrontendArchiveMembers inspects a single archive using the same data
// grants as member extraction. The caller owns source.
func ListFrontendArchiveMembers(ctx context.Context, source io.ReadSeeker, limits RuntimeLimits) ([]ArchiveMember, error) {
	a, err := openDataArchive(ctx, source, limits)
	if err != nil {
		return nil, err
	}
	return a.members, nil
}

// SelectFrontendArchiveMember opens a unique safe member matched by the caller.
// The caller owns source and must close it after reader.
func SelectFrontendArchiveMember(ctx context.Context, source io.ReadSeeker, limits RuntimeLimits, matches func(ArchiveMember) bool) (io.ReadCloser, int64, error) {
	a, err := openDataArchive(ctx, source, limits)
	if err != nil {
		return nil, 0, err
	}
	selected := -1
	for i, member := range a.members {
		if member.Unsafe || member.Size == 0 || !matches(member) {
			continue
		}
		if selected >= 0 {
			return nil, 0, core.ErrSourceUnavailable
		}
		selected = i
	}
	if selected < 0 {
		return nil, 0, core.ErrSourceUnavailable
	}
	reader, err := a.open(selected)
	return reader, int64(a.members[selected].Size), err
}
