// Package repokey identifies which repository a project is a copy of.
package repokey

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Normalize reduces a git remote to host/path, e.g. github.com/acme/foo.
// Local paths and unparseable values have no key.
func Normalize(raw string) string {
	s := strings.TrimSpace(raw)
	var host, path string
	if i := strings.Index(s, "://"); i > 0 {
		u, err := url.Parse(s)
		if err != nil || u.Scheme == "file" {
			return ""
		}
		host, path = u.Hostname(), u.Path
	} else if at := strings.Index(s, "@"); at > 0 && !strings.Contains(s[:at], "/") {
		remote := s[at+1:]
		if literal, ok := strings.CutPrefix(remote, "["); ok {
			// Colons inside a bracketed IPv6 host are part of the address.
			host, path, _ = strings.Cut(literal, "]:")
		} else {
			host, path, _ = strings.Cut(remote, ":")
		}
		if strings.ContainsAny(host, "[]/") {
			return ""
		}
	} else {
		return ""
	}
	host = strings.ToLower(strings.TrimSpace(host))
	path = strings.Trim(strings.TrimSuffix(strings.Trim(strings.TrimSpace(path), "/"), ".git"), "/")
	if host == "" || path == "" {
		return ""
	}
	return host + "/" + path
}

// For returns the key of a project: its saved repository URL, else the
// repository's upstream remote, else its origin remote.
func For(repoURL, repoPath string) string {
	return Normalize(RemoteURL(repoURL, repoPath))
}

// RemoteURL returns the configured URL used for repository identity. It may
// contain credentials; callers must sanitize it before exposing or forwarding it.
func RemoteURL(repoURL, repoPath string) string {
	if Normalize(repoURL) != "" {
		return strings.TrimSpace(repoURL)
	}
	if repoPath == "" {
		return ""
	}
	remotes := gitRemotes(repoPath)
	for _, name := range []string{"upstream", "origin"} {
		if Normalize(remotes[name]) != "" {
			return remotes[name]
		}
	}
	return ""
}

// gitRemotes uses Git to honor quoting, includes, and worktree configuration.
func gitRemotes(repoPath string) map[string]string {
	remotes, _ := readGitRemotes(repoPath)
	return remotes
}

func resolveIdentity(repoURL, repoPath string) (string, error) {
	if key := Normalize(repoURL); key != "" {
		return key, nil
	}
	remotes, err := readGitRemotes(repoPath)
	if err != nil {
		return "", err
	}
	if key := Normalize(remotes["upstream"]); key != "" {
		return key, nil
	}
	return Normalize(remotes["origin"]), nil
}

// readGitRemotes bounds both config reads together. Missing repositories and unset
// remotes are empty results; malformed or inaccessible config remains an error
// so the background cache retains its previous identity and retries.
func readGitRemotes(repoPath string) (map[string]string, error) {
	if repoPath == "" {
		return nil, nil
	}
	if _, err := os.Stat(filepath.Join(repoPath, ".git")); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out := map[string]string{}
	for _, name := range []string{"upstream", "origin"} {
		cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "config", "--includes", "--get", "remote."+name+".url")
		cmd.WaitDelay = time.Second
		data, err := cmd.Output()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				continue
			}
			return nil, err
		}
		if strings.TrimSpace(string(data)) == "" {
			out[name] = ""
			continue
		}
		// Ask Git for the effective fetch URL so url.<base>.insteadOf rewrites
		// are applied; pushInsteadOf is not consulted for fetch identity.
		fetch := exec.CommandContext(ctx, "git", "-C", repoPath, "remote", "get-url", name)
		fetch.WaitDelay = time.Second
		data, err = fetch.Output()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, err
		}
		out[name] = strings.TrimSpace(string(data))
		if Normalize(out[name]) != "" {
			break
		}
	}
	return out, nil
}
