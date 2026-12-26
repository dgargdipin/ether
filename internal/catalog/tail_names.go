package catalog

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// The export carries each title's original name. The names file from an
// older mirror can supply display names, dates and posters for titles beyond
// the catalogue. Current mirror rows take precedence during an index build.
//
// File: <dir>/tail-names.json.gz, gzip JSON lines sorted by key:
//
//	{"k":1000000000000078,"t":"Blade Runner","d":"1982-06-25","p":"/x.jpg"}
//	{"k":...,"n":1}   flags: 1 no poster, 2 no date

const tailNamesFile = "tail-names.json.gz"

const (
	namesPosterNone uint8 = 1 << iota
	namesUndated
)

// tailNames is the names file in memory, sorted by key.
type tailNames struct {
	keys       []int64
	titleAt    []uint32
	titleBlob  string
	posterAt   []uint32
	posterBlob string
	released   []int32 // dayNumber; 0 not known
	flags      []uint8
}

type nameRec struct {
	title, poster string
	released      int32
	year          int
	flags         uint8
}

func (n *tailNames) len() int {
	if n == nil {
		return 0
	}
	return len(n.keys)
}

func (n *tailNames) lookup(key core.RatingKey) (nameRec, bool) {
	if n == nil {
		return nameRec{}, false
	}
	i, ok := slices.BinarySearch(n.keys, int64(key))
	if !ok {
		return nameRec{}, false
	}
	r := nameRec{title: blobAt(n.titleBlob, n.titleAt, i), poster: blobAt(n.posterBlob, n.posterAt, i), released: n.released[i], flags: n.flags[i]}
	if r.released > 0 {
		r.year = dayTime(r.released).Year()
	}
	return r, true
}

// namesLine is one line of the names file.
type namesLine struct {
	Key    int64  `json:"k"`
	Title  string `json:"t,omitempty"`
	Date   string `json:"d,omitempty"`
	Poster string `json:"p,omitempty"`
	Flags  uint8  `json:"n,omitempty"`
}

// namesBuilder accumulates name records, newest wins per key.
type namesBuilder struct {
	keys     []int64
	titles   blobBuilder
	titleAt  []uint32
	posters  blobBuilder
	posterAt []uint32
	released []int32
	flags    []uint8
}

// tailEpoch is day 1 of the stored dates: before every dated title, so a
// stored day number is always positive and 0 means "no date".
var tailEpoch = time.Date(1800, 1, 1, 0, 0, 0, 0, time.UTC)

func dayNumber(t time.Time) int32 {
	if t.IsZero() || t.Before(tailEpoch) {
		return 0
	}
	return int32(t.Sub(tailEpoch)/(24*time.Hour)) + 1
}

func dayTime(d int32) time.Time {
	if d <= 0 {
		return time.Time{}
	}
	return tailEpoch.AddDate(0, 0, int(d-1))
}

func (b *namesBuilder) add(key core.RatingKey, title string, released time.Time, poster string, flags uint8) {
	b.keys = append(b.keys, int64(key))
	b.titleAt = append(b.titleAt, b.titles.add(title))
	b.posterAt = append(b.posterAt, b.posters.add(poster))
	b.released = append(b.released, dayNumber(released))
	b.flags = append(b.flags, flags)
}

// addTitle records what a summary says about a title.
func (b *namesBuilder) addTitle(t core.Title) {
	var flags uint8
	if t.PosterPath == "" {
		flags |= tailPosterNone
	}
	if t.Released.IsZero() {
		flags |= tailUndated
	}
	b.add(t.Key, t.Title, t.Released, t.PosterPath, flags)
}

// build sorts the records by key, the last added winning for a key.
func (b *namesBuilder) build() *tailNames {
	n := len(b.keys)
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool { return b.keys[order[i]] < b.keys[order[j]] })
	titleBlob, posterBlob := b.titles.String(), b.posters.String()
	titleAt := append(b.titleAt, b.titles.end())
	posterAt := append(b.posterAt, b.posters.end())
	out := &tailNames{}
	var titles, posters blobBuilder
	for k, i := range order {
		if k+1 < n && b.keys[order[k+1]] == b.keys[i] {
			continue // a later record for this key follows
		}
		out.keys = append(out.keys, b.keys[i])
		out.titleAt = append(out.titleAt, titles.add(titleBlob[titleAt[i]:titleAt[i+1]]))
		out.posterAt = append(out.posterAt, posters.add(posterBlob[posterAt[i]:posterAt[i+1]]))
		out.released = append(out.released, b.released[i])
		out.flags = append(out.flags, b.flags[i])
	}
	out.titleAt = append(out.titleAt, titles.end())
	out.posterAt = append(out.posterAt, posters.end())
	out.titleBlob, out.posterBlob = titles.String(), posters.String()
	return out
}

// addAll copies every record of n into b (before newer records).
func (b *namesBuilder) addAll(n *tailNames) {
	for i := 0; i < n.len(); i++ {
		b.keys = append(b.keys, n.keys[i])
		b.titleAt = append(b.titleAt, b.titles.add(blobAt(n.titleBlob, n.titleAt, i)))
		b.posterAt = append(b.posterAt, b.posters.add(blobAt(n.posterBlob, n.posterAt, i)))
		b.released = append(b.released, n.released[i])
		b.flags = append(b.flags, n.flags[i])
	}
}

// loadTailNames reads the names file; a missing file is no names.
func loadTailNames(path string) (*tailNames, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(bufio.NewReaderSize(f, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("catalog: tail names: %w", err)
	}
	b := &namesBuilder{}
	dec := json.NewDecoder(zr)
	for {
		var l namesLine
		if err := dec.Decode(&l); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("catalog: tail names: %w", err)
		}
		// Older writers also stored the index bits directly. Accept both
		// encodings and use only index bits in memory.
		var flags uint8
		if l.Flags&(namesPosterNone|tailPosterNone) != 0 {
			flags |= tailPosterNone
		}
		if l.Flags&(namesUndated|tailUndated) != 0 {
			flags |= tailUndated
		}
		b.add(core.RatingKey(l.Key), l.Title, tmdb.ParseDate(l.Date), l.Poster, flags)
	}
	return b.build(), nil
}

// overlayStoredTailNames copies the current database names over any retained
// legacy names, with short primary-key reads so rebuilding the index does not
// hold a catalogue snapshot for the duration of the export walk.
func (c *Catalog) overlayStoredTailNames(ctx context.Context, old *tailNames, demand TMDBDemand) (*tailNames, error) {
	b := &namesBuilder{}
	b.addAll(old)
	for _, tv := range []bool{false, true} {
		if !demand.of(tv) {
			continue
		}
		lo, hi := kindRange(tv)
		last := int64(lo)
		for {
			rows, err := c.db.QueryContext(ctx, `SELECT key,title,released_ts,poster,detail FROM catalog_titles
				WHERE key>? AND key<? ORDER BY key LIMIT ?`, last, int64(hi), storedSetChunk)
			if err != nil {
				return nil, err
			}
			n := 0
			for rows.Next() {
				var title core.Title
				var released int64
				var detail int
				if err := rows.Scan(&last, &title.Title, &released, &title.PosterPath, &detail); err != nil {
					rows.Close()
					return nil, err
				}
				title.Key = core.RatingKey(last)
				if released != 0 {
					title.Released = time.Unix(released, 0).UTC()
				}
				n++
				if released != 0 || detail != 0 {
					b.addTitle(title)
					continue
				}
				// A summary may omit the date. Keep any retained evidence.
				prior, _ := old.lookup(title.Key)
				flags := prior.flags & tailUndated
				if title.PosterPath == "" {
					flags |= tailPosterNone
				}
				b.add(title.Key, title.Title, dayTime(prior.released), title.PosterPath, flags)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return nil, err
			}
			if n < storedSetChunk {
				break
			}
		}
	}
	return b.build(), nil
}
