// Package hdmv reads Blu-ray navigation metadata and runs HDMV movie objects.
package hdmv

import (
	"encoding/binary"
	"fmt"
)

type ObjectType uint8

const (
	ObjectHDMV ObjectType = 1
	ObjectBDJ  ObjectType = 2
)

// IndexObject describes a first-play, top-menu or numbered title entry.
type IndexObject struct {
	Type         ObjectType
	PlaybackType uint8
	AccessType   uint8
	ObjectID     uint16
	BDJO         string
}

func (o IndexObject) Present() bool {
	return (o.Type == ObjectHDMV && o.ObjectID != 0xffff) || o.Type == ObjectBDJ
}

type Index struct {
	Version            string
	FirstPlay, TopMenu IndexObject
	Titles             []IndexObject // disc title number n is Titles[n-1]
}

func (i *Index) HasBDJ() bool {
	if i.FirstPlay.Type == ObjectBDJ || i.TopMenu.Type == ObjectBDJ {
		return true
	}
	for _, title := range i.Titles {
		if title.Type == ObjectBDJ {
			return true
		}
	}
	return false
}

func ParseIndex(data []byte) (*Index, error) {
	if len(data) < 40 || string(data[:4]) != "INDX" {
		return nil, fmt.Errorf("hdmv: invalid index header")
	}
	offset := binary.BigEndian.Uint32(data[8:12])
	section, err := sectionAt(data, offset, 26)
	if err != nil {
		return nil, fmt.Errorf("hdmv: index table: %w", err)
	}
	count := int(binary.BigEndian.Uint16(section[24:26]))
	if count > (len(section)-26)/12 {
		return nil, fmt.Errorf("hdmv: truncated title table")
	}
	index := &Index{Version: string(data[4:8]), Titles: make([]IndexObject, count)}
	for n := 0; n < count+2; n++ {
		offset := n * 12
		if n >= 2 {
			offset += 2
		}
		raw := section[offset : offset+12]
		entry := IndexObject{Type: ObjectType(raw[0] >> 6), AccessType: raw[0] >> 4 & 3, PlaybackType: raw[4] >> 6}
		switch entry.Type {
		case ObjectHDMV:
			entry.ObjectID = binary.BigEndian.Uint16(raw[6:8])
		case ObjectBDJ:
			entry.BDJO = string(raw[6:11])
		default:
			return nil, fmt.Errorf("hdmv: unknown index object type %d", entry.Type)
		}
		switch n {
		case 0:
			index.FirstPlay = entry
		case 1:
			index.TopMenu = entry
		default:
			index.Titles[n-2] = entry
		}
	}
	return index, nil
}

type MovieObject struct {
	ResumeIntention   bool
	MenuCallMasked    bool
	TitleSearchMasked bool
	Commands          []Command
}

func ParseMovieObjects(data []byte) ([]MovieObject, error) {
	if len(data) < 40 || string(data[:4]) != "MOBJ" {
		return nil, fmt.Errorf("hdmv: invalid MovieObject header")
	}
	section, err := sectionAt(data, 40, 6)
	if err != nil {
		return nil, fmt.Errorf("hdmv: movie object table: %w", err)
	}
	count := int(binary.BigEndian.Uint16(section[4:6]))
	section = section[6:]
	if count > len(section)/4 {
		return nil, fmt.Errorf("hdmv: truncated movie object table")
	}
	objects := make([]MovieObject, count)
	for n := range objects {
		if len(section) < 4 {
			return nil, fmt.Errorf("hdmv: truncated movie object %d", n)
		}
		flags := section[0]
		num := int(binary.BigEndian.Uint16(section[2:4]))
		section = section[4:]
		if num > len(section)/12 {
			return nil, fmt.Errorf("hdmv: truncated commands in movie object %d", n)
		}
		object := MovieObject{
			ResumeIntention:   flags&0x80 != 0,
			MenuCallMasked:    flags&0x40 != 0,
			TitleSearchMasked: flags&0x20 != 0,
			Commands:          make([]Command, num),
		}
		for c := range object.Commands {
			object.Commands[c] = DecodeCommand([12]byte(section[:12]))
			section = section[12:]
		}
		objects[n] = object
	}
	return objects, nil
}

func sectionAt(data []byte, offset uint32, minimum uint32) ([]byte, error) {
	if offset < 40 || uint64(offset)+4 > uint64(len(data)) {
		return nil, fmt.Errorf("section offset %d out of range", offset)
	}
	rest := data[int(offset):]
	size := binary.BigEndian.Uint32(rest[:4])
	if size < minimum || uint64(size) > uint64(len(rest)-4) {
		return nil, fmt.Errorf("section length %d out of range", size)
	}
	return rest[4 : 4+int(size)], nil
}

// Command is one decoded 12-byte movie-object or button instruction.
type Command struct {
	Group, Subgroup, Option, OperandCount uint8
	ImmediateDst, ImmediateSrc            bool
	Dst, Src                              uint32
}

func DecodeCommand(raw [12]byte) Command {
	group := raw[0] >> 3 & 3
	option := raw[1] & 15
	switch group {
	case 1:
		option = raw[2] & 15
	case 2:
		option = raw[3] & 31
	}
	return Command{
		Group: group, Subgroup: raw[0] & 7, Option: option, OperandCount: raw[0] >> 5,
		ImmediateDst: raw[1]&0x80 != 0, ImmediateSrc: raw[1]&0x40 != 0,
		Dst: binary.BigEndian.Uint32(raw[4:8]), Src: binary.BigEndian.Uint32(raw[8:12]),
	}
}
