//go:build windows

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package session

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// Windows has no O_NOFOLLOW. O_EXCL on creation still refuses an existing
// symlink, and the pre-read Lstat check rejects a link before it can be read.
const gateKeyNoFollow = 0

func openGateKeyReadOnly(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY, 0)
}

// gateKeyLinkRefused reports whether the destination volume refused the hard
// link that installs the gate key. ERROR_NOT_SUPPORTED and
// ERROR_CALL_NOT_IMPLEMENTED already read as errors.ErrUnsupported, so a volume
// without hard links needs no further mapping here.
func gateKeyLinkRefused(err error) bool {
	return errors.Is(err, errors.ErrUnsupported)
}

func gateKeyOwnedByCurrentUser(path string, _ os.FileInfo) error {
	descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("receipt: read gate key %s owner: %w", path, err)
	}
	if descriptor == nil {
		return fmt.Errorf("receipt: gate key %s has no owner", path)
	}
	owner, _, err := descriptor.Owner()
	if err != nil {
		return fmt.Errorf("receipt: read gate key %s owner: %w", path, err)
	}
	current, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("receipt: read current user: %w", err)
	}
	if !owner.Equals(current.User.Sid) {
		return fmt.Errorf("receipt: gate key %s is not owned by the current user", path)
	}
	return nil
}
