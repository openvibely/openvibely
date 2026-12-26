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
	key, err := privateGrantKey(dir, xKeyFile, existing)
	if err != nil {
		return "", errors.New(err.Error() + " Alternatively, set the original OV_X_GRANT_KEY and restart.")
	}
	return key, nil
}

func privateGrantKey(dir, filename string, existing bool) (string, error) {
	path := filepath.Join(dir, filename)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if existing {
			return "", errors.New("Credentials already exist. Restore " + filename + " in the app data directory and restart.")
		}
		if err = publishGrantKey(dir, path); err != nil && !errors.Is(err, os.ErrExist) {
			return "", errors.New("Cannot create " + filename + ". Check app data directory permissions and restart.")
		}
		info, err = os.Lstat(path)
	}
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return "", errors.New("Check " + filename + " in the app data directory. Use a private regular file (mode 0600) and restart.")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", errors.New("Cannot open " + filename + ". Check file permissions and restart.")
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", errors.New("Cannot verify " + filename + ". Check the original file and restart.")
	}
	b, err := io.ReadAll(io.LimitReader(f, 65))
	if err != nil || len(b) == 0 || len(b) > 64 {
		return "", errors.New("Cannot read " + filename + ". Restore the original key and restart.")
	}
	return string(b), nil
}

// Publish a complete private file without overwriting a concurrent startup's key.
func publishGrantKey(dir, path string) error {
	var key [32]byte
	rand.Read(key[:])
	f, err := os.CreateTemp(dir, ".channel-grant-*")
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
