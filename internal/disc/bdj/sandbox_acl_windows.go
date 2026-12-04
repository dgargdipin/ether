package bdj

import (
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	userenv          = windows.NewLazySystemDLL("userenv.dll")
	createProfile    = userenv.NewProc("CreateAppContainerProfile")
	deriveProfileSID = userenv.NewProc("DeriveAppContainerSidFromAppContainerName")
	deleteProfile    = userenv.NewProc("DeleteAppContainerProfile")

	// Serialize DACL read/modify/write across BD-J sessions sharing a bundle.
	aclMu sync.Mutex
)

type appContainer struct {
	name   *uint16
	sid    *windows.SID
	grants []aclGrant
}

type aclGrant struct {
	name       string
	handle     windows.Handle
	objectType windows.SE_OBJECT_TYPE
	close      bool
}

func newAppContainer() (*appContainer, error) {
	for _, proc := range []*windows.LazyProc{createProfile, deriveProfileSID, deleteProfile} {
		if err := proc.Find(); err != nil {
			return nil, fmt.Errorf("BD-J AppContainer API: %w", err)
		}
	}
	// Every session gets a new SID, including probes. It cannot reuse a SID
	// configured for loopback access or with preexisting filesystem grants.
	name, err := windows.UTF16PtrFromString("Ether.BDJ." + rand.Text())
	if err != nil {
		return nil, err
	}
	profile := &appContainer{name: name}
	sid := (*windows.SID)(nil)
	result, _, _ := createProfile.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(name)), 0, 0, uintptr(unsafe.Pointer(&sid)))
	if int32(result) < 0 {
		return nil, fmt.Errorf("CreateAppContainerProfile: %w", syscall.Errno(uint32(result)))
	}
	// Use the SID derived from the session profile name for process creation
	// and both sides of the ACL lifecycle.
	_ = windows.FreeSid(sid)
	result, _, _ = deriveProfileSID.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&profile.sid)))
	if int32(result) < 0 {
		return nil, errors.Join(fmt.Errorf("DeriveAppContainerSidFromAppContainerName: %w", syscall.Errno(uint32(result))), profile.close())
	}
	return profile, nil
}

func (p *appContainer) grant(path string, permissions windows.ACCESS_MASK) error {
	path16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	// Open the actual object for both update and cleanup, even if renamed.
	// OPEN_REPARSE_POINT prevents replacing the root with a junction while
	// preparing the grant.
	handle, err := windows.CreateFile(path16, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return fmt.Errorf("open BD-J ACL for %s: %w", path, err)
	}
	var stat windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(handle, &stat)
	if err == nil && stat.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		err = errors.New("unexpected reparse point")
	}
	if err != nil {
		windows.CloseHandle(handle)
		return fmt.Errorf("inspect BD-J ACL for %s: %w", path, err)
	}
	entry := windows.EXPLICIT_ACCESS{AccessPermissions: permissions, AccessMode: windows.GRANT_ACCESS}
	if stat.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		entry.Inheritance = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	if err := p.updateACL(handle, windows.SE_FILE_OBJECT, entry); err != nil {
		windows.CloseHandle(handle)
		return fmt.Errorf("grant BD-J ACL on %s: %w", path, err)
	}
	p.grants = append(p.grants, aclGrant{name: path, handle: handle, objectType: windows.SE_FILE_OBJECT, close: true})
	return nil
}

func (p *appContainer) grantWindowObject(name string, handle windows.Handle, permissions windows.ACCESS_MASK) error {
	entry := windows.EXPLICIT_ACCESS{AccessPermissions: permissions, AccessMode: windows.GRANT_ACCESS}
	if err := p.updateACL(handle, windows.SE_WINDOW_OBJECT, entry); err != nil {
		return fmt.Errorf("grant BD-J ACL on %s: %w", name, err)
	}
	p.grants = append(p.grants, aclGrant{name: name, handle: handle, objectType: windows.SE_WINDOW_OBJECT})
	return nil
}

func (p *appContainer) updateACL(handle windows.Handle, objectType windows.SE_OBJECT_TYPE, entry windows.EXPLICIT_ACCESS) error {
	aclMu.Lock()
	defer aclMu.Unlock()
	sd, err := windows.GetSecurityInfo(handle, objectType, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if dacl == nil {
		return errors.New("BD-J requires a non-null DACL")
	}
	entry.Trustee = windows.TRUSTEE{
		TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_UNKNOWN,
		TrusteeValue: windows.TrusteeValueFromSID(p.sid),
	}
	updated, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{entry}, dacl)
	if err != nil {
		return err
	}
	return windows.SetSecurityInfo(handle, objectType, windows.DACL_SECURITY_INFORMATION, nil, nil, updated, nil)
}

func (p *appContainer) close() error {
	var err error
	for i := len(p.grants) - 1; i >= 0; i-- {
		grant := p.grants[i]
		if revoke := p.updateACL(grant.handle, grant.objectType, windows.EXPLICIT_ACCESS{AccessMode: windows.REVOKE_ACCESS}); revoke != nil {
			err = errors.Join(err, fmt.Errorf("revoke BD-J ACL on %s: %w", grant.name, revoke))
		}
		if grant.close {
			windows.CloseHandle(grant.handle)
		}
	}
	result, _, _ := deleteProfile.Call(uintptr(unsafe.Pointer(p.name)))
	if int32(result) < 0 {
		err = errors.Join(err, fmt.Errorf("DeleteAppContainerProfile: %w", syscall.Errno(uint32(result))))
	}
	if p.sid != nil {
		_ = windows.FreeSid(p.sid)
	}
	return err
}

func makeLowIntegrity(path string) error {
	sd, err := windows.SecurityDescriptorFromString("S:(ML;OICI;NW;;;LW)")
	if err != nil {
		return err
	}
	sacl, _, err := sd.SACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.LABEL_SECURITY_INFORMATION, nil, nil, nil, sacl)
}
