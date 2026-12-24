package main

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// cloneTree clones srcDir to dstDir with one clonefile(2). The clone shares blocks with srcDir
// copy-on-write, so writes into dstDir never reach srcDir. It fails with ENOTSUP off APFS.
func cloneTree(srcDir, dstDir string) error {
	_, statErr := os.Lstat(dstDir)
	err := unix.Clonefile(srcDir, dstDir, unix.CLONE_NOFOLLOW)
	if err != nil && errors.Is(statErr, fs.ErrNotExist) {
		// Leave no partial clone behind for the copy fallback.
		_ = os.RemoveAll(dstDir)
	}
	return err
}
