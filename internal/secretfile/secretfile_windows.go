package secretfile

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"
	"unsafe"
)

var (
	advapi32             = syscall.NewLazyDLL("advapi32.dll")
	getNamedSecurityInfo = advapi32.NewProc("GetNamedSecurityInfoW")
	getACE               = advapi32.NewProc("GetAce")
)

// acl and ace mirror the Windows ACL and ACCESS_ALLOWED_ACE layouts.
type acl struct {
	revision, sbz1    byte
	size, count, sbz2 uint16
}

type ace struct {
	kind, flags byte
	size        uint16
	mask        uint32
	sidStart    uint32
}

const (
	seFileObject        = 1
	daclSecurityInfo    = 4
	inheritOnlyACE      = 0x08
	fileReadData        = 0x00000001
	writeDAC            = 0x00040000
	writeOwner          = 0x00080000
	genericAll          = 0x10000000
	genericRead         = 0x80000000
	grantsRead          = fileReadData | writeDAC | writeOwner | genericAll | genericRead
	accessDeniedACE     = 1
	accessDeniedObject  = 6
	accessDeniedCallbak = 10
)

// checkPrivate rejects a file whose ACL lets anyone read it besides the current
// user, SYSTEM and Administrators, who can read any file anyway. Windows mode
// bits say nothing about this.
func checkPrivate(path string, _ fs.FileInfo) error {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	var dacl *acl
	var descriptor syscall.Handle
	if code, _, _ := getNamedSecurityInfo.Call(uintptr(unsafe.Pointer(name)), seFileObject, daclSecurityInfo,
		0, 0, uintptr(unsafe.Pointer(&dacl)), 0, uintptr(unsafe.Pointer(&descriptor))); code != 0 {
		return fmt.Errorf("cannot read its permissions: %w", syscall.Errno(code))
	}
	defer syscall.LocalFree(descriptor)
	me, err := currentUserSID()
	if err != nil {
		return fmt.Errorf("cannot identify the current user: %w", err)
	}
	// S-1-3-4 is OWNER RIGHTS.
	allowed := map[string]bool{me: true, "S-1-5-18": true, "S-1-5-32-544": true, "S-1-3-4": true}
	open := errors.New(`others can read it; run icacls <file> /inheritance:r /grant:r "%USERNAME%:F"`)
	if dacl == nil {
		return open
	}
	for i := range int(dacl.count) {
		var entry *ace
		if ok, _, err := getACE.Call(uintptr(unsafe.Pointer(dacl)), uintptr(i), uintptr(unsafe.Pointer(&entry))); ok == 0 {
			return fmt.Errorf("cannot read its permissions: %w", err)
		}
		switch entry.kind {
		case accessDeniedACE, accessDeniedObject, accessDeniedCallbak:
			continue
		}
		if entry.flags&inheritOnlyACE != 0 || entry.mask&grantsRead == 0 {
			continue
		}
		sid, err := (*syscall.SID)(unsafe.Pointer(&entry.sidStart)).String()
		if err != nil || !allowed[sid] {
			return open
		}
	}
	return nil
}

func currentUserSID() (string, error) {
	token, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return "", err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", err
	}
	return user.User.Sid.String()
}
