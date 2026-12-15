package transcode

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func outputFileIdentity(f *os.File, _ os.FileInfo) ([4]uint64, bool) {
	var id [3]uint64 // VolumeSerialNumber and the 128-bit file ID.
	var basic struct {
		creation, access, write, change int64
		attributes, padding             uint32
	}
	handle := windows.Handle(f.Fd())
	if windows.GetFileInformationByHandleEx(handle, windows.FileIdInfo, (*byte)(unsafe.Pointer(&id)), uint32(unsafe.Sizeof(id))) != nil ||
		windows.GetFileInformationByHandleEx(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))) != nil ||
		basic.change == 0 {
		return [4]uint64{}, false
	}
	return [4]uint64{id[0], id[1], id[2], uint64(basic.change)}, true
}
