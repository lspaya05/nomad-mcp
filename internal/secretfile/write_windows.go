package secretfile

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// restrict replaces the file's inherited ACL with full access for the current
// user alone. Windows mode bits do nothing.
func restrict(path string) error {
	me, err := currentUserSID()
	if err != nil {
		return fmt.Errorf("cannot identify the current user: %w", err)
	}
	// P: protected from inheritance.
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + me + ")")
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}
