package agenttools

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// SearchOptions preserves each caller's directory policy and output limits.
// AllowFile is an additional restriction; context authorization always applies.
type SearchOptions struct {
	FileSystem       FileSystem
	Include          string
	MaxResults       int
	MaxLineLength    int
	SkipDirectory    func(string) bool
	AllowFile        func(string) bool
	DisplayPath      func(string) string
	IgnoreWalkErrors bool
}

var searchBinaryExtensions = map[string]bool{
	".exe": true, ".bin": true, ".so": true, ".dylib": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true,
	".zip": true, ".tar": true, ".gz": true, ".pdf": true,
	".wasm": true, ".o": true, ".a": true,
}

const (
	binaryCheckSize     = 8 * 1024
	binaryTailCheckSize = 32 * 1024
)

// SearchFiles searches without following directory symlinks. Every discovered file
// passes both the caller's scope policy and the current managed-file authorization
// before its contents are read. Files are streamed line by line, and files
// containing NUL bytes are skipped as binary.
func SearchFiles(ctx context.Context, root, pattern string, opts SearchOptions) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid pattern %q: %w", pattern, err)
	}
	if opts.Include != "" {
		// path.Match checks the entire pattern even after a prefix mismatch.
		// Normalize Windows separators so backslashes aren't treated as escapes.
		if _, err := path.Match(filepath.ToSlash(opts.Include), ""); err != nil {
			return nil, fmt.Errorf("invalid include glob %q: %w", opts.Include, filepath.ErrBadPattern)
		}
	}
	if opts.FileSystem == nil {
		opts.FileSystem = localFileSystem{}
	}
	s := fileSearcher{
		ctx:          ctx,
		re:           re,
		literals:     literalAlternatives(pattern),
		opts:         opts,
		reader:       bufio.NewReaderSize(nil, 32*1024),
		lineBuffer:   make([]byte, 0, 128),
		binarySample: make([]byte, binaryTailCheckSize),
	}
	err = opts.FileSystem.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if path == root {
				return fmt.Errorf("search path %q: %w", root, walkErr)
			}
			if opts.IgnoreWalkErrors {
				return nil
			}
			return walkErr
		}
		if entry.IsDir() {
			if opts.SkipDirectory != nil && opts.SkipDirectory(path) {
				return filepath.SkipDir
			}
			return nil
		}
		if s.full() {
			return filepath.SkipAll
		}
		if opts.Include != "" {
			matched, _ := filepath.Match(opts.Include, entry.Name())
			if !matched {
				return nil
			}
		}
		if opts.AllowFile != nil && !opts.AllowFile(path) {
			return nil
		}
		if allow, ok := ctx.Value(fileReadAuthorizationKey{}).(func(context.Context, string) bool); ok && !allow(ctx, path) {
			return nil
		}
		if err := s.searchFile(path, path == root); err != nil {
			return err
		}
		if s.full() {
			return filepath.SkipAll
		}
		return nil
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	return s.matches, err
}

type fileSearcher struct {
	ctx          context.Context
	re           *regexp.Regexp
	literals     [][]byte
	opts         SearchOptions
	reader       *bufio.Reader
	lineBuffer   []byte
	binarySample []byte
	matches      []string
	fileMatches  []string
}

// For short lists of plain alternatives such as TODO|FIXME, substring
// searches avoid running the regexp engine on every line. Keep the number
// of passes bounded. RuneError can also match malformed UTF-8 in a regexp.
func literalAlternatives(pattern string) [][]byte {
	if n := strings.Count(pattern, "|"); n == 0 || n > 7 || strings.ContainsRune(pattern, utf8.RuneError) {
		return nil
	}
	var literals [][]byte
	for word := range strings.SplitSeq(pattern, "|") {
		if word == "" || regexp.QuoteMeta(word) != word {
			return nil
		}
		literals = append(literals, []byte(word))
	}
	return literals
}

func (s *fileSearcher) match(line []byte) bool {
	if s.literals == nil {
		return s.re.Match(line)
	}
	for _, word := range s.literals {
		if bytes.Contains(line, word) {
			return true
		}
	}
	return false
}

func (s *fileSearcher) full() bool {
	return s.opts.MaxResults > 0 && len(s.matches) >= s.opts.MaxResults
}

// searchFile stages matches until EOF so a NUL byte found mid-stream discards
// the whole file. Read errors are reported for the requested root file and skipped
// for descendant files.
func (s *fileSearcher) searchFile(path string, reportErrors bool) error {
	file, err := s.opts.FileSystem.Open(path)
	if err != nil {
		if reportErrors {
			return fmt.Errorf("search path %q: %w", path, err)
		}
		return nil
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		if reportErrors {
			return fmt.Errorf("search path %q: %w", path, err)
		}
		return nil
	}
	containsNUL, err := containsNULInFileSamples(file, info.Size(), s.binarySample)
	if err != nil {
		if reportErrors {
			return fmt.Errorf("search path %q: %w", path, err)
		}
		return nil
	}
	if containsNUL {
		return nil
	}
	s.reader.Reset(file)

	display := path
	if s.opts.DisplayPath != nil {
		display = s.opts.DisplayPath(path)
	}
	remaining := -1
	if s.opts.MaxResults > 0 {
		remaining = s.opts.MaxResults - len(s.matches)
	}
	s.lineBuffer = s.lineBuffer[:0]
	s.fileMatches = s.fileMatches[:0]
	lineNumber := 0
	lastWasNewline := true // strings.Split treats an empty file as one empty line.
	matchLine := func(line []byte) {
		lineNumber++
		if (remaining < 0 || len(s.fileMatches) < remaining) && s.match(line) {
			text := string(line)
			if s.opts.MaxLineLength > 0 {
				text = truncateLine(text, s.opts.MaxLineLength)
			}
			s.fileMatches = append(s.fileMatches, fmt.Sprintf("%s:%d: %s", display, lineNumber, text))
		}
	}
	for {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		fragment, readErr := s.reader.ReadSlice('\n')
		if bytes.IndexByte(fragment, 0) >= 0 {
			return nil
		}
		switch readErr {
		case nil:
			line := fragment[:len(fragment)-1]
			if len(s.lineBuffer) > 0 {
				s.lineBuffer = append(s.lineBuffer, line...)
				line = s.lineBuffer
			}
			matchLine(line)
			s.lineBuffer = s.lineBuffer[:0]
			lastWasNewline = true
		case bufio.ErrBufferFull:
			s.lineBuffer = append(s.lineBuffer, fragment...)
			lastWasNewline = false
		case io.EOF:
			if len(s.lineBuffer) > 0 {
				s.lineBuffer = append(s.lineBuffer, fragment...)
				fragment = s.lineBuffer
			}
			if len(fragment) > 0 || lastWasNewline {
				matchLine(fragment)
			}
			s.matches = append(s.matches, s.fileMatches...)
			return nil
		default:
			if reportErrors {
				return fmt.Errorf("search path %q: %w", path, readErr)
			}
			return nil
		}
	}
}

func containsNULInFileSamples(file io.ReaderAt, size int64, buffer []byte) (bool, error) {
	if size <= 0 || len(buffer) == 0 {
		return false, nil
	}

	prefixSize := int64(binaryCheckSize)
	if prefixSize > size {
		prefixSize = size
	}
	if prefixSize > int64(len(buffer)) {
		prefixSize = int64(len(buffer))
	}
	read, err := file.ReadAt(buffer[:int(prefixSize)], 0)
	if bytes.IndexByte(buffer[:read], 0) >= 0 {
		return true, nil
	}
	if err != nil && err != io.EOF {
		return false, err
	}

	tailStart := size - int64(len(buffer))
	if tailStart < prefixSize {
		tailStart = prefixSize
	}
	if tailStart >= size {
		return false, nil
	}
	tailSize := size - tailStart
	read, err = file.ReadAt(buffer[:int(tailSize)], tailStart)
	if bytes.IndexByte(buffer[:read], 0) >= 0 {
		return true, nil
	}
	if err != nil && err != io.EOF {
		return false, err
	}
	return false, nil
}

func truncateLine(line string, maxLen int) string {
	if !utf8.ValidString(line) {
		line = strings.ToValidUTF8(line, "\uFFFD")
	}
	if len(line) <= maxLen {
		return line
	}

	end := maxLen
	for end > 0 && !utf8.RuneStart(line[end]) {
		end--
	}
	return line[:end] + "..."
}
