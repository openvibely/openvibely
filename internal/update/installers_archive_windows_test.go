//go:build windows

package update

import (
	"os"

	"golang.org/x/sys/windows"
)

// os.Open omits FILE_SHARE_DELETE on Windows. This test needs to replace the
// pathname while keeping the original file open to exercise descriptor-based
// extraction, so explicitly permit renaming this fixture's file.
func openPackageFileForRename(name string) (*os.File, error) {
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(path, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), name), nil
}
