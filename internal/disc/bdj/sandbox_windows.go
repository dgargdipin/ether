package bdj

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	securityCapabilitiesAttribute = 0x00020009
	bdjCPULimit                   = 120 * 10_000_000 // 100 ns units, matching host.c.
	bdjMemoryLimit                = 3 * 1024 * 1024 * 1024
)

type securityCapabilities struct {
	appContainerSID *windows.SID
	capabilities    *windows.SIDAndAttributes
	capabilityCount uint32
	reserved        uint32
}

type launcher struct {
	bundle, local, temp, path string
	args                      []string
}

func sandbox(bundle, mode, local, temp string) (launcher, error) {
	if temp == "" {
		return launcher{}, errors.New("BD-J Windows sandbox requires a session temp directory")
	}
	run := launcher{
		bundle: bundle, local: local, temp: temp,
		path: filepath.Join(bundle, "ether-bdj-sidecar.exe"),
	}
	if strings.EqualFold(filepath.Base(local), "BDMV") {
		local = filepath.Dir(local)
	}
	run.args = []string{mode, local}
	return run, nil
}

func sandboxReady(bundle string) (result error) {
	for _, member := range []string{
		"ether-bdj-sidecar.exe", "libbluray-2.dll", "jre/bin/server/jvm.dll",
		"jars/libbluray-j2se-1.3.4.jar", "jars/libbluray-awt-j2se-1.3.4.jar",
	} {
		info, err := os.Stat(filepath.Join(bundle, member))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("invalid BD-J bundle member %s", member)
		}
	}
	temp, err := os.MkdirTemp("", "ether-bdj-probe-")
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, os.RemoveAll(temp)) }()
	realTemp, err := resolvePath(temp)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run, err := sandbox(bundle, "", "", realTemp)
	if err != nil {
		return err
	}
	run.args = []string{"--probe"}
	in, out, wait, err := run.start(ctx, nil)
	if err != nil {
		return err
	}
	in.Close()
	_, readErr := io.Copy(io.Discard, out)
	return errors.Join(readErr, wait())
}

func (run launcher) start(ctx context.Context, stderr io.Writer) (_ *os.File, _ *os.File, _ func() error, result error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	profile, err := newAppContainer()
	if err != nil {
		return nil, nil, nil, err
	}
	started := false
	var desktop *sandboxDesktop
	defer func() {
		if !started {
			result = errors.Join(result, profile.close(), desktop.close())
		}
	}()
	if err := profile.grant(run.bundle, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_EXECUTE); err != nil {
		return nil, nil, nil, err
	}
	if run.local != "" {
		if err := profile.grant(run.local, windows.FILE_GENERIC_READ); err != nil {
			return nil, nil, nil, err
		}
	}
	if err := makeLowIntegrity(run.temp); err != nil {
		return nil, nil, nil, fmt.Errorf("BD-J temp integrity label: %w", err)
	}
	if err := profile.grant(run.temp, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_WRITE|windows.FILE_GENERIC_EXECUTE|windows.DELETE); err != nil {
		return nil, nil, nil, err
	}
	desktop, err = newSandboxDesktop(profile)
	if err != nil {
		return nil, nil, nil, err
	}

	job, err := newBDJJob()
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() {
		if !started {
			windows.CloseHandle(job)
		}
	}()
	stdio, err := newSandboxPipes()
	if err != nil {
		return nil, nil, nil, err
	}
	defer stdio.closeChild()
	defer func() {
		if !started {
			stdio.closeParent()
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	proc, err := run.createProcess(profile.sid, desktop.name, job, &stdio.child)
	if err != nil {
		return nil, nil, nil, err
	}
	started = true

	diagnostics := make(chan struct{})
	if stderr == nil {
		stderr = io.Discard
	}
	go func() {
		defer close(diagnostics)
		_, _ = io.Copy(stderr, stdio.parent[2])
	}()
	// Own the job and process handles in one goroutine. Cancellation closes
	// the job even when a caller is blocked reading or writing a frame.
	exited := make(chan error, 1)
	waiting := make(chan error, 1)
	go func() { waiting <- waitBDJProcess(proc) }()
	go func() {
		var err error
		select {
		case err = <-waiting:
			windows.CloseHandle(job)
		case <-ctx.Done():
			windows.CloseHandle(job)
			err = errors.Join(ctx.Err(), <-waiting)
		}
		windows.CloseHandle(proc)
		exited <- errors.Join(err, profile.close(), desktop.close())
	}()
	wait := func() error {
		err := <-exited
		select {
		case <-diagnostics:
		case <-time.After(time.Second):
		}
		stdio.closeParent()
		return err
	}
	return stdio.parent[0], stdio.parent[1], wait, nil
}

func (run launcher) createProcess(sid *windows.SID, desktop *uint16, job windows.Handle, handles *[3]windows.Handle) (windows.Handle, error) {
	attrs, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return 0, err
	}
	defer attrs.Delete()
	caps := securityCapabilities{appContainerSID: sid}
	if err := attrs.Update(securityCapabilitiesAttribute, unsafe.Pointer(&caps), unsafe.Sizeof(caps)); err != nil {
		return 0, fmt.Errorf("BD-J AppContainer process attribute: %w", err)
	}
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(handles), unsafe.Sizeof(*handles)); err != nil {
		return 0, fmt.Errorf("BD-J stdio handle list: %w", err)
	}

	app, err := windows.UTF16PtrFromString(run.path)
	if err != nil {
		return 0, err
	}
	cmd, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{run.path}, run.args...)))
	if err != nil {
		return 0, err
	}
	dir, err := windows.UTF16PtrFromString(run.temp)
	if err != nil {
		return 0, err
	}
	system, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return 0, err
	}
	// CreateProcess needs the caller's Local AppData to resolve the
	// AppContainer profile when it builds the child's environment.
	localAppData, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil {
		return 0, fmt.Errorf("resolve Local AppData for BD-J profile: %w", err)
	}
	env := environment(run.bundle, run.temp)
	env["LOCALAPPDATA"] = localAppData
	env["SYSTEMROOT"], env["WINDIR"] = system, system
	env["TEMP"], env["TMP"], env["USERPROFILE"] = run.temp, run.temp, run.temp
	entries := make([]string, 0, len(env))
	for key, value := range env {
		if strings.ContainsRune(value, 0) {
			return 0, fmt.Errorf("invalid BD-J environment variable %s", key)
		}
		entries = append(entries, key+"="+value)
	}
	sort.Strings(entries)
	block := utf16.Encode([]rune(strings.Join(entries, "\x00") + "\x00\x00"))

	info := windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	info.Cb = uint32(unsafe.Sizeof(info))
	info.Flags = windows.STARTF_USESTDHANDLES
	info.Desktop = desktop
	info.StdInput, info.StdOutput, info.StdErr = handles[0], handles[1], handles[2]
	var proc windows.ProcessInformation
	flags := uint32(windows.CREATE_SUSPENDED | windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NO_WINDOW)
	err = windows.CreateProcess(app, cmd, nil, nil, true, flags, &block[0], dir, &info.StartupInfo, &proc)
	runtime.KeepAlive(&caps)
	runtime.KeepAlive(handles)
	if err != nil {
		return 0, fmt.Errorf("start BD-J AppContainer: %w", err)
	}
	defer windows.CloseHandle(proc.Thread)
	if err = windows.AssignProcessToJobObject(job, proc.Process); err == nil {
		_, err = windows.ResumeThread(proc.Thread)
	}
	if err != nil {
		_ = windows.TerminateProcess(proc.Process, 1)
		_, _ = windows.WaitForSingleObject(proc.Process, windows.INFINITE)
		windows.CloseHandle(proc.Process)
		return 0, fmt.Errorf("assign or resume BD-J process: %w", err)
	}
	return proc.Process, nil
}

func newBDJJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS |
				windows.JOB_OBJECT_LIMIT_PROCESS_MEMORY | windows.JOB_OBJECT_LIMIT_PROCESS_TIME,
			ActiveProcessLimit:      1,
			PerProcessUserTimeLimit: bdjCPULimit,
		},
		ProcessMemoryLimit: bdjMemoryLimit,
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		windows.CloseHandle(job)
		return 0, fmt.Errorf("configure BD-J job limits: %w", err)
	}
	return job, nil
}

func waitBDJProcess(proc windows.Handle) error {
	if _, err := windows.WaitForSingleObject(proc, windows.INFINITE); err != nil {
		return err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(proc, &code); err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("BD-J process exit code 0x%08x", code)
	}
	return nil
}
