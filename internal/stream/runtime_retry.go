package stream

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/nzb"
)

// NZBWithoutStream excludes the posted file or archive set behind this stream
// from the next selection. Keeping all files in the descriptor preserves their
// segment cache slots and any PAR2 or archive metadata.
func (s *source) NZBWithoutStream(data []byte) ([]byte, bool) {
	if s.plan.disc != nil || s.plan.rawNonVideo {
		return nil, false
	}
	var doc *nzb.NZB
	if len(data) == 0 {
		s.rel.infoMu.RLock()
		defer s.rel.infoMu.RUnlock()
		doc = s.rel.doc
	} else {
		var err error
		doc, err = nzb.Parse(data)
		if err != nil {
			return nil, false
		}
	}
	if _, ok := doc.NonVideoHint(); ok {
		return nil, false
	}
	skipped := strings.Fields(doc.MetaValue(nzb.MetaRuntimeExcluded))
	var newlySkipped []string
	for _, pf := range s.plan.vols {
		if id := firstArticle(pf.file); id != "" && !slices.Contains(skipped, id) {
			skipped = append(skipped, id)
			newlySkipped = append(newlySkipped, id)
		}
	}
	if len(newlySkipped) == 0 {
		return nil, false
	}
	var removed, remaining bool
	for _, f := range doc.Files {
		id := firstArticle(f)
		if slices.Contains(newlySkipped, id) {
			removed = true
		}
		if !slices.Contains(skipped, id) && !f.Info.Sample && !f.Info.Extra &&
			(f.Info.Kind == nzb.KindVideo || f.Info.Kind == nzb.KindUnknown || f.Info.Kind.IsArchive()) {
			remaining = true
		}
	}
	if !removed || !remaining {
		return nil, false
	}
	return doc.SubsetMeta(func(*nzb.File) bool { return true }, map[string]string{
		nzb.MetaRuntimeExcluded: strings.Join(skipped, " "),
	})
}

func (b *builder) runtimeExcluded(files []*postedFile) bool {
	skipped := strings.Fields(b.rel.doc.MetaValue(nzb.MetaRuntimeExcluded))
	for _, pf := range files {
		if slices.Contains(skipped, firstArticle(pf.file)) {
			return true
		}
	}
	return false
}

func firstArticle(f *nzb.File) string {
	if len(f.Segments) > 0 {
		return f.Segments[0].MessageID
	}
	return ""
}
