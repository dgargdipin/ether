package stream

import (
	"context"
	"crypto/md5"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/par2"
)

var bluRayStreamFile = regexp.MustCompile(`^[0-9]{5}\.M2TS$`)

// Some NZB indexers flatten the subject filenames while the PAR2 descriptions
// preserve the authored directory. Only load the index for a plausible flat
// Blu-ray layout, before movie filename matching rejects its numbered streams.
func (b *builder) recoverFlatBluRay(ctx context.Context, candidates []candidate) {
	post := make(map[string][]*postedFile)
	for _, pf := range b.rel.files {
		name := strings.ToUpper(pf.discMemberName())
		if fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, `/\`) {
			post[name] = append(post[name], pf)
		}
	}
	if len(post["INDEX.BDMV"]) == 0 || len(post["MOVIEOBJECT.BDMV"]) == 0 {
		return
	}
	var streams []*postedFile
	for _, c := range candidates {
		if c.kind == nzb.KindVideo && len(c.files) == 1 && bluRayStreamFile.MatchString(strings.ToUpper(c.files[0].Name())) {
			streams = append(streams, c.files[0])
		}
	}
	if len(streams) == 0 {
		return
	}
	set := b.rel.par2Ready()
	if set == nil {
		set = b.rel.loadPar2(ctx, b.prio, b.fo, b.rel.par2IndexFile())
	}
	if set == nil {
		return
	}
	folder, files := flatBluRayFolder(b, post, set)
	if files["BDMV/INDEX.BDMV"] == nil || files["BDMV/MOVIEOBJECT.BDMV"] == nil {
		return
	}
	indexed := make(map[*postedFile]string)
	for _, pf := range streams {
		base := strings.ToUpper(pf.Name())
		member := "BDMV/STREAM/" + base
		if len(post[base]) == 1 && files[member] != nil {
			indexed[pf] = member
		}
	}
	b.flatBluRay, b.flatBluRayStreams = folder, indexed
}

func flatBluRayFolder(b *builder, post map[string][]*postedFile, set *par2.Set) (*discFolder, map[string]*par2.File) {
	if len(set.Files) > 8192 {
		return nil, nil
	}
	files := make(map[string]*par2.File)
	descriptions := make(map[string][]*par2.File)
	folder := &discFolder{display: make(map[string]string)}
	var discRoot string
	rootKnown := false
	for _, f := range set.Files {
		display := strings.ReplaceAll(f.Name, `\`, "/")
		logical := strings.ToUpper(display)
		if !fs.ValidPath(logical) {
			continue
		}
		root, member := discPath(logical)
		if strings.HasPrefix(member, "BDMV/") {
			if rootKnown && root != discRoot {
				return nil, nil // basename matching cannot distinguish disc roots
			}
			discRoot, rootKnown = root, true
		} else if strings.HasPrefix(logical, "CERTIFICATE/") {
			member = logical
		} else {
			continue
		}
		base := path.Base(member)
		if count := len(post[base]); count == 0 || count > 8 {
			continue
		}
		if existing := files[member]; existing != nil {
			if existing.Length != f.Length || existing.MD5 != f.MD5 {
				return nil, nil // conflicting authored paths
			}
			continue
		}
		files[member] = f
		descriptions[base] = append(descriptions[base], f)
		folder.names = append(folder.names, member)
		folder.display[member] = discDisplayName(display, member)
	}
	r, e, priority, fetch := b.rel, b.e, b.prio, b.fo
	folder.open = func(ctx context.Context, name string) (*plan, error) {
		f := files[name]
		if f == nil {
			return nil, fs.ErrNotExist
		}
		memberBuilder := builder{rel: r, e: e, prio: priority, fo: fetch}
		base := path.Base(name)
		posted := post[base]
		if len(posted) == 1 && len(descriptions[base]) == 1 {
			return memberBuilder.planPlainRaw(ctx, posted[0])
		}
		// Original and BACKUP members can have the same name. Match the
		// requested description by length and prefix before exposing bytes.
		for _, pf := range posted {
			head, err := e.segmentRaw(ctx, r, pf, 0, priority, fetch)
			if err != nil || head.begin != 0 || !pf.SizeKnown() || pf.Size() != f.Length {
				continue
			}
			if sum, ok := par2.Hash16k(head.data, f.Length); !ok || sum != f.MD5_16k {
				continue
			}
			if int64(len(head.data)) == f.Length {
				if md5.Sum(head.data) != f.MD5 {
					continue
				}
			} else if slices.ContainsFunc(descriptions[base], func(other *par2.File) bool {
				return other.Length == f.Length && other.MD5_16k == f.MD5_16k && other.MD5 != f.MD5
			}) {
				continue
			}
			return memberBuilder.planPlainRaw(ctx, pf)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fs.ErrNotExist
	}
	return folder, files
}
