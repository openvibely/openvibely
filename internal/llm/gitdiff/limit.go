package gitdiff

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Display limits match GitHub's pull request diff limits.
const (
	MaxFileBytes  = 500 << 10
	MaxFileLines  = 20000
	MaxTotalBytes = 1 << 20
	MaxTotalLines = 20000
	MaxFiles      = 300

	// TooLargeMarker replaces the hunks of a file that exceeds a limit. Tracked
	// files append their line counts: "<marker> +<adds> -<dels>".
	TooLargeMarker = "# openvibely: diff too large to display"
	omittedPrefix  = "# openvibely: files omitted: "
)

// OmittedFiles reports how many files a limited diff left out entirely. The
// count is only trusted as the final line, which diff content cannot produce.
func OmittedFiles(diff string) int {
	diff = strings.TrimSuffix(diff, "\n")
	last := diff[strings.LastIndexByte(diff, '\n')+1:]
	rest, ok := strings.CutPrefix(last, omittedPrefix)
	if !ok {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(rest))
	return n
}

// Limiter assembles a unified diff while enforcing the display limits. At most
// one file's content (MaxFileBytes) is buffered beyond the accepted output.
type Limiter struct {
	out        strings.Builder
	block      []byte
	headerLen  int
	inHeader   bool
	inFile     bool
	tooLarge   bool
	fileBytes  int
	fileLines  int
	fileAdds   int
	fileDels   int
	totalBytes int
	totalLines int
	exhausted  bool
	files      int
	omitted    int
}

func NewLimiter() *Limiter { return &Limiter{} }

func (l *Limiter) fileSlots() bool { return l.files < MaxFiles }

// ReadFrom consumes unified diff text line by line.
func (l *Limiter) ReadFrom(r io.Reader) (int64, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var n int64
	lineStart := true
	for {
		piece, err := br.ReadSlice('\n')
		n += int64(len(piece))
		if len(piece) > 0 {
			l.add(piece, lineStart)
			lineStart = piece[len(piece)-1] == '\n'
		}
		if err == nil || errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err == io.EOF {
			return n, nil
		}
		return n, err
	}
}

// WriteString consumes unified diff text that is already in memory.
func (l *Limiter) WriteString(s string) {
	l.ReadFrom(strings.NewReader(s))
}

func (l *Limiter) add(piece []byte, lineStart bool) {
	if lineStart && bytes.HasPrefix(piece, []byte("diff --git ")) {
		l.endFile()
		if !l.fileSlots() {
			l.omitted++
			l.inFile, l.tooLarge = true, true
			l.block = l.block[:0]
			l.files++
			return
		}
		l.files++
		l.inFile, l.inHeader, l.tooLarge = true, true, false
		l.block = append(l.block[:0], piece...)
		l.headerLen = len(l.block)
		l.fileBytes, l.fileLines, l.fileAdds, l.fileDels = 0, 0, 0, 0
		return
	}
	if !l.inFile {
		if l.totalBytes+len(piece) <= MaxTotalBytes {
			l.totalBytes += len(piece)
			l.out.Write(piece)
		}
		return
	}
	if l.files > MaxFiles {
		return
	}
	if l.inHeader {
		if lineStart && bytes.HasPrefix(piece, []byte("@@")) {
			l.inHeader = false
		} else {
			l.block = append(l.block, piece...)
			l.headerLen = len(l.block)
			return
		}
	}
	if lineStart {
		l.fileLines++
		switch piece[0] {
		case '+':
			l.fileAdds++
		case '-':
			l.fileDels++
		}
	}
	l.fileBytes += len(piece)
	if l.tooLarge {
		return
	}
	overTotal := l.exhausted || l.totalBytes+l.fileBytes > MaxTotalBytes || l.totalLines+l.fileLines > MaxTotalLines
	if overTotal || l.fileBytes > MaxFileBytes || l.fileLines > MaxFileLines {
		l.tooLarge = true
		l.exhausted = l.exhausted || overTotal
		l.block = l.block[:l.headerLen]
		return
	}
	l.block = append(l.block, piece...)
}

func (l *Limiter) endFile() {
	if !l.inFile {
		return
	}
	l.inFile = false
	if l.files > MaxFiles {
		return
	}
	if l.tooLarge {
		l.out.Write(l.block[:l.headerLen])
		if l.headerLen > 0 && l.block[l.headerLen-1] != '\n' {
			l.out.WriteByte('\n')
		}
		fmt.Fprintf(&l.out, "%s +%d -%d\n", TooLargeMarker, l.fileAdds, l.fileDels)
	} else {
		l.out.Write(l.block)
		l.totalBytes += l.fileBytes
		l.totalLines += l.fileLines
	}
	l.block = l.block[:0]
}

// String finishes the diff and returns it.
func (l *Limiter) String() string {
	l.endFile()
	out := l.out.String()
	if l.omitted > 0 {
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		out += omittedPrefix + strconv.Itoa(l.omitted) + "\n"
	}
	return out
}

// Limit applies the display limits to an already captured diff.
func Limit(diff string) string {
	l := NewLimiter()
	l.WriteString(diff)
	return l.String()
}

// AddUntracked appends a synthetic new-file diff for relPath, reading the file
// only when its content can still be shown.
func (l *Limiter) AddUntracked(workDir, relPath string) {
	absPath := filepath.Join(workDir, relPath)
	// Never follow a worktree symlink or open a pipe when previewing new files.
	info, err := os.Lstat(absPath)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	if !l.fileSlots() {
		l.omitted++
		return
	}
	header := fmt.Sprintf("\ndiff --git %s %s\nnew file mode 100644\n", QuoteHeaderPath("a/", relPath), QuoteHeaderPath("b/", relPath))
	if l.exhausted || info.Size() > MaxFileBytes {
		l.WriteString(header + TooLargeMarker + "\n")
		return
	}
	f, err := os.Open(absPath)
	if err != nil {
		return
	}
	defer f.Close()
	head := make([]byte, 8000)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return
	}
	if isBinaryContent(head[:n]) {
		l.WriteString(newFileDiff(relPath, head[:n]))
		return
	}
	rest, err := io.ReadAll(io.LimitReader(f, MaxFileBytes))
	if err != nil {
		return
	}
	l.WriteString(newFileDiff(relPath, append(head[:n], rest...)))
}

// RunGit streams the command's stdout through the limiter.
func (l *Limiter) RunGit(cmd *exec.Cmd) error {
	var stderr bytes.Buffer
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 4 << 10}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	_, readErr := l.ReadFrom(stdout)
	if readErr != nil {
		io.Copy(io.Discard, stdout)
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return readErr
}

type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

// ParseTooLargeMarker reports whether line is a too-large marker. counted is
// false for unread untracked files, whose marker carries no line counts.
func ParseTooLargeMarker(line string) (adds, dels int, counted, ok bool) {
	rest, found := strings.CutPrefix(line, TooLargeMarker)
	if !found {
		return 0, 0, false, false
	}
	n, _ := fmt.Sscanf(rest, " +%d -%d", &adds, &dels)
	return adds, dels, n == 2, true
}
