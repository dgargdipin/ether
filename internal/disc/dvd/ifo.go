// Package dvd reads DVD-Video navigation metadata and executes DVD VM commands.
// Layout reference: https://dvd.sourceforge.net/dvdinfo/ifo.html
package dvd

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/iso"
)

const SectorSize = 2048
const maxIFO = 16 << 20
const maxDiscIFO = 64 << 20

// ErrInvalidIFO means the authored navigation data could not be parsed.
var ErrInvalidIFO = errors.New("invalid DVD navigation data")

type Command [8]byte

type Disc struct {
	ProviderID       string
	Version          byte
	RegionProhibited byte
	FirstPlay        *PGC
	Menu             DomainInfo
	Titles           []Title // TT_SRPT, in disc title order
	TitleSets        map[int]*TitleSet
	Attributes       []TitleSetAttributes // VTS_ATRT, in title-set order
}

type Title struct {
	Flags, Angles          byte
	Chapters, ParentalMask uint16
	VTS, Number            int
	StartSector            uint32
}

type Part struct{ PGC, Program int }

type TitleSet struct {
	Version     byte
	Category    uint32
	Menu, Title DomainInfo
	Parts       [][]Part // VTS_PTT_SRPT, indexed by VTS title then part
	Chains      []*PGC
}

type VideoAttributes [2]byte

func (v VideoAttributes) Height() int {
	if v[0]>>4&3 == 1 {
		return 576
	}
	return 480
}
func (v VideoAttributes) Aspect() string {
	if v[0]>>2&3 == 3 {
		return "16:9"
	}
	return "4:3"
}

type StreamAttributes struct {
	Video      VideoAttributes
	Audio      [][8]byte
	Subpicture [][6]byte
}

type TitleSetAttributes struct {
	Category    uint32
	Menu, Title StreamAttributes
}

type DomainInfo struct {
	VOBStartSector uint32 // relative to IFO, for physical disc layouts
	Streams        StreamAttributes
	Languages      []LanguageUnit
	Cells          []CellAddress
	VOBUs          []uint32
}

type LanguageUnit struct {
	Language  uint16
	MenuFlags byte
	Chains    []*PGC // one-based DVD indices
}

type CellAddress struct {
	VOBID                   uint16
	CellID                  byte
	FirstSector, LastSector uint32
}

type Cell struct {
	CellAddress
	Category                          uint16
	Still, Command                    byte
	Duration                          time.Duration
	FirstInterleaveEnd, LastVOBUStart uint32
}

func (c Cell) angleBlock() bool  { return c.Category>>12&3 == 1 }
func (c Cell) blockMode() uint16 { return c.Category >> 14 }

type PGC struct {
	EntryID                 byte
	BlockFlags              byte
	ParentalMask            uint16
	Duration                time.Duration
	UserOps                 uint32
	Audio                   [8]uint16
	Subpicture              [32]uint32
	Next, Previous, GoUp    int
	Still, PlaybackMode     byte
	Palette                 [16]uint32
	Pre, Post, CellCommands []Command
	Programs                []byte // first cell of each program, one-based
	Cells                   []Cell
}

var be = binary.BigEndian

func dvdTime(b []byte) time.Duration {
	bcd := func(n byte) time.Duration { return time.Duration((n>>4)*10 + n&15) }
	t := (bcd(b[0])*3600 + bcd(b[1])*60 + bcd(b[2])) * time.Second
	switch b[3] >> 6 {
	case 1:
		t += bcd(b[3]&63) * time.Second / 25
	case 3:
		t += bcd(b[3]&63) * time.Second * 1001 / 30000
	}
	return t
}

// Load accepts a folder FS rooted at the disc or at VIDEO_TS.
func Load(ctx context.Context, root fs.FS) (*Disc, error) {
	return LoadFiles(ctx, func(_ context.Context, name string) (io.ReadCloser, error) { return root.Open(name) })
}

// LoadFiles accepts canonical slash-separated member paths and reads only IFOs.
func LoadFiles(ctx context.Context, open func(context.Context, string) (io.ReadCloser, error)) (*Disc, error) {
	totalBytes := 0
	read := func(name string) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, candidate := range []string{"VIDEO_TS/" + name, name} {
			f, err := open(ctx, candidate)
			if err != nil {
				if !isMissing(err) {
					return nil, err
				}
				continue
			}
			if f == nil {
				return nil, fmt.Errorf("dvd: nil reader for %s", candidate)
			}
			data, err := io.ReadAll(io.LimitReader(f, maxIFO+1))
			closeErr := f.Close()
			if err != nil {
				return nil, err
			}
			if closeErr != nil {
				return nil, closeErr
			}
			if len(data) > maxIFO {
				return nil, fmt.Errorf("%w: %s exceeds IFO size limit", ErrInvalidIFO, name)
			}
			totalBytes += len(data)
			if totalBytes > maxDiscIFO {
				return nil, fmt.Errorf("%w: IFO data exceeds disc size limit", ErrInvalidIFO)
			}
			return data, nil
		}
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	data, err := read("VIDEO_TS.IFO")
	if err != nil {
		return nil, err
	}
	d, err := ParseVMGI(data)
	if err != nil {
		return nil, fmt.Errorf("%w: VIDEO_TS.IFO: %w", ErrInvalidIFO, err)
	}
	for n := 1; n <= int(be.Uint16(data[0x3e:])); n++ {
		name := fmt.Sprintf("VTS_%02d_0.IFO", n)
		data, err := read(name)
		if err != nil {
			return nil, err
		}
		vts, err := ParseVTSI(data)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrInvalidIFO, name, err)
		}
		d.TitleSets[n] = vts
	}
	return d, nil
}

// OpenISO resolves IFOs through Ether's ISO9660/UDF filesystem reader.
func OpenISO(ctx context.Context, r io.ReaderAt, size int64) (*Disc, error) {
	analysis, err := iso.Analyze(ctx, r, size, nil)
	if err != nil {
		return nil, err
	}
	files := make(map[string]iso.File)
	for _, file := range analysis.Files {
		files[strings.ToUpper(strings.TrimPrefix(path.Clean(file.Path), "/"))] = file
	}
	return LoadFiles(ctx, func(_ context.Context, name string) (io.ReadCloser, error) {
		file, ok := files[name]
		if !ok {
			return nil, fs.ErrNotExist
		}
		var readers []io.Reader
		for _, x := range file.Extents {
			readers = append(readers, io.NewSectionReader(r, x.Offset, x.Length))
		}
		return io.NopCloser(io.LimitReader(io.MultiReader(readers...), file.Size)), nil
	})
}
