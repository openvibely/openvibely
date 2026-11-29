//go:build !windows

package update

import "os"

func openPackageFileForRename(name string) (*os.File, error) {
	return os.Open(name)
}
