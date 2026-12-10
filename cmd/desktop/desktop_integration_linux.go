//go:build linux

package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"

	desktopicons "github.com/openvibely/openvibely/assets/desktop/icons"
)

const installDesktopFlag = "--install-desktop"

func handleDesktopIntegrationCommand(args []string) (bool, error) {
	if len(args) != 2 || args[1] != installDesktopFlag {
		return false, nil
	}
	return true, installLinuxDesktopIntegration()
}

var linuxDesktopIconSizes = []string{"16", "24", "32", "48", "64", "128", "256", "512", "1024"}

type linuxDesktopPaths struct {
	dataHome              string
	binHome               string
	sourceExecutable      string
	destinationExecutable string
	desktopPath           string
	iconThemePath         string
}

func resolveLinuxDesktopPaths() (linuxDesktopPaths, error) {
	var paths linuxDesktopPaths
	home, err := os.UserHomeDir()
	if err != nil {
		return paths, fmt.Errorf("resolve home directory: %w", err)
	}
	paths.dataHome = strings.TrimSpace(os.Getenv("XDG_DATA_HOME"))
	if paths.dataHome == "" {
		paths.dataHome = filepath.Join(home, ".local", "share")
	}
	paths.binHome = strings.TrimSpace(os.Getenv("XDG_BIN_HOME"))
	if paths.binHome == "" {
		paths.binHome = filepath.Join(home, ".local", "bin")
	}

	paths.sourceExecutable, err = os.Executable()
	if err != nil {
		return paths, fmt.Errorf("locate OpenVibely executable: %w", err)
	}
	if resolved, resolveErr := filepath.EvalSymlinks(paths.sourceExecutable); resolveErr == nil {
		paths.sourceExecutable = resolved
	}
	paths.destinationExecutable = filepath.Join(paths.binHome, "openvibely-desktop")
	paths.desktopPath = filepath.Join(paths.dataHome, "applications", desktopAppID+".desktop")
	paths.iconThemePath = filepath.Join(paths.dataHome, "icons", "hicolor")
	return paths, nil
}

// ensureDesktopIntegration installs the .desktop entry and hicolor icons on a
// normal launch when they are missing or stale. The Linux release artifact is
// a bare executable in a tarball, so without this the shell has no desktop
// entry to match the window against and the dock shows a generic gear icon.
// A same-size installed executable is left untouched; --install-desktop
// forces a fresh copy.
func ensureDesktopIntegration() error {
	if installed, err := linuxDesktopIntegrationInstalled(); err == nil && installed {
		return nil
	}
	return installLinuxDesktopIntegrationInternal(false)
}

func linuxDesktopIntegrationInstalled() (bool, error) {
	paths, err := resolveLinuxDesktopPaths()
	if err != nil {
		return false, err
	}
	if filepath.Clean(paths.sourceExecutable) != filepath.Clean(paths.destinationExecutable) {
		if !sameLinuxDesktopFileSize(paths.sourceExecutable, paths.destinationExecutable) {
			return false, nil
		}
	}
	if info, statErr := os.Stat(paths.desktopPath); statErr != nil || info.Size() == 0 {
		return false, nil
	}
	for _, size := range linuxDesktopIconSizes {
		iconPath := filepath.Join(paths.iconThemePath, size+"x"+size, "apps", desktopAppID+".png")
		if info, statErr := os.Stat(iconPath); statErr != nil || info.Size() == 0 {
			return false, nil
		}
	}
	return true, nil
}

func sameLinuxDesktopFileSize(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && infoA.Size() == infoB.Size() && infoA.Size() > 0
}

func installLinuxDesktopIntegration() error {
	return installLinuxDesktopIntegrationInternal(true)
}

func installLinuxDesktopIntegrationInternal(forceCopy bool) error {
	paths, err := resolveLinuxDesktopPaths()
	if err != nil {
		return err
	}
	dataHome := paths.dataHome
	sourceExecutable := paths.sourceExecutable
	destinationExecutable := paths.destinationExecutable
	desktopPath := paths.desktopPath
	iconThemePath := paths.iconThemePath
	escapedExecutable, err := escapeDesktopExec(destinationExecutable)
	if err != nil {
		return fmt.Errorf("prepare application-menu entry: %w", err)
	}
	desktopEntry := fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=OpenVibely
Comment=OpenVibely desktop application
Exec="%s"
Icon=%[2]s
Terminal=false
Categories=Development;Utility;
StartupWMClass=%[2]s
`, escapedExecutable, desktopAppID)

	if filepath.Clean(sourceExecutable) != filepath.Clean(destinationExecutable) &&
		(forceCopy || !sameLinuxDesktopFileSize(sourceExecutable, destinationExecutable)) {
		if err := copyLinuxDesktopFile(sourceExecutable, destinationExecutable, 0o755); err != nil {
			return fmt.Errorf("install OpenVibely executable: %w", err)
		}
	}

	for _, size := range linuxDesktopIconSizes {
		icon, readErr := desktopicons.LinuxIconFiles.ReadFile("linux/" + size + "x" + size + ".png")
		if readErr != nil {
			return fmt.Errorf("read %spx application icon: %w", size, readErr)
		}
		iconPath := filepath.Join(iconThemePath, size+"x"+size, "apps", desktopAppID+".png")
		if err := writeLinuxDesktopFile(iconPath, icon, 0o644); err != nil {
			return fmt.Errorf("install %spx application icon: %w", size, err)
		}
	}

	if err := writeLinuxDesktopFile(desktopPath, []byte(desktopEntry), 0o644); err != nil {
		return fmt.Errorf("install application-menu entry: %w", err)
	}

	var iconCacheErr error
	if updateIconCache, lookupErr := exec.LookPath("gtk-update-icon-cache"); lookupErr == nil {
		if err := exec.Command(updateIconCache, "-q", "-t", "-f", iconThemePath).Run(); err != nil {
			iconCacheErr = fmt.Errorf("refresh application icon cache: %w", err)
		}
	}
	if updateDatabase, lookupErr := exec.LookPath("update-desktop-database"); lookupErr == nil {
		_ = exec.Command(updateDatabase, filepath.Dir(desktopPath)).Run()
	}
	if iconCacheErr != nil {
		return iconCacheErr
	}
	if forceCopy {
		fmt.Printf("Installed OpenVibely desktop integration in %s\n", dataHome)
	}
	return nil
}

func escapeDesktopExec(value string) (string, error) {
	for _, character := range value {
		if character == '=' || unicode.IsControl(character) {
			return "", fmt.Errorf("executable path contains unsupported character %q", character)
		}
	}
	replacer := strings.NewReplacer(`\`, `\\\\`, `"`, `\"`, "`", "\\`", `$`, `\\$`, `%`, `%%`)
	return replacer.Replace(value), nil
}

func copyLinuxDesktopFile(source, destination string, mode os.FileMode) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	return publishLinuxDesktopFile(destination, mode, func(output *os.File) error {
		_, err := io.Copy(output, input)
		return err
	})
}

func writeLinuxDesktopFile(destination string, data []byte, mode os.FileMode) error {
	return publishLinuxDesktopFile(destination, mode, func(output *os.File) error {
		_, err := output.Write(data)
		return err
	})
}

func publishLinuxDesktopFile(destination string, mode os.FileMode, write func(*os.File) error) (err error) {
	directory := filepath.Dir(destination)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, ".openvibely-install-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer func() {
		_ = os.Remove(temporaryPath)
	}()
	if err := temporary.Chmod(mode); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := write(temporary); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryPath, destination)
}
