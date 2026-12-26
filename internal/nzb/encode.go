package nzb

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// Subset returns the NZB restricted to the files keep accepts, keeping the
// document metadata (such as the password). Parsing the result gives the same
// file names, segments and repost alternates as the originals. ok is false
// when no file is kept.
func (n *NZB) Subset(keep func(*File) bool) (data []byte, ok bool) {
	return n.SubsetMeta(keep, nil)
}

// SubsetMeta is Subset with extra <meta> values added (type -> value). The
// extra values make the subset a different document, with its own digest.
func (n *NZB) SubsetMeta(keep func(*File) bool, extra map[string]string) (data []byte, ok bool) {
	var files []*File
	for _, f := range n.Files {
		if keep(f) {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return nil, false
	}
	subjects := make([]string, len(files))
	var subjectNames map[int]string
	for i, f := range files {
		subj := subjectFor(f)
		subjects[i] = subj
		if orig := f.OriginalName(); orig != "" && NameFromSubject(subj) != orig {
			if subjectNames == nil {
				subjectNames = make(map[int]string)
			}
			subjectNames[i] = orig
		}
	}
	metaExtra := extra
	if len(subjectNames) > 0 {
		if encoded, err := json.Marshal(subjectNames); err == nil {
			metaExtra = maps.Clone(extra)
			if metaExtra == nil {
				metaExtra = make(map[string]string, 1)
			}
			metaExtra[MetaSubjectNames] = string(encoded)
		}
	}
	var keptMetaKeys []string
	for _, typ := range slices.Sorted(maps.Keys(n.Meta)) {
		if typ == MetaSubjectNames {
			continue
		}
		if _, replaced := metaExtra[typ]; replaced {
			continue
		}
		keptMetaKeys = append(keptMetaKeys, typ)
	}
	// Estimate the segment output with typical article sizes and up
	// to seven digits for a part number. Escaping may grow it further.
	var capacity int64
	for _, f := range files {
		for _, s := range f.Segments {
			capacity += int64(len(`<segment bytes="800000" number="1000000"></segment>`) + len(s.MessageID))
		}
	}
	var b bytes.Buffer
	b.Grow(int(min(capacity, maxDocumentSize)))
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<nzb xmlns=\"http://www.newzbin.com/DTD/2003/nzb\">\n")
	if len(keptMetaKeys) > 0 || len(metaExtra) > 0 {
		b.WriteString("<head>\n")
		// Sorted, so one input always gives the same bytes: the stream
		// engine keys release state, plans and cached segments by the
		// digest of the document.
		for _, typ := range keptMetaKeys {
			for _, v := range n.Meta[typ] {
				b.WriteString(`<meta type="` + escAttr(typ) + `">` + escText(v) + "</meta>\n")
			}
		}
		for _, typ := range slices.Sorted(maps.Keys(metaExtra)) {
			b.WriteString(`<meta type="` + escAttr(typ) + `">` + escText(metaExtra[typ]) + "</meta>\n")
		}
		b.WriteString("</head>\n")
	}
	for i, f := range files {
		b.WriteString(`<file poster="` + escAttr(f.Poster) + `" subject="` + escAttr(subjects[i]) + `"`)
		if f.RepairOnly {
			b.WriteString(` ether-repair-only="1"`)
		}
		if !f.Date.IsZero() {
			b.WriteString(` date="` + strconv.FormatInt(f.Date.Unix(), 10) + `"`)
		}
		b.WriteString(">\n<groups>")
		for _, g := range f.Groups {
			b.WriteString("<group>" + escText(g) + "</group>")
		}
		b.WriteString("</groups>\n<segments>")
		for _, s := range f.Segments {
			writeSegment(&b, s.Number, s.Bytes, s.MessageID)
			for _, id := range s.Alternates {
				writeSegment(&b, s.Number, s.Bytes, id)
			}
		}
		b.WriteString("</segments>\n</file>\n")
	}
	b.WriteString("</nzb>\n")
	return b.Bytes(), true
}

func writeSegment(b *bytes.Buffer, number int, size int64, id string) {
	b.WriteString(`<segment bytes="`)
	b.Write(strconv.AppendInt(b.AvailableBuffer(), size, 10))
	b.WriteString(`" number="`)
	b.Write(strconv.AppendInt(b.AvailableBuffer(), int64(number), 10))
	b.WriteString(`">`)
	writeMessageID(b, id)
	b.WriteString("</segment>")
}

// Message IDs are usually plain ASCII. Leave XML specials, controls
// and non-ASCII bytes (including invalid UTF-8) to the standard escaper.
func writeMessageID(b *bytes.Buffer, id string) {
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c < ' ' || c >= 0x80 || c == '"' || c == '\'' || c == '&' || c == '<' || c == '>' {
			_ = xml.EscapeText(b, []byte(id))
			return
		}
	}
	b.WriteString(id)
}

func escText(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func escAttr(s string) string { return escText(s) }

// subjectFor is the subject to write for f. A name resolved after parsing
// (from PAR2 or a yEnc header) is written into the subject, so parsing the
// subset gives that name without the original probing.
func subjectFor(f *File) string {
	if f.Name == "" || f.Name == NameFromSubject(f.Subject) {
		if loc := reSegCounter.FindStringSubmatchIndex(f.Subject); loc != nil &&
			f.ExpectedSegments > 0 && f.ExpectedSegments < subjectSegmentCount(f.Subject) {
			return f.Subject[:loc[4]] + strconv.Itoa(f.ExpectedSegments) + f.Subject[loc[5]:]
		}
		return f.Subject
	}
	subject := `"` + f.Name + `" yEnc (1/` + strconv.Itoa(f.SegmentCount()) + `)`
	if f.SubjectCount > 0 {
		subject = "[" + strconv.Itoa(f.SubjectIndex) + "/" + strconv.Itoa(f.SubjectCount) + "] " + subject
	}
	return subject
}
