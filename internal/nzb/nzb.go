// Package nzb parses NZB documents: the XML index of a Usenet post that
// lists every file, its newsgroups and the message IDs of its segments
// (articles). Besides the raw structure it derives file names from
// subjects, classifies files (video, archive volumes, par2, extras), flags
// obfuscated names and groups archive volumes into ordered sets, which is
// what the stream engine needs to find the playable file of a release.
package nzb

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrInvalid is returned for documents that are not usable NZBs.
var ErrInvalid = errors.New("nzb: invalid document")

// ErrTooManyMissingPieces identifies a posting whose part table is too sparse.
var ErrTooManyMissingPieces = errors.New("The download has too many missing pieces")

// maxDocumentSize bounds what Parse will read (NZBs for 100 GB posts are
// tens of megabytes; anything far larger is not an NZB).
const maxDocumentSize = 256 << 20

// maxSegmentAlternates bounds the repost message-IDs kept per segment, so
// a hostile NZB repeating one number cannot make a miss try thousands.
const maxSegmentAlternates = 4

// maxSegmentNumber bounds a segment's part number. Consumers size per-part
// tables by the highest number (File.SegmentCount), so a hostile
// number="2000000000" must not become a multi-gigabyte allocation. 1<<20
// parts is about 700 GB at typical article sizes.
const maxSegmentNumber = 1 << 20

// NZB is a parsed document.
type NZB struct {
	// Meta holds <head><meta type="..."> values by lower-cased type.
	Meta map[string][]string
	// Files in document order. Files without any valid segment are dropped.
	Files []*File
	// SparseFiles records names rejected by the part-table density guard.
	SparseFiles []string `json:"-"`
}

// File is one posted file.
type File struct {
	Index   int // position in NZB.Files
	Poster  string
	Date    time.Time
	Subject string
	Groups  []string
	// Segments sorted by Number, de-duplicated: the first occurrence of a
	// number wins, later message-IDs for it become its Alternates.
	Segments []Segment

	// Name is the active file name: initially derived from Subject, and
	// potentially updated later from PAR2 or yEnc probing.
	Name string
	// SubjectName is the original name derived from Subject before any
	// PAR2/yEnc rename or re-encoding, preserved across Subset/SubsetMeta.
	SubjectName string
	// Obfuscated reports that Name looks random (hashes, missing extension),
	// so it says nothing about the content.
	Obfuscated bool
	// Info classifies Name.
	Info FileInfo
	// RepairOnly marks a recovery volume retained as auxiliary data in a selection.
	RepairOnly bool
	// SubjectIndex / SubjectCount are the "[03/50]" file counter in the
	// subject, 0 when absent. Useful to order obfuscated volumes.
	SubjectIndex int
	SubjectCount int
	// ExpectedSegments is the part count after checking the subject against the NZB.
	ExpectedSegments int
	// Duplicates counts repeated segment numbers folded into an earlier
	// segment (as Alternates when the message-ID differs).
	Duplicates int
}

// Segment is one article of a file.
type Segment struct {
	Number    int    // 1-based part number
	Bytes     int64  // article size as listed in the NZB (encoded, approximate)
	MessageID string // without angle brackets
	// Alternates are message-IDs of reposts ("fills") of this same part,
	// in NZB order, to try when MessageID is missing everywhere. A repost
	// carries the same yEnc part, so its bytes must land on the same range.
	Alternates []string
}

// Bytes is the sum of the listed segment sizes. It is the encoded article
// size, a few percent larger than the decoded file; use it for comparisons.
func (f *File) Bytes() int64 {
	var n int64
	for _, s := range f.Segments {
		n = addListedBytes(n, s.Bytes)
	}
	return n
}

func addListedBytes(total, size int64) int64 {
	size = max(0, size)
	return total + min(size, math.MaxInt64-total)
}

// OriginalName returns the original subject-derived file name before any
// PAR2/yEnc rename or re-encoding.
func (f *File) OriginalName() string {
	if f == nil {
		return ""
	}
	if f.SubjectName != "" {
		return f.SubjectName
	}
	return NameFromSubject(f.Subject)
}

// RepairClosingQuoteName refreshes persisted names derived by the old parser
// from a subject with a lone closing quote. A separately learned name is kept.
func (f *File) RepairClosingQuoteName() {
	if f.SubjectName == "" || strings.Count(f.Subject, `"`) != 1 {
		return
	}
	name := NameFromSubject(f.Subject)
	if name == f.SubjectName || f.SubjectName != nameFromSubject(f.Subject, false) {
		return
	}
	if f.Name == f.SubjectName {
		f.Name = name
		f.Info = Classify(name)
		f.Obfuscated = IsObfuscated(name)
	}
	f.SubjectName = name
}

// StableName returns a stable selection/listing name for f that does not flip
// between a readable subject-derived name and a probed PAR2/yEnc name:
// non-obfuscated files keep their original subject-derived name, while
// obfuscated files prefer a learned name when known.
func (f *File) StableName() string {
	if f == nil {
		return ""
	}
	orig := f.OriginalName()
	if orig != "" && !IsObfuscated(orig) {
		return orig
	}
	if f.Name != "" {
		return f.Name
	}
	return orig
}

// EstimatedDecodedBytes estimates the decoded payload length from the listed
// yEnc-encoded segment byte sizes, removing the ~3.1% yEnc escaping and CRLF
// expansion (1.5625% byte-escaping + 1.5625% line breaks). Callers that rely
// on this estimate must treat it as approximate rather than exact.
func (f *File) EstimatedDecodedBytes() int64 {
	n := f.Bytes()
	if n <= 0 {
		return 0
	}
	return n - (n/1031)*31 - (n%1031)*31/1031
}

// SegmentCount is the number of part slots the file has: the highest
// segment number seen or announced by the subject.
func (f *File) SegmentCount() int {
	n := f.ExpectedSegments
	if len(f.Segments) > 0 && f.Segments[len(f.Segments)-1].Number > n {
		n = f.Segments[len(f.Segments)-1].Number
	}
	return n
}

// Missing returns the segment numbers in 1..SegmentCount() that the NZB
// does not list.
func (f *File) Missing() []int {
	total := f.SegmentCount()
	var out []int
	next := 1
	for _, s := range f.Segments {
		for ; next < s.Number && next <= total; next++ {
			out = append(out, next)
		}
		if s.Number >= next {
			next = s.Number + 1
		}
	}
	for ; next <= total; next++ {
		out = append(out, next)
	}
	return out
}

// Password returns the first <meta type="password"> value, if any.
func (n *NZB) Password() string {
	for _, k := range []string{"password", "pass", "pwd"} {
		for _, v := range n.Meta[k] {
			if v = strings.TrimSpace(v); v != "" {
				return v
			}
		}
	}
	return ""
}

// MetaValue returns the first meta value of a type ("title", "name", ...).
func (n *NZB) MetaValue(typ string) string {
	if vs := n.Meta[strings.ToLower(typ)]; len(vs) > 0 {
		return strings.TrimSpace(vs[0])
	}
	return ""
}

// TotalBytes sums every file's listed size.
func (n *NZB) TotalBytes() int64 {
	var t int64
	for _, f := range n.Files {
		t = addListedBytes(t, f.Bytes())
	}
	return t
}

// xml structures. Tags carry no namespace, so they match both the
// newzbin-namespaced and the bare form.
type xmlNZB struct {
	Head  xmlHead   `xml:"head"`
	Files []xmlFile `xml:"file"`
}

type xmlHead struct {
	Meta []xmlMeta `xml:"meta"`
}

type xmlMeta struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

type xmlFile struct {
	Poster     string       `xml:"poster,attr"`
	Date       string       `xml:"date,attr"`
	Subject    string       `xml:"subject,attr"`
	RepairOnly string       `xml:"ether-repair-only,attr"`
	Groups     []string     `xml:"groups>group"`
	Segments   []xmlSegment `xml:"segments>segment"`
}

type xmlSegment struct {
	Bytes  string `xml:"bytes,attr"`
	Number string `xml:"number,attr"`
	ID     string `xml:",chardata"`
}

// UnmarshalXML takes the two string attributes directly from the token.
// Keep the decoder's character data, entity and child-element handling.
func (s *xmlSegment) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	for _, a := range start.Attr {
		switch a.Name.Local {
		case "number":
			s.Number = a.Value
		case "bytes":
			s.Bytes = a.Value
		}
	}
	return d.DecodeElement(&s.ID, &start)
}

// Parse parses an NZB document.
func Parse(data []byte) (*NZB, error) {
	return ParseReader(bytes.NewReader(data))
}

// ParseReader parses an NZB document from r.
func ParseReader(r io.Reader) (*NZB, error) {
	return parse(r, false)
}

// ParseKeepingSparse parses data like Parse but keeps the files whose part
// tables are too sparse to play (listed in SparseFiles), so a rejected
// document can be retained. Never plan or open playback from its result.
func ParseKeepingSparse(data []byte) (*NZB, error) {
	return parse(bytes.NewReader(data), true)
}

func parse(r io.Reader, keepSparse bool) (*NZB, error) {
	dec := xml.NewDecoder(io.LimitReader(r, maxDocumentSize))
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	dec.CharsetReader = charsetReader
	var doc xmlNZB
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	out := &NZB{Meta: map[string][]string{}}
	for _, m := range doc.Head.Meta {
		t := strings.ToLower(strings.TrimSpace(m.Type))
		if t == "" {
			continue
		}
		out.Meta[t] = append(out.Meta[t], strings.TrimSpace(m.Value))
	}
	for _, xf := range doc.Files {
		f, corrected, sparse := buildFile(xf, keepSparse)
		if sparse {
			out.SparseFiles = append(out.SparseFiles, NameFromSubject(xf.Subject))
		}
		if f == nil {
			continue
		}
		out.Files = append(out.Files, f)
		if corrected {
			out.Meta[MetaCorrectedSegmentNumbers] = []string{"1"}
		}
	}
	out.NormalizeSubjectCounts()
	kept := out.Files[:0]
	for _, f := range out.Files {
		// Reject a subject claiming far more parts than the file lists, before any consumer
		// sizes a per-part table from it (checked once the counts above are settled).
		if f.ExpectedSegments > len(f.Segments)*2+10 {
			out.SparseFiles = append(out.SparseFiles, f.Name)
			if !keepSparse {
				continue
			}
		}
		f.Index = len(kept)
		kept = append(kept, f)
	}
	clear(out.Files[len(kept):])
	out.Files = kept
	if len(out.Files) == 0 {
		if len(out.SparseFiles) > 0 {
			return nil, fmt.Errorf("%w: %w", ErrTooManyMissingPieces, ErrInvalid)
		}
		return nil, fmt.Errorf("%w: no files with segments", ErrInvalid)
	}
	if raw := out.MetaValue(MetaSubjectNames); raw != "" {
		var origNames map[int]string
		if err := json.Unmarshal([]byte(raw), &origNames); err == nil {
			for idx, name := range origNames {
				if idx >= 0 && idx < len(out.Files) {
					if trimmed := strings.TrimSpace(name); trimmed != "" {
						out.Files[idx].SubjectName = trimmed
					}
				}
			}
		}
	}
	MergeReposts(out.Files, RepostRepresentatives(out.Files))
	return out, nil
}

func buildFile(xf xmlFile, keepSparse bool) (file *File, correctedNumbers, sparse bool) {
	f := &File{
		Poster:  strings.TrimSpace(xf.Poster),
		Subject: strings.TrimSpace(xf.Subject),
	}
	if sec, err := strconv.ParseInt(strings.TrimSpace(xf.Date), 10, 64); err == nil && sec > 0 {
		f.Date = time.Unix(sec, 0).UTC()
	}
	seenGroup := map[string]bool{}
	for _, g := range xf.Groups {
		g = strings.TrimSpace(g)
		if g != "" && !seenGroup[g] {
			seenGroup[g] = true
			f.Groups = append(f.Groups, g)
		}
	}
	segs := make([]Segment, 0, len(xf.Segments))
	// Keep omitted numbers separate until the explicit neighbors can establish
	// the numbering base. Positions are in XML order, including skipped IDs.
	type omittedPart struct{ segment, position int }
	var omitted []omittedPart
	previousPosition, previousNumber := -1, 0
	hasZero := false
	corrected := false
	fillOmitted := func(nextPosition, nextNumber int) {
		// For an interior run, its explicit neighbors can locate the missing
		// numbers even if earlier repost entries shifted the XML positions.
		first := omitted[0].position
		switch {
		case !hasZero:
			first = -1
		case previousPosition >= 0 && nextPosition >= 0:
			if previousNumber < 0 || nextNumber-previousNumber != len(omitted)+1 {
				first = -1
			} else {
				first = previousNumber + 1
			}
		case previousPosition < 0 || previousNumber != previousPosition:
			first = -1
		}
		if first >= 0 {
			for i, part := range omitted {
				number := first + i
				if nextPosition < 0 {
					number = part.position
				}
				if segs[part.segment].Number != number {
					segs[part.segment].Number = number
					corrected = true
				}
			}
		}
		omitted = omitted[:0]
	}
	for i, xs := range xf.Segments {
		id := strings.TrimSpace(xs.ID)
		id = strings.TrimPrefix(id, "<")
		id = strings.TrimSuffix(id, ">")
		if id == "" {
			continue
		}
		num, err := strconv.Atoi(strings.TrimSpace(xs.Number))
		if err != nil {
			omitted = append(omitted, omittedPart{segment: len(segs), position: i})
			num = i + 1
		} else {
			if num < -maxSegmentNumber || num > maxSegmentNumber {
				continue
			}
			if num == 0 {
				hasZero = true
			}
			if len(omitted) > 0 {
				fillOmitted(i, num)
			}
			previousPosition, previousNumber = i, num
		}
		b, _ := strconv.ParseInt(strings.TrimSpace(xs.Bytes), 10, 64)
		// A valid file's maximum number of segments must fit in int64.
		b = min(max(b, 0), math.MaxInt64/maxSegmentNumber)
		segs = append(segs, Segment{Number: num, Bytes: b, MessageID: id})
	}
	if len(omitted) > 0 {
		fillOmitted(-1, 0)
	}
	if len(segs) == 0 {
		return nil, false, false
	}
	sort.SliceStable(segs, func(i, j int) bool { return segs[i].Number < segs[j].Number })
	// A few posters number from 0; shift so parts are 1-based like yEnc.
	if segs[0].Number <= 0 {
		shift := 1 - segs[0].Number
		for i := range segs {
			segs[i].Number += shift
		}
	}
	dedup := segs[:0]
	for _, s := range segs {
		if s.Number > maxSegmentNumber {
			break // sorted: every later number is out of range too
		}
		if len(dedup) > 0 && dedup[len(dedup)-1].Number == s.Number {
			f.Duplicates++
			dedup[len(dedup)-1].addAlternate(s.MessageID)
			continue
		}
		dedup = append(dedup, s)
	}
	// Reject wildly sparse indexes before any consumer sizes a per-part table.
	// A small allowance preserves ordinary incomplete posts without permitting
	// a single listed article to claim a million missing parts.
	if len(dedup) == 0 || dedup[len(dedup)-1].Number > len(dedup)*2+10 {
		if len(dedup) == 0 || !keepSparse {
			return nil, false, true
		}
		sparse = true
	}
	f.Segments = dedup

	f.Name = NameFromSubject(f.Subject)
	f.SubjectName = f.Name
	f.SubjectIndex, f.SubjectCount = subjectFileCounter(f.Subject)
	f.ExpectedSegments = subjectSegmentCount(f.Subject)
	f.Info = Classify(f.Name)
	f.RepairOnly = xf.RepairOnly == "1" && f.Info.Kind == KindPar2 && IsPar2Volume(f.Name)
	f.Obfuscated = IsObfuscated(f.Name)
	return f, corrected, sparse
}

// MetaCorrectedSegmentNumbers separates cache slots from the old mixed-base
// interpretation of omitted NZB segment numbers.
const MetaCorrectedSegmentNumbers = "ether-corrected-segment-numbers"

// MetaCorrectedPartCounts marks an NZB whose slot numbering can differ from
// that of the original subject counts. Subsets preserve it for cache readers.
const MetaCorrectedPartCounts = "ether-corrected-part-counts"

// NormalizeSubjectCounts discounts inconsistent subject totals. It also
// accepts the parsed files from older vault records, preserving their indexes.
func (n *NZB) NormalizeSubjectCounts() {
	if !slices.ContainsFunc(n.Files, func(f *File) bool { return f.ExpectedSegments > len(f.Segments) }) {
		return
	}
	correct := func(f *File) {
		f.ExpectedSegments = len(f.Segments)
		if n.Meta == nil {
			n.Meta = make(map[string][]string)
		}
		n.Meta[MetaCorrectedPartCounts] = []string{"1"}
	}

	type volumeShape struct {
		set    setKey
		poster string
		parts  int
		unit   int64
	}
	groups := make(map[volumeShape]map[int]*File)
	for _, f := range n.Files {
		if !f.Info.Kind.IsArchive() || f.Info.SetName == "" || len(f.Segments) < 2 ||
			f.ExpectedSegments <= len(f.Segments) {
			continue
		}
		unit, last := listedPartSizes(f)
		if unit <= 0 || last != unit {
			continue
		}
		key := volumeShape{setKey{f.Info.Kind, f.Info.SetName, f.Info.NewStyle}, f.Poster, len(f.Segments), unit}
		volumes := groups[key]
		if volumes == nil {
			volumes = make(map[int]*File)
			groups[key] = volumes
		}
		if _, seen := volumes[f.Info.Volume]; seen {
			volumes[f.Info.Volume] = nil // a repost cannot corroborate this volume
		} else {
			volumes[f.Info.Volume] = f
		}
	}

	// A single PAR2 article has no preceding part for comparison. Use a
	// full part size only from a corroborated archive posted by the same
	// uploader, and only when those sizes agree.
	posterUnits := make(map[string]int64)
	for shape, volumes := range groups {
		for i, first := range volumes {
			if first == nil || volumes[i-1] != nil {
				continue
			}
			// Compare consecutive distinct volumes with the same listed shape.
			end := i + 1
			disagree := false
			for next := volumes[end]; next != nil; next = volumes[end] {
				disagree = disagree || next.ExpectedSegments != first.ExpectedSegments
				end++
			}
			if !disagree {
				continue
			}
			for volume := i; volume < end; volume++ {
				correct(volumes[volume])
			}
			unit, seen := posterUnits[shape.poster]
			if !seen {
				posterUnits[shape.poster] = shape.unit
			} else if unit != shape.unit {
				posterUnits[shape.poster] = 0
			}
		}
	}

	for _, f := range n.Files {
		if f.ExpectedSegments <= len(f.Segments) {
			continue
		}
		unit, last := listedPartSizes(f)
		if len(f.Segments) == 1 && f.Info.Kind == KindPar2 && f.Poster != "" {
			unit = posterUnits[f.Poster]
		}
		// Article sizes are estimates. Require a material difference, and
		// compare with this file's uniform prefix whenever one is available.
		if last > 0 && last < unit-unit/10 {
			correct(f)
		}
	}
}

// listedPartSizes returns a uniform, positive prefix size and the last size
// for a gap-free listing. A single part has no prefix size.
func listedPartSizes(f *File) (unit, last int64) {
	if len(f.Segments) == 0 {
		return 0, 0
	}
	if len(f.Segments) == 1 && f.Segments[0].Number == 1 {
		return 0, f.Segments[0].Bytes
	}
	unit = f.Segments[0].Bytes
	for i, s := range f.Segments {
		if s.Number != i+1 || (i < len(f.Segments)-1 && s.Bytes != unit) {
			return 0, 0
		}
	}
	return unit, f.Segments[len(f.Segments)-1].Bytes
}

// addAlternate keeps id as a fallback for s unless it is already known.
func (s *Segment) addAlternate(id string) {
	if id == s.MessageID || len(s.Alternates) >= maxSegmentAlternates || slices.Contains(s.Alternates, id) {
		return
	}
	s.Alternates = append(s.Alternates, id)
}

// RepostRepresentatives maps each file position to the first listing with
// the same readable name and exact listed slot layout. These groups provide
// playback fallbacks; the layout alone is not proof of content identity.
func RepostRepresentatives(files []*File) []int {
	type key struct {
		name string
		hash uint64
	}
	type partLayout struct {
		number int
		bytes  int64
	}
	seed := maphash.MakeSeed()
	groups := make(map[key][]int)
	reps := make([]int, len(files))
	for i, f := range files {
		reps[i] = i
		if f.Name == "" || f.Obfuscated || len(f.Segments) == 0 ||
			slices.ContainsFunc(f.Segments, func(s Segment) bool { return s.Bytes <= 0 }) {
			continue
		}
		var hash maphash.Hash
		hash.SetSeed(seed)
		maphash.WriteComparable(&hash, f.SegmentCount())
		for _, s := range f.Segments {
			maphash.WriteComparable(&hash, partLayout{s.Number, s.Bytes})
		}
		k := key{strings.ToLower(f.Name), hash.Sum64()}
		for _, rep := range groups[k] {
			if sameLayout(files[rep], f) {
				reps[i] = rep
				break
			}
		}
		if reps[i] == i {
			groups[k] = append(groups[k], i)
		}
	}
	return reps
}

// MergeReposts adds each later listing's IDs to the representative's slots.
// All files stay listed at their original indexes. Copy slot data before
// changing it because vault records can share the parsed segment slices.
func MergeReposts(files []*File, reps []int) {
	copied := make(map[int]bool)
	for i, rep := range reps {
		if i == rep {
			continue
		}
		orig, f := files[rep], files[i]
		if !copied[rep] {
			orig.Segments = slices.Clone(orig.Segments)
			for j := range orig.Segments {
				orig.Segments[j].Alternates = slices.Clone(orig.Segments[j].Alternates)
			}
			copied[rep] = true
		}
		for j := range orig.Segments {
			orig.Segments[j].addAlternate(f.Segments[j].MessageID)
			for _, id := range f.Segments[j].Alternates {
				orig.Segments[j].addAlternate(id)
			}
		}
	}
}

func sameLayout(a, b *File) bool {
	if len(a.Segments) != len(b.Segments) || a.SegmentCount() != b.SegmentCount() {
		return false
	}
	for i := range a.Segments {
		if a.Segments[i].Number != b.Segments[i].Number || a.Segments[i].Bytes != b.Segments[i].Bytes || a.Segments[i].Bytes <= 0 {
			return false
		}
	}
	return true
}

// charsetReader handles the encodings NZBs declare in practice.
func charsetReader(label string, input io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "utf-8", "utf8", "us-ascii", "ascii", "":
		return input, nil
	case "utf-16", "utf-16le", "utf-16be", "unicode":
		// Downloads are transcoded from UTF-16 to UTF-8 when fetched
		// (newznab.unwrapNZB); the declaration keeps its original label.
		return input, nil
	case "iso-8859-1", "iso8859-1", "latin1", "latin-1", "iso-8859-15", "windows-1252", "cp1252":
		b, err := io.ReadAll(input)
		if err != nil {
			return nil, err
		}
		if utf8.Valid(b) {
			// Mislabelled UTF-8 is common; keep it.
			return bytes.NewReader(b), nil
		}
		var sb strings.Builder
		sb.Grow(len(b) + len(b)/8)
		for _, c := range b {
			sb.WriteRune(rune(c))
		}
		return strings.NewReader(sb.String()), nil
	default:
		return nil, fmt.Errorf("unsupported charset %q", label)
	}
}
