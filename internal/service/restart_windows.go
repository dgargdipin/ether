//go:build windows

package service

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/windows"
)

const restartParentHandleEnv = "ETHER_RESTART_PARENT_HANDLE"

// restartProcess starts exe in this console and returns; the caller exits.
func restartProcess(exe string, args, env []string) error {
	// A watchdog restart can still own the data lock and the listening
	// sockets. Give the replacement a handle it can wait on before serving.
	self := windows.CurrentProcess()
	var parent windows.Handle
	if err := windows.DuplicateHandle(self, self, self, &parent, windows.SYNCHRONIZE, true, 0); err != nil {
		return err
	}
	defer windows.CloseHandle(parent)
	cmd := exec.Command(exe, args[1:]...)
	cmd.Env = append(env, restartParentHandleEnv+"="+strconv.FormatUint(uint64(parent), 10))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(parent)}}
	return cmd.Start()
}

func waitForRestartParent() error {
	raw := os.Getenv(restartParentHandleEnv)
	if raw == "" {
		return nil
	}
	_ = os.Unsetenv(restartParentHandleEnv)
	handle, err := strconv.ParseUint(raw, 10, strconv.IntSize)
	if err != nil {
		return fmt.Errorf("read restart parent handle: %w", err)
	}
	parent := windows.Handle(handle)
	defer windows.CloseHandle(parent)
	if status, err := windows.WaitForSingleObject(parent, windows.INFINITE); err != nil {
		return fmt.Errorf("wait for restart parent: %w", err)
	} else if status != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("wait for restart parent: status %d", status)
	}
	return nil
}
