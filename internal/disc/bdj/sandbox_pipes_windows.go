package bdj

import (
	"crypto/rand"
	"fmt"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type sandboxPipes struct {
	parent [3]*os.File
	child  [3]windows.Handle
}

func newSandboxPipes() (*sandboxPipes, error) {
	pipes := &sandboxPipes{}
	for i := range pipes.parent {
		parent, child, err := sandboxPipe(i == 0)
		if err != nil {
			pipes.closeParent()
			pipes.closeChild()
			return nil, fmt.Errorf("create BD-J stdio pipe: %w", err)
		}
		pipes.parent[i], pipes.child[i] = parent, child
	}
	return pipes, nil
}

func sandboxPipe(parentWrites bool) (*os.File, windows.Handle, error) {
	// Use overlapped I/O only on Ether's endpoint so frame write deadlines
	// work while the sidecar CRT can use synchronous reads and writes.
	name := `\\.\pipe\Ether.BDJ.` + rand.Text()
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, 0, err
	}
	direction, access := uint32(windows.PIPE_ACCESS_INBOUND), uint32(windows.GENERIC_WRITE)
	if parentWrites {
		// Go's os.NewFile queries the handle mode before enabling polling.
		// A write-only server lacks FILE_READ_ATTRIBUTES for that query.
		// The inherited client handle still has only GENERIC_READ.
		direction, access = windows.PIPE_ACCESS_DUPLEX, windows.GENERIC_READ
	}
	server, err := windows.CreateNamedPipe(path, direction|windows.FILE_FLAG_OVERLAPPED|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 65536, 65536, 0, nil)
	if err != nil {
		return nil, 0, err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), InheritHandle: 1}
	child, err := windows.CreateFile(path, access, 0, &sa, windows.OPEN_EXISTING, windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
	if err != nil {
		windows.CloseHandle(server)
		return nil, 0, err
	}
	parent := os.NewFile(uintptr(server), name)
	if err := parent.SetDeadline(time.Time{}); err != nil {
		parent.Close()
		windows.CloseHandle(child)
		return nil, 0, fmt.Errorf("enable deadlines on BD-J parent pipe: %w", err)
	}
	return parent, child, nil
}

func (p *sandboxPipes) closeChild() {
	for _, handle := range p.child {
		if handle != 0 {
			windows.CloseHandle(handle)
		}
	}
}

func (p *sandboxPipes) closeParent() {
	for _, file := range p.parent {
		if file != nil {
			file.Close()
		}
	}
}
