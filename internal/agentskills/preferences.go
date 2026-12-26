package agentskills

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/openvibely/openvibely/pkg/agenttools"
)

// SkillEnabledPreference reads a user preference stored outside the skill package.
// Missing or invalid preferences leave the declaration's default in effect.
func SkillEnabledPreference(skillPath string) *bool {
	enabled, _ := agenttools.RunFileRead(context.Background(), func(ctx context.Context) (*bool, error) {
		return skillPreference(ctx, skillPath)
	})
	return enabled
}

func skillPreference(ctx context.Context, skillPath string) (*bool, error) {
	path := filepath.Join(filepath.Dir(filepath.Dir(skillPath)), ".preferences", strings.ToLower(filepath.Base(filepath.Dir(skillPath)))+".enabled")
	data, err := agenttools.ReadRegularFile(ctx, path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	enabled, err := strconv.ParseBool(strings.TrimSpace(string(data)))
	if err != nil {
		return nil, nil
	}
	return &enabled, nil
}

// SetSkillEnabledPreference persists a standalone skill preference without
// changing app-owned files. Atomic replacement preserves it across startup sync.
func SetSkillEnabledPreference(root, key string, enabled bool) error {
	if root == "" || !isValidSlug(key) {
		return fmt.Errorf("invalid skill preference target")
	}
	dir := filepath.Join(root, SkillsDir, ".preferences")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".enabled-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(strconv.FormatBool(enabled) + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, strings.ToLower(key)+".enabled"))
}
