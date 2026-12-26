package kindstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

const maxArchiveDictBytes = 128 << 20

func wrapArchiveUnstreamable(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, core.ErrArchiveUnstreamable) {
		return err
	}
	if errors.Is(err, archive.ErrEncrypted) || errors.Is(err, archive.ErrUnsupported) {
		return fmt.Errorf("%w: %w", ErrMemberUndecodable, err)
	}
	return err
}

// OpenContainer opens an archive container (RAR4/RAR5/7z/ZIP) over one or more
// VolumeRefs and returns a ByteSource for the requested inner member (spec §5.3).
//
// Store-mode members (including encrypted store-mode RAR/7z when PasswordSecret
// is supplied) are served directly via archive.NewMemberReader without
// extracting the archive. Compressed ZIP, 7z (single-coder LZMA/LZMA2), RAR4,
// and RAR5 members are sequentially decoded into deps.Cache via ExtractMember.
// Encrypted non-stored members and unsupported archive formats/methods fail with
// ErrMemberUndecodable (wrapping core.ErrArchiveUnstreamable).
func OpenContainer(ctx context.Context, c core.ContainerRef, declaredMIME string, maxBytes int64, deps Deps) (ByteSource, error) {
	return openContainer(ctx, c, declaredMIME, maxBytes, expectedDigests{}, deps)
}

func openContainer(ctx context.Context, c core.ContainerRef, declaredMIME string, maxBytes int64, digests expectedDigests, deps Deps) (ByteSource, error) {
	if len(c.Volumes) == 0 {
		return nil, errors.New("kindstream: container has no volumes")
	}

	var password string
	if strings.TrimSpace(c.PasswordSecret) != "" {
		if deps.Secret == nil {
			return nil, fmt.Errorf("kindstream: container requires password secret %q but no secret provider configured", c.PasswordSecret)
		}
		pw, err := deps.Secret(ctx, strings.TrimSpace(c.PasswordSecret))
		if err != nil {
			return nil, fmt.Errorf("kindstream: resolve container password %q: %w", c.PasswordSecret, err)
		}
		password = pw
	}

	rawVols, closers, origin, err := openContainerVolumes(ctx, c.Volumes, deps)
	if err != nil {
		return nil, err
	}
	vols := bufferArchiveVolumes(ctx, rawVols)
	closeAll := func() { closeArchiveVolumes(closers) }

	format, err := detectContainerFormat(vols[0], c.Format)
	if err != nil {
		closeAll()
		return nil, wrapArchiveUnstreamable(err)
	}

	members, zipEntries, err := listContainerMembers(ctx, format, vols, password)
	if err != nil {
		closeAll()
		return nil, wrapArchiveUnstreamable(err)
	}

	selected, nonDirIdx, err := selectArchiveMember(members, zipEntries, c.Member, c.MemberIndex)
	if err != nil {
		closeAll()
		return nil, err
	}

	record, err := selectedArchiveRecord(format, selected, nonDirIdx, zipEntries)
	if err != nil {
		closeAll()
		return nil, err
	}
	if format == archive.Format7z && !selected.Stored && !selected.Encrypted && !origin.immutable && deps.Cache != nil {
		if err := checkMemberSize(selected, maxBytes, digests); err != nil {
			closeAll()
			return nil, err
		}
		solid, err := inspectSolidMember(ctx, vols, record, maxBytes, deps)
		if err != nil {
			closeAll()
			return nil, err
		}
		if solid {
			closeAll()
			staged, pins, err := cacheSolidContainer(ctx, c, deps)
			if err != nil {
				return nil, err
			}
			defer closeArchiveVolumes(pins)
			return openContainer(ctx, staged, declaredMIME, maxBytes, digests, deps)
		}
	}
	return openResolvedMember(ctx, rawVols, vols, closers, record, origin, declaredMIME, maxBytes, digests, deps)
}

// openResolvedMember takes ownership of the volumes. Only direct member reads
// transfer that ownership to the returned source.
func openResolvedMember(
	ctx context.Context,
	rawVols, bufferedVols []archive.Volume,
	closers []io.Closer,
	record extractionRecord,
	origin extractionOrigin,
	declaredMIME string,
	maxBytes int64,
	digests expectedDigests,
	deps Deps,
) (ByteSource, error) {
	defer func() { closeArchiveVolumes(closers) }()
	selected := record.member
	if err := checkMemberSize(selected, maxBytes, digests); err != nil {
		return nil, err
	}
	if err := selected.Streamable(); err != nil {
		if errors.Is(err, archive.ErrCompressed) || errors.Is(err, archive.ErrSolid) {
			return extractResolvedMember(ctx, bufferedVols, origin, record, declaredMIME, maxBytes, digests, deps)
		}
		return nil, wrapArchiveUnstreamable(err)
	}
	if record.zip != nil && len(selected.Extents) == 0 {
		resolved, _, err := archive.ResolveZIPEntry(bufferedVols, *record.zip)
		if err != nil {
			return nil, wrapArchiveUnstreamable(err)
		}
		resolved.Extents, err = archive.SplitExtents(rawVols, resolved.Extents)
		if err != nil {
			return nil, err
		}
		selected = resolved
	}

	// Random reads should use the raw readers, independent of the sequential
	// buffer used to read the directory and local headers.
	mr, err := archive.NewMemberReader(selected, rawVols)
	if err != nil {
		return nil, wrapArchiveUnstreamable(err)
	}
	head, err := readMemberHead(mr, selected.Size)
	if err != nil {
		return nil, err
	}
	resolvedMIME, err := verifyAndResolveMIME(head, declaredMIME, selected.Name)
	if err != nil {
		return nil, err
	}
	bs := &containerMemberSource{
		r: mr, size: selected.Size, name: memberDisplayName(selected.Name),
		mime: resolvedMIME, closers: closers,
	}
	closers = nil
	return applyDigests(ctx, bs, digests, maxBytes, record.cacheKey(origin, deps.ItemIndex, digests), deps)
}

func checkMemberSize(m archive.Member, maxBytes int64, digests expectedDigests) error {
	if m.Size <= 0 {
		return fmt.Errorf("kindstream: archive member %q is empty: %w", m.Name, core.ErrNoUsableFile)
	}
	if maxBytes > 0 && m.Size > maxBytes {
		return fmt.Errorf("%w: member %q unpacked size %d exceeds limit %d", ErrSizeLimitExceeded, m.Name, m.Size, maxBytes)
	}
	return digests.checkSize(m.Size)
}

// ExtractMember decodes the selected record from a newly opened container.
// Revalidate the caller's selection against the live directory first.
func ExtractMember(
	ctx context.Context,
	c core.ContainerRef,
	format archive.Format,
	selected archive.Member,
	nonDirIdx int,
	declaredMIME string,
	maxBytes int64,
	deps Deps,
) (ByteSource, error) {
	rawVols, closers, origin, err := openContainerVolumes(ctx, c.Volumes, deps)
	if err != nil {
		return nil, err
	}
	defer closeArchiveVolumes(closers)
	vols := bufferArchiveVolumes(ctx, rawVols)
	members, entries, err := listContainerMembers(ctx, format, vols, "")
	if err != nil {
		return nil, wrapExtractErr(err)
	}
	live, _, err := selectArchiveMember(members, entries, "", &nonDirIdx)
	if err != nil {
		return nil, err
	}
	record, err := selectedArchiveRecord(format, live, nonDirIdx, entries)
	if err != nil {
		return nil, err
	}
	if !record.matches(nonDirIdx, selected) || live.Method != selected.Method {
		return nil, fmt.Errorf("archive member changed: %w", archive.ErrCorrupt)
	}
	if format == archive.Format7z && !live.Encrypted && !origin.immutable && deps.Cache != nil {
		if err := checkMemberSize(live, maxBytes, expectedDigests{}); err != nil {
			return nil, err
		}
		solid, err := inspectSolidMember(ctx, vols, record, maxBytes, deps)
		if err != nil {
			return nil, err
		}
		if solid {
			staged, pins, err := cacheSolidContainer(ctx, c, deps)
			if err != nil {
				return nil, err
			}
			defer closeArchiveVolumes(pins)
			return ExtractMember(ctx, staged, format, selected, nonDirIdx, declaredMIME, maxBytes, deps)
		}
	}
	return extractResolvedMember(ctx, vols, origin, record, declaredMIME, maxBytes, expectedDigests{}, deps)
}

type extractionOrigin struct {
	key       string
	immutable bool
}

type extractionRecord struct {
	format  archive.Format
	member  archive.Member
	ordinal int
	zip     *archive.ZIPEntry
}

func selectedArchiveRecord(format archive.Format, member archive.Member, ordinal int, entries []archive.ZIPEntry) (extractionRecord, error) {
	record := extractionRecord{format: format, member: member, ordinal: ordinal}
	if format != archive.FormatZIP {
		return record, nil
	}
	if ordinal < 0 || ordinal >= len(entries) {
		return extractionRecord{}, fmt.Errorf("archive member not found: %w", archive.ErrCorrupt)
	}
	record.zip = &entries[ordinal]
	return record, nil
}

func (r extractionRecord) matches(ordinal int, member archive.Member) bool {
	return ordinal == r.ordinal && member.Name == r.member.Name && member.Size == r.member.Size &&
		(r.format != archive.Format7z || member.Method == r.member.Method)
}

func (r extractionRecord) cacheKey(origin extractionOrigin, itemIndex int, digests expectedDigests) string {
	// Mutable origins without a payload fingerprint may materialize a blob
	// by content hash, but cannot reuse an extraction via a cache alias.
	if r.zip == nil && !origin.immutable && !digests.hasHash() {
		return ""
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "archive-member-v2|%q|%q|%q|%d|%d|%q|%d",
		origin.key, r.format, r.member.Name, r.ordinal, r.member.Size, r.member.Method, itemIndex)
	if z := r.zip; z != nil {
		_, _ = fmt.Fprintf(h, "|%q|%d|%d|%08x|%d|%d", z.RawName, z.MethodCode, z.CompSize, z.CRC32, z.Flags, z.LocalOffset)
	}
	return "extract-" + hex.EncodeToString(h.Sum(nil)[:12]) + "-" + memberDisplayName(r.member.Name)
}

func extractResolvedMember(
	ctx context.Context,
	vols []archive.Volume,
	origin extractionOrigin,
	record extractionRecord,
	declaredMIME string,
	maxBytes int64,
	digests expectedDigests,
	deps Deps,
) (ByteSource, error) {
	selected := record.member
	if err := checkMemberSize(selected, maxBytes, digests); err != nil {
		return nil, err
	}
	if selected.Encrypted || deps.Cache == nil {
		return nil, fmt.Errorf("%w: cannot extract archive member %q", ErrMemberUndecodable, selected.Name)
	}
	limit, err := memberExtractionLimit(selected, maxBytes, deps)
	if err != nil {
		return nil, err
	}

	key := record.cacheKey(origin, deps.ItemIndex, digests)
	if key != "" {
		key = digests.cacheKey(key)
	}
	write := func(ctx context.Context) (blobcache.Ref, error) {
		rc, err := record.open(ctx, vols, limit)
		if err != nil {
			return "", wrapExtractErr(err)
		}
		defer rc.Close()

		var reader io.Reader = rc
		if limit > 0 {
			reader = &limitEnforcingReader{r: rc, max: limit}
		}
		ref, err := digests.put(ctx, deps.Cache, key, reader, selected.Size, declaredMIME)
		if errors.Is(err, blobcache.ErrTooLarge) {
			return "", fmt.Errorf("%w: %v", ErrSizeLimitExceeded, err)
		}
		return ref, err
	}
	var ref blobcache.Ref
	if key == "" {
		ref, err = write(ctx)
	} else {
		ref, err = deps.Cache.SingleFlightPut(ctx, key, write)
	}
	if err != nil {
		return nil, err
	}
	return finalizeExtractedMember(ref, selected.Name, selected.Size, declaredMIME, deps)
}

func memberExtractionLimit(m archive.Member, maxBytes int64, deps Deps) (int64, error) {
	limit := effectiveMemberMaxBytes(maxBytes, deps)
	if limit > 0 && m.Size > limit {
		return 0, fmt.Errorf("%w: member %q unpacked size %d exceeds limit %d", ErrSizeLimitExceeded, m.Name, m.Size, limit)
	}
	return limit, nil
}

func inspectSolidMember(ctx context.Context, vols []archive.Volume, record extractionRecord, maxBytes int64, deps Deps) (bool, error) {
	limit, err := memberExtractionLimit(record.member, maxBytes, deps)
	if err != nil {
		return false, err
	}
	solid, err := archive.Inspect7zMember(ctx, vols, record.matches, maxArchiveDictBytes, limit)
	return solid, wrapExtractErr(err)
}

func (r extractionRecord) open(ctx context.Context, vols []archive.Volume, limit int64) (io.ReadCloser, error) {
	if z := r.zip; z != nil {
		_, off, err := archive.ResolveZIPEntry(vols, *z)
		if err != nil {
			return nil, err
		}
		data := io.NewSectionReader(archive.NewMultiReader(vols), off, z.CompSize)
		return archive.OpenZIPDataReader(data, z.Name, z.MethodCode, z.Size, z.CRC32)
	}
	switch r.format {
	case archive.Format7z:
		rc, _, err := archive.Open7zMember(ctx, vols, r.matches, maxArchiveDictBytes, limit)
		return rc, err
	case archive.FormatRAR4, archive.FormatRAR5:
		rc, _, err := archive.OpenRARMember(ctx, vols, r.matches, maxArchiveDictBytes, limit)
		return rc, err
	default:
		return nil, fmt.Errorf("%w: unsupported archive format %s", ErrMemberUndecodable, r.format)
	}
}

func closeArchiveVolumes(closers []io.Closer) {
	for _, cl := range closers {
		_ = cl.Close()
	}
}

func bufferArchiveVolumes(ctx context.Context, vols []archive.Volume) []archive.Volume {
	buffered := make([]archive.Volume, len(vols))
	for i, v := range vols {
		buffered[i] = archive.Volume{R: newSeqBufferedReaderAt(ctx, v.R, v.Size), Size: v.Size}
	}
	return buffered
}

func openContainerVolumes(ctx context.Context, refs []core.VolumeRef, deps Deps) ([]archive.Volume, []io.Closer, extractionOrigin, error) {
	vols := make([]archive.Volume, 0, len(refs))
	closers := make([]io.Closer, 0, len(refs))
	origin := extractionOrigin{immutable: true}
	h := sha256.New()
	for i, ref := range refs {
		src, err := openVolumeRef(ctx, ref, deps)
		if err != nil {
			closeArchiveVolumes(closers)
			return nil, nil, extractionOrigin{}, fmt.Errorf("kindstream: open container volume %d: %w", i, err)
		}
		closers = append(closers, src)
		vols = append(vols, archive.Volume{R: src, Size: src.Size()})
		blobRef := strings.TrimSpace(ref.BlobRef)
		origin.immutable = origin.immutable && blobRef != ""
		_, _ = fmt.Fprintf(h, "%q|%q|%d\n", blobRef, ref.URL, src.Size())
	}
	origin.key = hex.EncodeToString(h.Sum(nil))
	return vols, closers, origin, nil
}

// Solid remote 7z needs local volumes. Download fresh copies so callers can
// run selection against the immutable snapshots they will decode.
func cacheSolidContainer(ctx context.Context, c core.ContainerRef, deps Deps) (core.ContainerRef, []io.Closer, error) {
	refs := append([]core.VolumeRef(nil), c.Volumes...)
	var pins []io.Closer
	for i, ref := range refs {
		if strings.TrimSpace(ref.BlobRef) != "" {
			continue
		}
		src, blobRef, err := cacheSolidVolume(ctx, ref, deps)
		if err != nil {
			closeArchiveVolumes(pins)
			return core.ContainerRef{}, nil, fmt.Errorf("kindstream: cache solid 7z volume %d: %w", i, err)
		}
		pins = append(pins, src)
		refs[i] = core.VolumeRef{BlobRef: string(blobRef), Size: src.Size()}
	}
	c.Volumes = refs
	return c, pins, nil
}

func readMemberHead(r io.ReaderAt, size int64) ([]byte, error) {
	if size <= 0 {
		return nil, nil
	}
	head := make([]byte, min(size, probeHeadBytes))
	n, err := r.ReadAt(head, 0)
	if err != nil && (!errors.Is(err, io.EOF) || n != len(head)) {
		return nil, fmt.Errorf("kindstream: read member head: %w", err)
	}
	if n != len(head) {
		return nil, fmt.Errorf("kindstream: read member head: %w", io.ErrUnexpectedEOF)
	}
	return head, nil
}

func finalizeExtractedMember(ref blobcache.Ref, memberName string, memberSize int64, declaredMIME string, deps Deps) (ByteSource, error) {
	cachedSrc, err := deps.Cache.Open(ref)
	if err != nil {
		return nil, err
	}
	if cachedSrc.Size() != memberSize {
		_ = cachedSrc.Close()
		return nil, fmt.Errorf("archive member size changed: %w", archive.ErrCorrupt)
	}
	return finalizeSourceMIME(&renamedByteSource{
		ByteSource: cachedSrc,
		name:       memberDisplayName(memberName),
	}, declaredMIME, memberDisplayName(memberName))
}

func wrapExtractErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, core.ErrArchiveUnstreamable) {
		return err
	}
	if errors.Is(err, archive.ErrEncrypted) ||
		errors.Is(err, archive.ErrUnsupported) ||
		errors.Is(err, archive.ErrCompressed) ||
		errors.Is(err, archive.ErrSolid) {
		return fmt.Errorf("%w: %w", ErrMemberUndecodable, err)
	}
	return err
}

func openVolumeRef(ctx context.Context, v core.VolumeRef, deps Deps) (ByteSource, error) {
	if strings.TrimSpace(v.BlobRef) != "" {
		if deps.Cache == nil {
			return nil, errors.New("kindstream: volume references blobRef but Cache is nil")
		}
		src, err := deps.Cache.Open(blobcache.Ref(strings.TrimSpace(v.BlobRef)))
		if err != nil {
			return nil, err
		}
		if v.Size > 0 && src.Size() != v.Size {
			_ = src.Close()
			return nil, fmt.Errorf("kindstream: cached volume size %d != declared %d", src.Size(), v.Size)
		}
		return src, nil
	}
	if strings.TrimSpace(v.URL) == "" {
		return nil, errors.New("kindstream: volume has neither url nor blobRef")
	}

	tmpl, err := ParseURLTemplate(v.URL, deps.AllowHost)
	if err != nil {
		return nil, err
	}
	redirectPatterns, err := validateRedirectHeaderPatterns(v.KeepHeadersOnRedirect, deps.AllowHost)
	if err != nil {
		return nil, err
	}
	hdrs, err := ExpandHeaders(ctx, v.Headers, deps.Secret)
	if err != nil {
		return nil, err
	}
	hr, err := newHTTPReaderAt(ctx, httpReaderConfig{
		Template:              tmpl,
		Headers:               hdrs,
		SecretHeaderKeys:      secretHeaderNames(v.Headers),
		KeepHeadersOnRedirect: redirectPatterns,
		ItemIndex:             deps.ItemIndex,
		KnownSize:             v.Size,
		MIME:                  "application/octet-stream",
		Client:                deps.HTTP,
		AllowHost:             deps.AllowHost,
		Backoff:               deps.Backoff,
	})
	if err == nil {
		return hr, nil
	}
	var noRange *noRangeSupportError
	if errors.As(err, &noRange) {
		defer noRange.closeBody()
		if deps.Cache == nil {
			return nil, err
		}
		return downloadFromNoRangeResponse(ctx, v.URL, noRange, expectedDigests{}, "application/octet-stream", 0, deps)
	}
	return nil, err
}

func cacheSolidVolume(ctx context.Context, v core.VolumeRef, deps Deps) (ByteSource, blobcache.Ref, error) {
	ps := core.PlayableSource{
		Pattern: PatternDownload, URL: v.URL, Headers: v.Headers,
		KeepHeadersOnRedirect: v.KeepHeadersOnRedirect, Size: v.Size,
		MIME: "application/octet-stream",
	}
	return materializeDownload(ctx, ps, expectedDigests{size: ps.Size}, deps, true)
}

func detectContainerFormat(vol0 archive.Volume, hint string) (archive.Format, error) {
	if vol0.Size < archive.SignatureLen {
		return archive.FormatUnknown, fmt.Errorf("kindstream: volume 0 too short (%d bytes): %w", vol0.Size, archive.ErrNotArchive)
	}
	var head [archive.SignatureLen]byte
	n, err := vol0.R.ReadAt(head[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return archive.FormatUnknown, fmt.Errorf("kindstream: read volume 0 signature: %w", err)
	}
	detected := archive.Detect(head[:n])
	hint = strings.ToLower(strings.TrimSpace(hint))
	switch hint {
	case "":
		if detected == archive.FormatUnknown {
			return archive.FormatUnknown, archive.ErrNotArchive
		}
		return detected, nil
	case "rar", "cbr":
		if detected == archive.FormatRAR4 || detected == archive.FormatRAR5 {
			return detected, nil
		}
		return archive.FormatUnknown, fmt.Errorf("kindstream: expected rar container, detected %s: %w", detected, archive.ErrNotArchive)
	case "rar4":
		if detected != archive.FormatRAR4 {
			return archive.FormatUnknown, fmt.Errorf("kindstream: expected rar4 container, detected %s: %w", detected, archive.ErrNotArchive)
		}
		return detected, nil
	case "rar5":
		if detected != archive.FormatRAR5 {
			return archive.FormatUnknown, fmt.Errorf("kindstream: expected rar5 container, detected %s: %w", detected, archive.ErrNotArchive)
		}
		return detected, nil
	case "7z", "cb7":
		if detected != archive.Format7z {
			return archive.FormatUnknown, fmt.Errorf("kindstream: expected 7z container, detected %s: %w", detected, archive.ErrNotArchive)
		}
		return detected, nil
	case "zip", "cbz", "epub":
		if detected != archive.FormatZIP {
			return archive.FormatUnknown, fmt.Errorf("kindstream: expected zip container, detected %s: %w", detected, archive.ErrNotArchive)
		}
		return detected, nil
	default:
		return archive.FormatUnknown, fmt.Errorf("%w: unsupported container format %q: %w", ErrMemberUndecodable, hint, archive.ErrUnsupported)
	}
}

func listContainerMembers(ctx context.Context, format archive.Format, vols []archive.Volume, password string) ([]archive.Member, []archive.ZIPEntry, error) {
	switch format {
	case archive.FormatRAR4, archive.FormatRAR5:
		parsed := make([]*archive.RARVolume, len(vols))
		opts := &archive.RAROptions{
			Context:  ctx,
			Password: password,
		}
		for i, v := range vols {
			rv, err := archive.ReadRARVolume(v.R, v.Size, opts)
			if err != nil {
				return nil, nil, fmt.Errorf("kindstream: read rar volume %d: %w", i, wrapArchiveUnstreamable(err))
			}
			parsed[i] = rv
		}
		members, err := archive.ComposeRAR(parsed)
		if err != nil {
			return nil, nil, wrapArchiveUnstreamable(err)
		}
		return members, nil, nil

	case archive.Format7z:
		mr := archive.NewMultiReader(vols)
		members, err := archive.List7zWithPassword(ctx, mr, mr.Size(), password)
		if err != nil {
			return nil, nil, wrapArchiveUnstreamable(err)
		}
		for i := range members {
			if len(members[i].Extents) > 0 {
				exts, err := archive.SplitExtents(vols, members[i].Extents)
				if err != nil {
					return nil, nil, err
				}
				members[i].Extents = exts
			}
		}
		return members, nil, nil

	case archive.FormatZIP:
		entries, err := archive.ReadZIPDirectory(vols)
		if err != nil {
			return nil, nil, wrapArchiveUnstreamable(err)
		}
		members := make([]archive.Member, 0, len(entries))
		files := entries[:0]
		for _, entry := range archive.FileEntries(entries) {
			members = append(members, entry.Member)
			files = append(files, entry)
		}
		return members, files, nil

	default:
		return nil, nil, archive.ErrNotArchive
	}
}

type cachedMediaSource struct {
	src       ByteSource
	name      string
	releaseID string
}

var (
	_ core.MediaSource     = (*cachedMediaSource)(nil)
	_ core.ContextReaderAt = (*cachedMediaSource)(nil)
)

func (c *cachedMediaSource) ReadAt(p []byte, off int64) (int, error) { return c.src.ReadAt(p, off) }
func (c *cachedMediaSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
	if cr, ok := c.src.(core.ContextReaderAt); ok {
		return cr.ReadAtContext(ctx, p, off)
	}
	return c.src.ReadAt(p, off)
}
func (c *cachedMediaSource) Size() int64       { return c.src.Size() }
func (c *cachedMediaSource) Name() string      { return c.name }
func (c *cachedMediaSource) ReleaseID() string { return c.releaseID }
func (c *cachedMediaSource) Close() error      { return c.src.Close() }

// extractCompressedZipMember decodes a single compressed member
// streamed from inside a provider's server-side ZIP archive into deps.Cache
// using adaptive sequential read-ahead, verifying unpacked size and CRC-32.
func extractCompressedZipMember(
	ctx context.Context,
	ms core.MediaSource,
	czs core.CompressedZipMemberSource,
	declaredMIME string,
	maxBytes int64,
	deps Deps,
) (core.MediaSource, error) {
	memberName, method, uncompSize, wantCRC := czs.CompressedZipMember()
	if !archive.ZIPMethodSupported(method) {
		return nil, fmt.Errorf("%w: zip member %q uses unsupported method %d", ErrMemberUndecodable, memberName, method)
	}
	if deps.Cache == nil {
		return nil, fmt.Errorf("%w: blobcache namespace required to extract compressed member %q", ErrMemberUndecodable, memberName)
	}
	limit := effectiveMemberMaxBytes(maxBytes, deps)
	if limit > 0 && uncompSize > limit {
		return nil, fmt.Errorf("%w: member %q unpacked size %d exceeds limit %d", ErrSizeLimitExceeded, memberName, uncompSize, limit)
	}
	record := extractionRecord{
		format: archive.FormatZIP,
		member: archive.Member{Name: memberName, Size: uncompSize},
		zip:    &archive.ZIPEntry{CompSize: ms.Size(), CRC32: wantCRC, MethodCode: method},
	}
	if err := checkMemberSize(record.member, maxBytes, expectedDigests{}); err != nil {
		return nil, err
	}
	extractKey := record.cacheKey(extractionOrigin{key: "provider-zip|" + ms.ReleaseID()}, deps.ItemIndex, expectedDigests{})

	ref, err := deps.Cache.SingleFlightPut(ctx, extractKey, func(ctx context.Context) (blobcache.Ref, error) {
		seq := newSeqBufferedReaderAt(ctx, ms, ms.Size())
		sec := io.NewSectionReader(seq, 0, ms.Size())
		rc, err := archive.OpenZIPDataReader(sec, memberName, method, uncompSize, wantCRC)
		if err != nil {
			return "", wrapExtractErr(err)
		}
		defer rc.Close()

		var reader io.Reader = rc
		if limit > 0 {
			reader = &limitEnforcingReader{r: rc, max: limit}
		}
		ref, err := deps.Cache.PutWithExpectedSHA256(ctx, extractKey, reader, uncompSize, "", declaredMIME)
		if err != nil {
			if errors.Is(err, blobcache.ErrTooLarge) {
				return "", fmt.Errorf("%w: %v", ErrSizeLimitExceeded, err)
			}
			return "", err
		}
		return ref, nil
	})
	if err != nil {
		return nil, err
	}
	cachedSrc, err := deps.Cache.Open(ref)
	if err != nil {
		return nil, err
	}
	if cachedSrc.Size() != uncompSize {
		_ = cachedSrc.Close()
		return nil, fmt.Errorf("archive member size changed: %w", archive.ErrCorrupt)
	}

	return &cachedMediaSource{
		src:       cachedSrc,
		name:      memberDisplayName(memberName),
		releaseID: ms.ReleaseID(),
	}, nil
}

func selectArchiveMember(members []archive.Member, entries []archive.ZIPEntry, wantName string, wantIndex *int) (archive.Member, int, error) {
	var nonDir []archive.Member
	for _, m := range archive.FileEntries(members) {
		nonDir = append(nonDir, m)
	}
	if len(nonDir) == 0 {
		return archive.Member{}, -1, fmt.Errorf("kindstream: archive contains no non-directory members: %w", archive.ErrCorrupt)
	}

	if wantName != "" {
		for ordinal, entry := range entries {
			if entry.RawName == wantName {
				return entry.Member, ordinal, nil
			}
		}
		for idx, m := range nonDir {
			if m.Name == wantName {
				return m, idx, nil
			}
		}
	}
	wantName = normalizeArchivePath(wantName)
	if wantName != "" {
		matchIdx := -1
		for idx, m := range nonDir {
			if normalizeArchivePath(m.Name) == wantName {
				if matchIdx >= 0 {
					return archive.Member{}, -1, fmt.Errorf("kindstream: archive member %q matches multiple files: %w", wantName, ErrPluginAnswer)
				}
				matchIdx = idx
			}
		}
		if matchIdx >= 0 {
			return nonDir[matchIdx], matchIdx, nil
		}
		// Fallback to a unique basename when no directory was specified.
		if !strings.Contains(wantName, "/") {
			for idx, m := range nonDir {
				if path.Base(normalizeArchivePath(m.Name)) == wantName {
					if matchIdx >= 0 {
						return archive.Member{}, -1, fmt.Errorf("kindstream: archive member %q matches multiple files: %w", wantName, ErrPluginAnswer)
					}
					matchIdx = idx
				}
			}
			if matchIdx >= 0 {
				return nonDir[matchIdx], matchIdx, nil
			}
		}
		return archive.Member{}, -1, fmt.Errorf("kindstream: archive member %q not found: %w", wantName, ErrPluginAnswer)
	}

	if wantIndex != nil {
		idx := *wantIndex
		if idx < 0 || idx >= len(nonDir) {
			return archive.Member{}, -1, fmt.Errorf("kindstream: archive memberIndex %d out of range [0,%d): %w", idx, len(nonDir), ErrPluginAnswer)
		}
		return nonDir[idx], idx, nil
	}

	for idx, m := range nonDir {
		if m.Size > 0 {
			return m, idx, nil
		}
	}
	return archive.Member{}, -1, fmt.Errorf("kindstream: archive contains no non-empty members: %w", core.ErrNoUsableFile)
}

// selectArchiveMemberForMIME extends selectArchiveMember for release archives:
// when no member name or index was given, it honors a structured TrackHint
// first (failing on ambiguity), else selects the best matching non-empty member
// for declaredMIME (highest MIME rank, then largest size) instead of blindly
// returning nonDir[0] (such as cover.jpg).
func selectArchiveMemberForMIME(members []archive.Member, entries []archive.ZIPEntry, wantName string, wantIndex *int, track *core.TrackHint, declaredMIME string) (archive.Member, int, error) {
	if wantName != "" || wantIndex != nil {
		m, idx, err := selectArchiveMember(members, entries, wantName, wantIndex)
		if err == nil || wantIndex != nil {
			return m, idx, err
		}
		var nonDir []archive.Member
		var names []string
		for _, mm := range archive.FileEntries(members) {
			nonDir = append(nonDir, mm)
			names = append(names, mm.Name)
		}
		if idx, ok, _ := nzb.MatchPathIndex(names, wantName); ok {
			return nonDir[idx], idx, nil
		}
		return archive.Member{}, -1, err
	}
	if track != nil && (track.Number > 0 || strings.TrimSpace(track.Title) != "") {
		var nonDir []archive.Member
		var names []string
		var ordinals []int
		for ordinal, mm := range archive.FileEntries(members) {
			if mm.Size > 0 {
				names = append(names, mm.Name)
				ordinals = append(ordinals, ordinal)
			}
			nonDir = append(nonDir, mm)
		}
		if len(nonDir) == 0 {
			return archive.Member{}, -1, fmt.Errorf("kindstream: archive contains no non-directory members: %w", core.ErrNoUsableFile)
		}
		nt := nzb.TrackHint{Disc: track.Disc, Number: track.Number, Title: strings.TrimSpace(track.Title)}
		idx, ok, ambig := nzb.MatchTrackIndex(names, nt, declaredMIME)
		if ambig {
			return archive.Member{}, -1, fmt.Errorf("kindstream: track hint (disc=%d number=%d title=%q) matched multiple members: %w", nt.Disc, nt.Number, nt.Title, core.ErrWrongContent)
		}
		if !ok {
			return archive.Member{}, -1, fmt.Errorf("kindstream: archive holds no track matching (disc=%d number=%d title=%q): %w: %w", nt.Disc, nt.Number, nt.Title, core.ErrNoUsableFile, core.ErrTrackNotInRelease)
		}
		ordinal := ordinals[idx]
		return nonDir[ordinal], ordinal, nil
	}
	if !nzb.IsNonVideoMIME(declaredMIME) {
		return selectArchiveMember(members, entries, "", nil)
	}
	var nonDir []archive.Member
	for _, m := range archive.FileEntries(members) {
		nonDir = append(nonDir, m)
	}
	if len(nonDir) == 0 {
		return archive.Member{}, -1, fmt.Errorf("kindstream: archive contains no non-directory members: %w", core.ErrNoUsableFile)
	}
	bestIdx := -1
	bestRank := 0
	for i, m := range nonDir {
		if m.Size <= 0 {
			continue
		}
		rank := nzb.NonVideoMatchRank(m.Name, declaredMIME)
		if rank == 0 {
			continue
		}
		if rank > bestRank || (rank == bestRank && (bestIdx < 0 || m.Size > nonDir[bestIdx].Size)) {
			bestIdx = i
			bestRank = rank
		}
	}
	if bestIdx < 0 {
		return archive.Member{}, -1, fmt.Errorf("kindstream: archive contains no usable %s member: %w", declaredMIME, core.ErrNoUsableFile)
	}
	return nonDir[bestIdx], bestIdx, nil
}

func normalizeArchivePath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, `\`, "/"))
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	return p
}

func memberDisplayName(p string) string {
	norm := normalizeArchivePath(p)
	base := path.Base(norm)
	if base == "" || base == "." || base == "/" {
		return "member"
	}
	return base
}

type containerMemberSource struct {
	r       *archive.MemberReader
	size    int64
	name    string
	mime    string
	closers []io.Closer
}

func (s *containerMemberSource) ReadAt(p []byte, off int64) (int, error) {
	return s.r.ReadAt(p, off)
}

func (s *containerMemberSource) Size() int64  { return s.size }
func (s *containerMemberSource) Name() string { return s.name }
func (s *containerMemberSource) MIME() string { return s.mime }

func (s *containerMemberSource) Close() error {
	var firstErr error
	for _, c := range s.closers {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.closers = nil
	return firstErr
}
