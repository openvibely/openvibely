package gitdiff

import (
	"fmt"
	"os/exec"
	"strings"

	"github.com/openvibely/openvibely/internal/applog"
)

// Capture runs `git diff HEAD` in the given directory to capture
// all uncommitted changes made during task execution. Returns the diff
// output or empty string if no changes or git is not available.
func Capture(workDir string) string {
	if workDir == "" {
		return ""
	}
	// First check if this is a git repo
	checkCmd := exec.Command("git", "rev-parse", "--is-inside-work-tree")
	checkCmd.Dir = workDir
	if err := checkCmd.Run(); err != nil {
		return ""
	}

	// Capture both staged and unstaged changes. Pin the standard a/ and b/
	// prefixes so user settings such as diff.mnemonicPrefix (c/, w/, i/, o/)
	// or diff.noPrefix do not change the path headers we parse.
	limiter := NewLimiter()
	cmd := exec.Command("git", "diff", "--src-prefix=a/", "--dst-prefix=b/", "HEAD")
	cmd.Dir = workDir
	if err := limiter.RunGit(cmd); err != nil {
		// If HEAD doesn't exist (new repo), try just `git diff`
		limiter = NewLimiter()
		cmd2 := exec.Command("git", "diff", "--src-prefix=a/", "--dst-prefix=b/")
		cmd2.Dir = workDir
		if err := limiter.RunGit(cmd2); err != nil {
			applog.Infof("[agent-svc] captureGitDiff error: %v", err)
			return ""
		}
	}

	// Also capture untracked files with full diff content
	// Use -z so names are emitted verbatim (no core.quotePath escaping) and
	// split on NUL only, preserving any leading/trailing whitespace in names.
	untrackedCmd := exec.Command("git", "ls-files", "--others", "--exclude-standard", "-z")
	untrackedCmd.Dir = workDir
	untrackedOut, _ := untrackedCmd.Output()

	for _, f := range strings.Split(string(untrackedOut), "\x00") {
		if f != "" {
			limiter.AddUntracked(workDir, f)
		}
	}
	return limiter.String()
}

// newFileDiff formats content as an all-additions diff for a new file.
func newFileDiff(relPath string, content []byte) string {
	if isBinaryContent(content) {
		return fmt.Sprintf("\ndiff --git %s %s\nnew file mode 100644\nBinary files /dev/null and %s differ\n", QuoteHeaderPath("a/", relPath), QuoteHeaderPath("b/", relPath), QuoteHeaderPath("b/", relPath))
	}

	lines := strings.Split(string(content), "\n")
	// Remove trailing empty line from Split if file ends with newline
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return fmt.Sprintf("\ndiff --git %s %s\nnew file mode 100644\n", QuoteHeaderPath("a/", relPath), QuoteHeaderPath("b/", relPath))
	}

	var buf strings.Builder
	buf.WriteString(fmt.Sprintf("\ndiff --git %s %s\n", QuoteHeaderPath("a/", relPath), QuoteHeaderPath("b/", relPath)))
	buf.WriteString("new file mode 100644\n")
	buf.WriteString("--- /dev/null\n")
	buf.WriteString(fmt.Sprintf("+++ %s\n", QuoteHeaderPath("b/", relPath)))
	buf.WriteString(fmt.Sprintf("@@ -0,0 +1,%d @@\n", len(lines)))
	for _, l := range lines {
		buf.WriteString("+" + l + "\n")
	}

	return buf.String()
}

// QuoteHeaderPath returns prefix+path as it must appear in a generated diff
// header. Like git, names containing control characters, double quotes, or
// backslashes are wrapped in double quotes with C-style escapes so the header
// stays on one line and parses back to the exact filename bytes. Other names,
// including ones with spaces or accented characters, are emitted verbatim.
func QuoteHeaderPath(prefix, path string) string {
	name := prefix + path
	needsQuote := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || c == 0x7f || c == '"' || c == '\\' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return name
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch c {
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\v':
			b.WriteString(`\v`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			if c < 0x20 || c == 0x7f {
				b.WriteString(fmt.Sprintf(`\%03o`, c))
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// isBinaryContent checks if the content appears to be binary by looking for null bytes
// in the first 8000 bytes (same heuristic as git).
func isBinaryContent(data []byte) bool {
	checkLen := len(data)
	if checkLen > 8000 {
		checkLen = 8000
	}
	for i := 0; i < checkLen; i++ {
		if data[i] == 0 {
			return true
		}
	}
	return false
}
