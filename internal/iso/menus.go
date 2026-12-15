package iso

import (
	"context"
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

func detectMenus(ctx context.Context, r io.ReaderAt, files []File, ig bool) Menus {
	var dvd, javaFiles bool
	var index *File
	var movieObjects *File
	for i := range files {
		f := &files[i]
		name := strings.ToUpper(f.Path)
		switch name {
		case "VIDEO_TS/VIDEO_TS.IFO":
			dvd = true
		case "BDMV/INDEX.BDMV":
			index = f
		case "BDMV/MOVIEOBJECT.BDMV":
			movieObjects = f
		default:
			javaFiles = javaFiles || IsBluRayJavaFile(name)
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
		return DetectBluRayMenusWithNavigation(ctx, indexRead, movieRead, ig || javaFiles)
	}
	if dvd {
		return Menus{Format: "dvd", FirstPlay: disc.DVD, TopMenu: disc.DVD}
	}
	return Menus{}
}

// IsBluRayJavaFile checks a normalized member path from a disc file table.
func IsBluRayJavaFile(name string) bool {
	return (strings.HasPrefix(name, "BDMV/BDJO/") && strings.HasSuffix(name, ".BDJO")) ||
		(strings.HasPrefix(name, "BDMV/JAR/") && strings.HasSuffix(name, ".JAR"))
}

// DetectBluRayMenus reads only the index header and its two entry points.
// ig is the presence of interactive graphics in the analysed playlist tables.
func DetectBluRayMenus(read func([]byte, int64) (int, error), ig bool) Menus {
	return DetectBluRayMenusWithNavigation(context.Background(), read, nil, ig)
}

// DetectBluRayMenusWithNavigation classifies every title reachable from the
// insertion and top-menu HDMV movie objects. A reachable BD-J object makes the
// whole menu offer BD-J: an HDMV session cannot safely stop at that boundary.
func DetectBluRayMenusWithNavigation(ctx context.Context, indexRead, movieRead func([]byte, int64) (int, error), mayReachJavaTitle bool) Menus {
	m := Menus{Format: "bluray"}
	var header [12]byte
	if ctx.Err() != nil {
		return m
	}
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
	objects := readMenuSection(ctx, indexRead, offset+4, size)
	if objects == nil {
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
	if bluRayNeedsJava(ctx, entries, movieRead, mayReachJavaTitle) {
		m.FirstPlay, m.TopMenu = disc.BDJ, disc.BDJ
		return m
	}
	engine := func(entry []byte) disc.DiscFormat {
		switch entry[0] >> 6 {
		case 1:
			// The index declares the engine even when a playlist scan misses
			// interactive graphics, which can also be declared in CLPI.
			if binary.BigEndian.Uint16(entry[6:8]) != 0xffff {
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

func bluRayNeedsJava(ctx context.Context, entries []bluRayIndexEntry, read func([]byte, int64) (int, error), mayReachJavaTitle bool) bool {
	if len(entries) < 2 {
		return false
	}
	for _, entry := range entries[:2] {
		if entry.kind == 2 {
			return true
		}
	}
	// Button commands live in the interactive-graphics streams rather than
	// MovieObject.bdmv. Graphics or Java files are evidence to conservatively
	// include numbered BD-J titles reachable outside the MovieObject commands.
	if mayReachJavaTitle {
		for _, entry := range entries[2:] {
			if entry.kind == 2 {
				return true
			}
		}
	}
	if read == nil || ctx.Err() != nil {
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
	section := readMenuSection(ctx, read, 44, size)
	if section == nil {
		return false
	}
	count := int(binary.BigEndian.Uint16(section[4:6]))
	rest := section[6:]
	if count > len(rest)/4 {
		return false
	}
	objects := make([][]byte, count)
	for i := range objects {
		if ctx.Err() != nil || len(rest) < 4 {
			return false
		}
		commandBytes := 12 * int(binary.BigEndian.Uint16(rest[2:4]))
		rest = rest[4:]
		if commandBytes > len(rest) {
			return false
		}
		objects[i], rest = rest[:commandBytes], rest[commandBytes:]
	}
	queue := make([]uint16, 0, count)
	seen := make([]bool, count)
	push := func(id uint16) {
		if int(id) < count && !seen[id] {
			seen[id] = true
			queue = append(queue, id)
		}
	}
	for _, entry := range entries[:2] {
		if entry.kind == 1 && entry.object != 0xffff {
			push(entry.object)
		}
	}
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
			push(entry.object)
		}
		return false
	}
	// A register-indirect branch can go anywhere. Expand each set of
	// possible targets once, so work stays linear in the parsed input.
	var allObjects, allTitles bool
	for next := 0; next < len(queue); next++ {
		for commands := objects[queue[next]]; len(commands) > 0; commands = commands[12:] {
			if ctx.Err() != nil {
				return false
			}
			command := commands[:12]
			if command[0]>>3&3 != 0 || command[0]&7 != 1 {
				continue
			}
			option := command[1] & 15
			immediate := command[1]&0x80 != 0
			dst := binary.BigEndian.Uint32(command[4:8])
			switch option {
			case 0, 2: // JumpObject / CallObject
				if immediate && dst <= 0xffff {
					push(uint16(dst))
				} else if !immediate && !allObjects {
					allObjects = true
					for id := range objects {
						if ctx.Err() != nil {
							return false
						}
						push(uint16(id))
					}
				}
			case 1, 3: // JumpTitle / CallTitle
				if immediate {
					if visitTitle(dst) {
						return true
					}
				} else if !allTitles {
					allTitles = true
					for title := uint32(0); title <= uint32(len(entries)-2); title++ {
						if ctx.Err() != nil {
							return false
						}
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

// Read a declared section in chunks so a truncated file cannot reserve
// memory for bytes it does not contain.
func readMenuSection(ctx context.Context, read func([]byte, int64) (int, error), off int64, size int) []byte {
	var chunk [16 << 10]byte
	var data []byte
	for len(data) < size {
		if ctx.Err() != nil {
			return nil
		}
		part := chunk[:min(size-len(data), len(chunk))]
		if n, err := read(part, off+int64(len(data))); n != len(part) || (err != nil && err != io.EOF) {
			return nil
		}
		data = append(data, part...)
	}
	return data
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
		if err != nil && (err != io.EOF || int64(read) != length) {
			return n, err
		}
		if int64(read) != length {
			break
		}
		off = 0
	}
	return n, io.EOF
}
