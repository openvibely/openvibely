//go:build !windows

package testutil

import "os/exec"

func waitForNativeBrowserChildren(cmd *exec.Cmd) error { return nil }
