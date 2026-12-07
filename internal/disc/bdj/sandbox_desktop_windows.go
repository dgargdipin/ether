package bdj

import (
	"crypto/rand"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	winStaAllAccess  = 0x000f037f
	desktopAllAccess = 0x000f01ff
	uoiName          = 2
)

var (
	user32                   = windows.NewLazySystemDLL("user32.dll")
	createWindowStation      = user32.NewProc("CreateWindowStationW")
	closeWindowStation       = user32.NewProc("CloseWindowStation")
	setProcessWindowStation  = user32.NewProc("SetProcessWindowStation")
	createDesktop            = user32.NewProc("CreateDesktopW")
	closeDesktop             = user32.NewProc("CloseDesktop")
	getThreadDesktop         = user32.NewProc("GetThreadDesktop")
	setThreadDesktop         = user32.NewProc("SetThreadDesktop")
	getProcessWindowStation  = user32.NewProc("GetProcessWindowStation")
	getUserObjectInformation = user32.NewProc("GetUserObjectInformationW")

	// CreateDesktop targets the process window station. Serialize the brief
	// switch so concurrent BD-J launches cannot create a desktop in another
	// session's private station.
	desktopMu sync.Mutex
)

type sandboxDesktop struct {
	station windows.Handle
	desktop windows.Handle
	name    *uint16
}

func newSandboxDesktop(profile *appContainer) (*sandboxDesktop, error) {
	for _, proc := range []*windows.LazyProc{createWindowStation, closeWindowStation, setProcessWindowStation, createDesktop, closeDesktop, getThreadDesktop, setThreadDesktop, getProcessWindowStation, getUserObjectInformation} {
		if err := proc.Find(); err != nil {
			return nil, fmt.Errorf("BD-J desktop API: %w", err)
		}
	}
	stationName := "Ether.BDJ." + rand.Text()
	stationName16, err := windows.UTF16PtrFromString(stationName)
	if err != nil {
		return nil, err
	}
	station, _, callErr := createWindowStation.Call(uintptr(unsafe.Pointer(stationName16)), 0, winStaAllAccess, 0)
	if station == 0 {
		return nil, fmt.Errorf("create BD-J window station: %w", callErr)
	}
	result := &sandboxDesktop{station: windows.Handle(station)}
	// USER32 opens both objects for MAXIMUM_ALLOWED during process startup.
	// Full UI-object access is safe here because this station and its desktop
	// are unique to the single-process job: neither is WinSta0 nor the
	// service's station, and they expose no filesystem or network capability.
	if err := profile.grantWindowObject("window station "+stationName, result.station, windows.GENERIC_ALL); err != nil {
		return result, err
	}

	const desktopName = "Default"
	desktopName16, err := windows.UTF16PtrFromString(desktopName)
	if err != nil {
		return result, err
	}
	if err := result.create(desktopName16); err != nil {
		return result, err
	}
	fullName, err := windows.UTF16PtrFromString(stationName + `\` + desktopName)
	if err != nil {
		return result, err
	}
	result.name = fullName
	if err := profile.grantWindowObject("desktop "+stationName+`\`+desktopName, result.desktop, windows.GENERIC_ALL); err != nil {
		return result, err
	}
	return result, nil
}

// CreateDesktop also assigns the desktop to its calling thread. Save and
// restore both USER32 assignments before the goroutine can move or reuse the
// thread. CloseDesktop can fail while any parent thread uses its handle.
func (d *sandboxDesktop) create(name *uint16) (result error) {
	desktopMu.Lock()
	defer desktopMu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	station, _, err := getProcessWindowStation.Call()
	if station == 0 {
		return fmt.Errorf("get BD-J window station: %w", err)
	}
	previous, _, err := getThreadDesktop.Call(uintptr(windows.GetCurrentThreadId()))
	if previous == 0 {
		return fmt.Errorf("get BD-J thread desktop: %w", err)
	}
	if changed, _, err := setProcessWindowStation.Call(uintptr(d.station)); changed == 0 {
		return fmt.Errorf("select BD-J window station: %w", err)
	}
	desktop, _, createErr := createDesktop.Call(uintptr(unsafe.Pointer(name)), 0, 0, 0, desktopAllAccess, 0)
	d.desktop = windows.Handle(desktop)
	if restored, _, err := setProcessWindowStation.Call(station); restored == 0 {
		result = fmt.Errorf("restore BD-J window station: %w", err)
	}
	if desktop == 0 {
		return errors.Join(result, fmt.Errorf("create BD-J desktop: %w", createErr))
	}
	if restored, _, err := setThreadDesktop.Call(previous); restored == 0 {
		return errors.Join(result, fmt.Errorf("restore BD-J thread desktop: %w", err))
	}
	return result
}

func userObjectName(handle windows.Handle) (string, error) {
	var needed uint32
	result, _, callErr := getUserObjectInformation.Call(uintptr(handle), uoiName, 0, 0, uintptr(unsafe.Pointer(&needed)))
	if result == 0 && callErr != windows.ERROR_INSUFFICIENT_BUFFER {
		return "", callErr
	}
	if needed < 2 {
		return "", syscall.EINVAL
	}
	name := make([]uint16, (needed+1)/2)
	result, _, callErr = getUserObjectInformation.Call(uintptr(handle), uoiName, uintptr(unsafe.Pointer(&name[0])), uintptr(needed), uintptr(unsafe.Pointer(&needed)))
	if result == 0 {
		return "", callErr
	}
	return windows.UTF16ToString(name), nil
}

func (d *sandboxDesktop) close() error {
	if d == nil {
		return nil
	}
	var err error
	if d.desktop != 0 {
		result, _, callErr := closeDesktop.Call(uintptr(d.desktop))
		d.desktop = 0
		if result == 0 {
			err = fmt.Errorf("close BD-J desktop: %w", callErr)
		}
	}
	if d.station != 0 {
		result, _, callErr := closeWindowStation.Call(uintptr(d.station))
		d.station = 0
		if result == 0 {
			err = errors.Join(err, fmt.Errorf("close BD-J window station: %w", callErr))
		}
	}
	return err
}
