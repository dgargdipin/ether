package iso

import (
	"encoding/binary"
	"io"
	"strings"

	"github.com/braedonsaunders/ether/internal/disc"
)

// Menus records the menu routes found while the disc layout is analysed.
// A mixed Blu-ray may use different engines for insertion and top menu.
type Menus struct {
	Format    string
	FirstPlay disc.DiscFormat
	TopMenu   disc.DiscFormat
}

func (m Menus) Engine(start string) disc.DiscFormat {
	if start == "topMenu" {
		return m.TopMenu
	}
	return m.FirstPlay
}

func detectMenus(r io.ReaderAt, files []File, ig bool) Menus {
	var dvd bool
	var index *File
	var movieObjects *File
	for i := range files {
		f := &files[i]
		switch strings.ToUpper(f.Path) {
		case "VIDEO_TS/VIDEO_TS.IFO":
			dvd = true
		case "BDMV/INDEX.BDMV":
			index = f
		case "BDMV/MOVIEOBJECT.BDMV":
			movieObjects = f
		}
	}
	if index != nil {
		indexRead := func(buf []byte, off int64) (int, error) {
			return index.ReadAt(r, buf, off)
		}
		var movieRead func([]byte, int64) (int, error)
		if movieObjects != nil {
			movieRead = func(buf []byte, off int64) (int, error) {
				return movieObjects.ReadAt(r, buf, off)
			}
		}
		return DetectBluRayMenusWithNavigation(indexRead, movieRead, ig)
	}
	if dvd {
		return Menus{Format: "dvd", FirstPlay: disc.DVD, TopMenu: disc.DVD}
	}
	return Menus{}
}

// DetectBluRayMenus reads only the index header and its two entry points.
// ig is the presence of interactive graphics in the analysed playlist tables.
func DetectBluRayMenus(read func([]byte, int64) (int, error), ig bool) Menus {
	return DetectBluRayMenusWithNavigation(read, nil, ig)
}

// DetectBluRayMenusWithNavigation classifies every title reachable from the
// insertion and top-menu HDMV movie objects. A reachable BD-J object makes the
// whole menu offer BD-J: an HDMV session cannot safely stop at that boundary.
func DetectBluRayMenusWithNavigation(indexRead, movieRead func([]byte, int64) (int, error), ig bool) Menus {
	m := Menus{Format: "bluray"}
	var header [12]byte
	if n, err := indexRead(header[:], 0); err != nil || n != len(header) || string(header[:4]) != "INDX" {
		return m
	}
	offset := int64(binary.BigEndian.Uint32(header[8:12]))
	if offset < 40 {
		return m
	}
	var length [4]byte
	if n, err := indexRead(length[:], offset); err != nil || n != len(length) {
		return m
	}
	size := int(binary.BigEndian.Uint32(length[:]))
	if size < 26 || size > 1<<20 {
		return m
	}
	objects := make([]byte, size)
	if n, err := indexRead(objects, offset+4); err != nil || n != len(objects) {
		return m
	}
	count := int(binary.BigEndian.Uint16(objects[24:26]))
	if count > (len(objects)-26)/12 {
		return m
	}
	entries := make([]bluRayIndexEntry, count+2)
	for n := range entries {
		at := n * 12
		if n >= 2 {
			at += 2
		}
		raw := objects[at : at+12]
		entries[n] = bluRayIndexEntry{kind: raw[0] >> 6, object: binary.BigEndian.Uint16(raw[6:8])}
	}
	if bluRayNeedsJava(entries, movieRead, ig) {
		m.FirstPlay, m.TopMenu = disc.BDJ, disc.BDJ
		return m
	}
	engine := func(entry []byte) disc.DiscFormat {
		switch entry[0] >> 6 {
		case 1:
			if ig && binary.BigEndian.Uint16(entry[6:8]) != 0xffff {
				return disc.HDMV
			}
		case 2:
			return disc.BDJ
		}
		return ""
	}
	m.FirstPlay, m.TopMenu = engine(objects[0:12]), engine(objects[12:24])
	if m.FirstPlay == "" && objects[0]>>6 == 1 && binary.BigEndian.Uint16(objects[6:8]) == 0xffff {
		m.FirstPlay = m.TopMenu
	}
	return m
}

type bluRayIndexEntry struct {
	kind   byte
	object uint16
}

func bluRayNeedsJava(entries []bluRayIndexEntry, read func([]byte, int64) (int, error), interactiveGraphics bool) bool {
	if len(entries) < 2 {
		return false
	}
	for _, entry := range entries[:2] {
		if entry.kind == 2 {
			return true
		}
	}
	// Button commands live in the interactive-graphics streams rather than
	// MovieObject.bdmv. At analysis time the playlist scan deliberately keeps
	// only their presence, so conservatively include numbered BD-J titles when
	// an HDMV menu can expose authored buttons.
	if interactiveGraphics {
		for _, entry := range entries[2:] {
			if entry.kind == 2 {
				return true
			}
		}
	}
	if read == nil {
		return false
	}
	var head [44]byte
	if n, err := read(head[:], 0); err != nil || n != len(head) || string(head[:4]) != "MOBJ" {
		return false
	}
	size := int(binary.BigEndian.Uint32(head[40:44]))
	if size < 6 || size > 4<<20 {
		return false
	}
	section := make([]byte, size)
	if n, err := read(section, 44); err != nil || n != len(section) {
		return false
	}
	count := int(binary.BigEndian.Uint16(section[4:6]))
	rest := section[6:]
	objects := make([][][12]byte, count)
	for i := range objects {
		if len(rest) < 4 {
			return false
		}
		commands := int(binary.BigEndian.Uint16(rest[2:4]))
		rest = rest[4:]
		if commands > len(rest)/12 {
			return false
		}
		objects[i] = make([][12]byte, commands)
		for j := range objects[i] {
			copy(objects[i][j][:], rest[:12])
			rest = rest[12:]
		}
	}
	queue := make([]uint16, 0, 2)
	for _, entry := range entries[:2] {
		if entry.kind == 1 && entry.object != 0xffff {
			queue = append(queue, entry.object)
		}
	}
	seen := make(map[uint16]bool)
	visitTitle := func(title uint32) bool {
		var entry bluRayIndexEntry
		switch {
		case title == 0xffff:
			entry = entries[0]
		case title == 0:
			entry = entries[1]
		case title <= uint32(len(entries)-2):
			entry = entries[title+1]
		default:
			return false
		}
		if entry.kind == 2 {
			return true
		}
		if entry.kind == 1 && entry.object != 0xffff {
			queue = append(queue, entry.object)
		}
		return false
	}
	for len(queue) > 0 {
		object := queue[0]
		queue = queue[1:]
		if seen[object] || int(object) >= len(objects) {
			continue
		}
		seen[object] = true
		for _, command := range objects[object] {
			if command[0]>>3&3 != 0 || command[0]&7 != 1 {
				continue
			}
			option := command[1] & 15
			immediate := command[1]&0x80 != 0
			dst := binary.BigEndian.Uint32(command[4:8])
			switch option {
			case 0, 2: // JumpObject / CallObject
				if immediate && dst <= 0xffff {
					queue = append(queue, uint16(dst))
				} else if !immediate {
					for id := range objects {
						queue = append(queue, uint16(id))
					}
				}
			case 1, 3: // JumpTitle / CallTitle
				if immediate {
					if visitTitle(dst) {
						return true
					}
				} else {
					for title := uint32(0); title <= uint32(len(entries)-2); title++ {
						if visitTitle(title) {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

// ReadAt addresses a member by its file-relative offset.
func (f File) ReadAt(image io.ReaderAt, data []byte, off int64) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, io.EOF
	}
	n := 0
	for _, extent := range f.Extents {
		if off >= extent.Length {
			off -= extent.Length
			continue
		}
		length := min(int64(len(data)-n), extent.Length-off)
		read, err := image.ReadAt(data[n:n+int(length)], extent.Offset+off)
		n += read
		if n == len(data) {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		if int64(read) != length {
			break
		}
		off = 0
	}
	return n, io.EOF
}
