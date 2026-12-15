package iso

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"testing"

	"github.com/braedonsaunders/ether/internal/disc"
)

func menuIndex(first, top [12]byte, titles ...[12]byte) []byte {
	header := make([]byte, 80)
	copy(header, "INDX0200")
	binary.BigEndian.PutUint32(header[8:12], 80)
	body := append(first[:], top[:]...)
	body = binary.BigEndian.AppendUint16(body, uint16(len(titles)))
	for _, title := range titles {
		body = append(body, title[:]...)
	}
	return append(append(header, binary.BigEndian.AppendUint32(nil, uint32(len(body)))...), body...)
}

func menuHDMV(object uint16) (entry [12]byte) {
	entry[0] = 0x40
	binary.BigEndian.PutUint16(entry[6:8], object)
	return entry
}

func menuBDJ(name string) (entry [12]byte) {
	entry[0] = 0x80
	copy(entry[6:11], name)
	return entry
}

func menuMovieObjects(objects ...[][12]byte) []byte {
	header := make([]byte, 40)
	copy(header, "MOBJ0200")
	body := []byte{0, 0, 0, 0}
	body = binary.BigEndian.AppendUint16(body, uint16(len(objects)))
	for _, object := range objects {
		body = append(body, 0, 0)
		body = binary.BigEndian.AppendUint16(body, uint16(len(object)))
		for _, command := range object {
			body = append(body, command[:]...)
		}
	}
	return append(append(header, binary.BigEndian.AppendUint32(nil, uint32(len(body)))...), body...)
}

func menuJumpTitle(title uint32) (command [12]byte) {
	command[0] = 1<<5 | 1
	command[1] = 0x80 | 1
	binary.BigEndian.PutUint32(command[4:8], title)
	return command
}

func menuReader(data []byte) func([]byte, int64) (int, error) {
	return bytes.NewReader(data).ReadAt
}

func TestDetectBluRayMenusClassifiesReachableJava(t *testing.T) {
	hdmv0, hdmv1 := menuHDMV(0), menuHDMV(1)
	bdj := menuBDJ("00000")
	tests := []struct {
		name  string
		index []byte
		mobj  []byte
		ig    bool
		want  disc.DiscFormat
	}{
		{
			name:  "mixed HDMV menu reaches BD-J title",
			index: menuIndex(hdmv0, hdmv1, bdj),
			mobj:  menuMovieObjects([][12]byte{menuJumpTitle(1)}, nil),
			want:  disc.BDJ,
		},
		{
			name:  "HDMV with no graphics found in playlists",
			index: menuIndex(hdmv0, hdmv1, menuHDMV(1)),
			mobj:  menuMovieObjects(nil, nil),
			want:  disc.HDMV,
		},
		{
			name:  "pure BD-J",
			index: menuIndex(bdj, bdj, bdj),
			mobj:  menuMovieObjects(),
			want:  disc.BDJ,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			menus := DetectBluRayMenusWithNavigation(t.Context(), menuReader(tc.index), menuReader(tc.mobj), tc.ig)
			if menus.FirstPlay != tc.want || menus.TopMenu != tc.want {
				t.Fatalf("menus = %+v, want both %s", menus, tc.want)
			}
		})
	}
}

func TestDetectBluRayMenusBoundsIndirectBranches(t *testing.T) {
	var indirect [12]byte
	indirect[0] = 1 // JumpObject with a register operand.
	commands := make([][12]byte, 16)
	for i := range commands {
		commands[i] = indirect
	}
	objects := make([][][12]byte, 1200)
	for i := range objects {
		objects[i] = commands
	}
	objects[len(objects)-1] = [][12]byte{menuJumpTitle(1)}
	mobj := menuMovieObjects(objects...)
	index := menuIndex(menuHDMV(0), menuHDMV(0), menuBDJ("00000"))

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	menus := DetectBluRayMenusWithNavigation(t.Context(), menuReader(index), menuReader(mobj), false)
	runtime.ReadMemStats(&after)
	if menus.FirstPlay != disc.BDJ || menus.TopMenu != disc.BDJ {
		t.Fatalf("indirect branch did not reach BD-J title: %+v", menus)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 10<<20 {
		t.Fatalf("allocated %d bytes analysing a %d-byte MovieObject.bdmv", allocated, len(mobj))
	}
}
