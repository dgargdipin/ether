package problems

import (
	"context"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"
)

func hostBootIDs(context.Context) (boot, session string) {
	// The boot environment GUID identifies the kernel session through
	// wall-clock corrections. BootTime is kept for legacy marker comparison.
	var environment struct {
		BootIdentifier windows.GUID
		FirmwareType   uint32
		_              uint32
		BootFlags      uint64
	}
	var returned uint32
	if err := windows.NtQuerySystemInformation(windows.SystemBootEnvironmentInformation, unsafe.Pointer(&environment), uint32(unsafe.Sizeof(environment)), &returned); err == nil &&
		returned >= uint32(unsafe.Sizeof(environment.BootIdentifier)) && environment.BootIdentifier != (windows.GUID{}) {
		if id := environment.BootIdentifier.String(); id != "" {
			session = "windows:" + id
		}
	}
	var timeOfDay [6]int64
	if err := windows.NtQuerySystemInformation(windows.SystemTimeOfDayInformation, unsafe.Pointer(&timeOfDay), uint32(unsafe.Sizeof(timeOfDay)), nil); err == nil && timeOfDay[0] > 0 {
		boot = strconv.FormatInt(timeOfDay[0], 10)
	}
	return boot, session
}
