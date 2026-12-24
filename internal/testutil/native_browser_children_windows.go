package testutil

import (
	"fmt"
	"os/exec"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// WebView2 can still be flushing its profile after the Wails host exits.
// Wait for that host's browser before removing any part of its user data.
func waitForNativeBrowserChildren(cmd *exec.Cmd) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if entry.ParentProcessID != uint32(cmd.Process.Pid) || !strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), "msedgewebview2.exe") {
			continue
		}
		process, openErr := windows.OpenProcess(windows.SYNCHRONIZE, false, entry.ProcessID)
		if openErr == windows.ERROR_INVALID_PARAMETER { // Already exited.
			continue
		}
		if openErr != nil {
			return openErr
		}
		status, waitErr := windows.WaitForSingleObject(process, 30000)
		windows.CloseHandle(process)
		if waitErr != nil {
			return waitErr
		}
		if status != windows.WAIT_OBJECT_0 {
			return fmt.Errorf("WebView2 process %d did not exit after native host shutdown", entry.ProcessID)
		}
	}
	if err != windows.ERROR_NO_MORE_FILES {
		return err
	}
	return nil
}
