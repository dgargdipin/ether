package bdj

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsSandbox(t *testing.T) {
	root, err := resolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bundle, disc, temp := filepath.Join(root, "bundle space"), filepath.Join(root, "disc"), filepath.Join(root, "temp")
	for _, path := range []string{bundle, disc, temp} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{bundle, disc, root} {
		if err := os.WriteFile(filepath.Join(path, "read.txt"), []byte("sandbox fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	source, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	run, err := sandbox(bundle, "path", disc, temp)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run.path, raw, 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	baseline, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	baseline.Close()
	var diagnostics bytes.Buffer
	run.args = []string{"-test.run=^TestWindowsSandboxChild$", "--", bundle, disc, temp, root, listener.Addr().String()}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	in, out, wait, err := func() (*os.File, *os.File, func() error, error) {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		station, _, _ := getProcessWindowStation.Call()
		thread := uintptr(windows.GetCurrentThreadId())
		desktop, _, _ := getThreadDesktop.Call(thread)
		in, out, wait, err := run.start(ctx, &diagnostics)
		if current, _, _ := getProcessWindowStation.Call(); current != station {
			t.Error("sandbox launch changed the parent process window station")
		}
		if current, _, _ := getThreadDesktop.Call(thread); current != desktop {
			t.Error("sandbox launch changed the parent thread desktop")
		}
		return in, out, wait, err
	}()
	if err != nil {
		t.Fatal(err)
	}
	if err := in.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Error(err)
	}
	if _, err := in.Write([]byte{0, 0xff, '\n', '\r'}); err != nil {
		t.Error(err)
	}
	in.Close()
	output, readErr := io.ReadAll(out)
	// wait reports failure to close either parent USER handle. Windows
	// controls when the exited child's USER objects disappear by name.
	if err := errors.Join(readErr, wait()); err != nil {
		t.Fatalf("sandbox child: %v\nstdout: %s\nstderr: %s", err, output, &diagnostics)
	}
	if !strings.Contains(string(output), "sandbox checks passed") {
		t.Fatalf("sandbox child missed expected checks: %s", output)
	}
	var sessionSID, stationName string
	for _, line := range strings.Split(string(output), "\n") {
		if value, ok := strings.CutPrefix(line, "sandbox SID "); ok {
			sessionSID = value
		}
		if value, ok := strings.CutPrefix(line, "sandbox desktop "); ok {
			stationName = strings.TrimSuffix(value, `\Default`)
		}
	}
	if sessionSID == "" || stationName == "" {
		t.Fatalf("sandbox child omitted its SID or desktop: %s", output)
	}
	for _, path := range []string{bundle, disc, temp, filepath.Join(bundle, "read.txt"), filepath.Join(disc, "read.txt")} {
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(sd.String(), sessionSID) {
			t.Errorf("session SID remained on %s", path)
		}
	}

}

func TestWindowsSandboxChild(t *testing.T) {
	// Launched only by TestWindowsSandbox. An unsandboxed launch fails at
	// the token assertion before any attempt to create another process.
	args := os.Args
	if len(args) != 8 || args[2] != "--" {
		return
	}
	token := windows.GetCurrentProcessToken()
	const tokenAppContainerSID = 31
	var tokenInfo [32]uintptr
	var size uint32
	err := windows.GetTokenInformation(token, tokenAppContainerSID, (*byte)(unsafe.Pointer(&tokenInfo[0])), uint32(unsafe.Sizeof(tokenInfo)), &size)
	sid := *(**windows.SID)(unsafe.Pointer(&tokenInfo[0]))
	if err != nil || sid == nil {
		t.Fatalf("expected AppContainer token: %v", err)
	}
	fmt.Printf("sandbox SID %s\n", sid)
	station, _, callErr := getProcessWindowStation.Call()
	if station == 0 {
		t.Fatalf("open process window station: %v", callErr)
	}
	stationName, err := userObjectName(windows.Handle(station))
	if err != nil {
		t.Fatal(err)
	}
	desktop, _, callErr := getThreadDesktop.Call(uintptr(windows.GetCurrentThreadId()))
	if desktop == 0 {
		t.Fatalf("open thread desktop: %v", callErr)
	}
	desktopName, err := userObjectName(windows.Handle(desktop))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stationName, "Ether.BDJ.") || desktopName != "Default" {
		t.Fatalf("unexpected desktop %s\\%s", stationName, desktopName)
	}
	fmt.Printf("sandbox desktop %s\\%s\n", stationName, desktopName)
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(0, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), nil); err != nil {
		t.Fatal(err)
	}
	flags := uint32(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS |
		windows.JOB_OBJECT_LIMIT_PROCESS_MEMORY | windows.JOB_OBJECT_LIMIT_PROCESS_TIME)
	basic := limits.BasicLimitInformation
	if basic.LimitFlags&flags != flags || basic.ActiveProcessLimit != 1 ||
		basic.PerProcessUserTimeLimit != bdjCPULimit || limits.ProcessMemoryLimit != bdjMemoryLimit {
		t.Fatalf("unexpected Job Object limits: %+v", limits)
	}
	for _, path := range args[3:5] {
		if raw, err := os.ReadFile(filepath.Join(path, "read.txt")); err != nil || string(raw) != "sandbox fixture" {
			t.Fatalf("read %s: %q %v", path, raw, err)
		}
	}
	for _, path := range []string{args[3], args[4], args[6]} {
		if err := os.WriteFile(filepath.Join(path, "escape.txt"), []byte("outside"), 0600); !errors.Is(err, os.ErrPermission) {
			t.Errorf("unexpected write result for %s: %v", path, err)
		}
	}
	subdir := filepath.Join(args[5], "subdir")
	if err := os.Mkdir(subdir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(subdir, "session.txt")
	if err := os.WriteFile(file, []byte("temp"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if conn, err := net.DialTimeout("tcp4", args[7], time.Second); err == nil {
		conn.Close()
		t.Error("AppContainer connected to the listening loopback port")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := exec.Command(exe, "-test.run=^$").Run(); err == nil {
		t.Error("AppContainer started a second process")
	}
	frame := make([]byte, 4)
	if _, err := io.ReadFull(bufio.NewReader(os.Stdin), frame); err != nil || !bytes.Equal(frame, []byte{0, 0xff, '\n', '\r'}) {
		t.Fatalf("stdin frame %x: %v", frame, err)
	}
	fmt.Println("sandbox checks passed")
}

func TestWindowsSandboxBundleProbe(t *testing.T) {
	bundle := os.Getenv("ETHER_BDJ_BUNDLE")
	if bundle == "" {
		t.Skip("set ETHER_BDJ_BUNDLE to an extracted Windows runtime")
	}
	if err := (Config{Bundle: bundle}).AvailabilityError(); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsSandboxPipeDeadlines(t *testing.T) {
	t.Run("read", func(t *testing.T) {
		parent, child, err := sandboxPipe(false)
		if err != nil {
			t.Fatal(err)
		}
		defer parent.Close()
		defer windows.CloseHandle(child)
		if err := parent.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if _, err := parent.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("blocked read returned %v", err)
		}
	})
	t.Run("write", func(t *testing.T) {
		parent, child, err := sandboxPipe(true)
		if err != nil {
			t.Fatal(err)
		}
		defer parent.Close()
		defer windows.CloseHandle(child)
		if err := parent.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		// The child endpoint stays open without reading. This write exceeds
		// the pipe buffer, so the parent must cancel the pending operation.
		if _, err := parent.Write(make([]byte, 1<<20)); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("blocked write returned %v", err)
		}
	})
}
