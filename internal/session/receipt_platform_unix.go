//go:build !windows

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package session

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// gateKeyNoFollow makes the kernel reject a symlink at the final path instead
// of following it. The gate key is a local secret, so a link planted in OCR_HOME
// must never be treated as the key.
const gateKeyNoFollow = unix.O_NOFOLLOW

func openGateKeyReadOnly(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|gateKeyNoFollow, 0)
}

func gateKeyOwnedByCurrentUser(path string, info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("receipt: gate key %s ownership is unavailable", path)
	}
	if int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("receipt: gate key %s is owned by uid %d, not the current uid %d", path, stat.Uid, os.Geteuid())
	}
	return nil
}
