package scan

import (
	"encoding/hex"
	"sync"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

type attrList struct {
	count, reserved uint16
	common, volume  uint32
	dir, file, fork uint32
}

type getAttrList func(*byte, *attrList, *[20]byte, uintptr, uintptr) int32

var volumeAttrList = sync.OnceValue(func() getAttrList {
	handle, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_LOCAL)
	if err != nil {
		return nil
	}
	addr, err := purego.Dlsym(handle, "getattrlist")
	if err != nil {
		_ = purego.Dlclose(handle)
		return nil
	}
	var get getAttrList
	purego.RegisterFunc(&get, addr)
	return get
})

func bsdVolumeUUID(mountPoint []byte) string {
	get := volumeAttrList()
	if get == nil || mountPoint[0] == 0 {
		return ""
	}
	attrs := attrList{count: unix.ATTR_BIT_MAP_COUNT, volume: unix.ATTR_VOL_INFO | unix.ATTR_VOL_UUID}
	// The kernel writes a uint32 length followed by the 16 UUID bytes.
	var buf [20]byte
	if get(&mountPoint[0], &attrs, &buf, uintptr(len(buf)), 0) != 0 {
		return ""
	}
	var uuid [16]byte
	copy(uuid[:], buf[4:])
	if uuid == [16]byte{} {
		return ""
	}
	return hex.EncodeToString(uuid[:])
}
