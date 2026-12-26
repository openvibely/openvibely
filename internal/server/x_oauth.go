package server

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/openvibely/openvibely/internal/config"
)

// Only deployment configuration and the bound listener determine the redirect.
// Never use Host or forwarding headers to build the authorization URL.
func xCallbackURL(cfg *config.Config, localURL string) string {
	if override := os.Getenv("OV_X_REDIRECT_URI"); override != "" {
		return override
	}
	origin := cfg.AppBaseURL
	if origin == "" {
		// An invalid configured origin must not silently fall back to loopback.
		if os.Getenv("APP_BASE_URL") != "" {
			return ""
		}
		origin = localURL
	}
	return strings.TrimSuffix(origin, "/") + "/channels/x/oauth/callback"
}

const xKeyFile = "x-grant.key"

func xGrantKey(dir string, existing bool) (string, error) {
	if explicit := os.Getenv("OV_X_GRANT_KEY"); explicit != "" {
		return explicit, nil
	}
	path := filepath.Join(dir, xKeyFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if existing {
			return "", errors.New("X credentials already exist. Restore x-grant.key in the app data directory or set the original OV_X_GRANT_KEY and restart.")
		}
		if err = publishXKey(dir, path); err != nil && !errors.Is(err, os.ErrExist) {
			return "", errors.New("Cannot create x-grant.key. Check app data directory permissions or set OV_X_GRANT_KEY and restart.")
		}
		info, err = os.Lstat(path)
	}
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return "", errors.New("Check x-grant.key in the app data directory. Use a private regular file (mode 0600) and restart.")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", errors.New("Cannot open x-grant.key. Check file permissions or set the original OV_X_GRANT_KEY and restart.")
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", errors.New("Cannot verify x-grant.key. Check the original file and restart.")
	}
	b, err := io.ReadAll(io.LimitReader(f, 65))
	if err != nil || len(b) == 0 || len(b) > 64 {
		return "", errors.New("Cannot read x-grant.key. Restore the original key or set OV_X_GRANT_KEY and restart.")
	}
	return string(b), nil
}

// Publish a complete private file without overwriting a concurrent startup's key.
func publishXKey(dir, path string) error {
	var key [32]byte
	rand.Read(key[:])
	f, err := os.CreateTemp(dir, ".x-grant-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.WriteString(base64.StdEncoding.EncodeToString(key[:])); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Link(f.Name(), path)
}
