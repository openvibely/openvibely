package transcript

import (
	"sort"
	"strings"
)

// MarkdownLineRange is a source-preserving half-open line range. End excludes
// the line ending and Next points after an LF, CRLF, or bare CR ending.
type MarkdownLineRange struct {
	Start int
	End   int
	Next  int
}

// MarkdownLineRanges splits text using the line endings recognized by CommonMark
// without normalizing the original bytes.
func MarkdownLineRanges(text string) []MarkdownLineRange {
	var lines []MarkdownLineRange
	for start := 0; start <= len(text); {
		end, next := markdownLineEnd(text, start)
		lines = append(lines, MarkdownLineRange{Start: start, End: end, Next: next})
		if end == len(text) {
			break
		}
		start = next
	}
	return lines
}

// MarkdownCodeRange is a half-open byte range [Start, End) occupied by an
// inline Markdown code span or fenced code block.
type MarkdownCodeRange struct {
	Start int
	End   int
}

// MarkdownCodeRanges returns protected ranges for Markdown inline code spans
// and fenced code blocks. LF, CRLF, and bare CR are treated as line endings.
// Inline spans may cross soft line breaks but stop at blank lines. They close
// only on a backtick run exactly matching the opener.
// Fences may use at least three backticks or tildes, may
// be indented by up to three spaces, and protect the rest of the message when
// unclosed. Closing fences must use the same character and at least the opening
// delimiter length.
func MarkdownCodeRanges(text string) []MarkdownCodeRange {
	var ranges []MarkdownCodeRange
	plainStart := 0
	fenceStart := -1
	var fenceChar byte
	fenceLen := 0

	for lineStart := 0; lineStart <= len(text); {
		lineEnd, nextLine := markdownLineEnd(text, lineStart)
		line := text[lineStart:lineEnd]

		if fenceStart >= 0 {
			if isClosingCodeFence(line, fenceChar, fenceLen) {
				end := lineEnd
				if lineEnd < len(text) {
					end = nextLine
				}
				ranges = append(ranges, MarkdownCodeRange{Start: fenceStart, End: end})
				fenceStart = -1
				plainStart = end
			}
		} else if lineEnd < len(text) && strings.Trim(line, " \t") == "" {
			ranges = append(ranges, inlineCodeRanges(text[plainStart:lineStart], plainStart)...)
			plainStart = nextLine
		} else if char, runLen, ok := openingCodeFence(line); ok {
			ranges = append(ranges, inlineCodeRanges(text[plainStart:lineStart], plainStart)...)
			fenceStart = lineStart
			fenceChar = char
			fenceLen = runLen
		}

		if lineEnd == len(text) {
			break
		}
		lineStart = nextLine
	}
	if fenceStart >= 0 {
		ranges = append(ranges, MarkdownCodeRange{Start: fenceStart, End: len(text)})
	} else {
		ranges = append(ranges, inlineCodeRanges(text[plainStart:], plainStart)...)
	}
	return ranges
}

// UnclosedMarkdownFence returns the closing delimiter needed before appending
// transcript controls to interrupted Markdown, or an empty string if none is needed.
func UnclosedMarkdownFence(text string) string {
	var char byte
	length := 0
	for _, sourceLine := range MarkdownLineRanges(text) {
		line := text[sourceLine.Start:sourceLine.End]
		if length > 0 {
			if isClosingCodeFence(line, char, length) {
				length = 0
			}
		} else if c, n, ok := openingCodeFence(line); ok {
			char, length = c, n
		}
	}
	return strings.Repeat(string(char), length)
}

func markdownLineEnd(text string, start int) (lineEnd, nextLine int) {
	for i := start; i < len(text); i++ {
		switch text[i] {
		case '\n':
			return i, i + 1
		case '\r':
			if i+1 < len(text) && text[i+1] == '\n' {
				return i, i + 2
			}
			return i, i + 1
		}
	}
	return len(text), len(text) + 1
}

func openingCodeFence(line string) (byte, int, bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	content := trimMarkdownListMarker(line[i:])
	j := 0
	for j < len(content) && j < 3 && content[j] == ' ' {
		j++
	}
	if j >= len(content) || (content[j] != '`' && content[j] != '~') {
		return 0, 0, false
	}
	char := content[j]
	start := j
	for j < len(content) && content[j] == char {
		j++
	}
	if j-start < 3 || (char == '`' && strings.ContainsRune(content[j:], '`')) {
		return 0, 0, false
	}
	return char, j - start, true
}

// trimMarkdownListMarker strips an unordered or ordered list marker when a fenced
// code block opens as the first content on a list item line.
func trimMarkdownListMarker(line string) string {
	if len(line) >= 2 {
		switch line[0] {
		case '-', '*', '+':
			if line[1] == ' ' || line[1] == '\t' {
				return line[2:]
			}
		}
	}
	i := 0
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i > 0 && i+1 < len(line) && line[i] == '.' && (line[i+1] == ' ' || line[i+1] == '\t') {
		return line[i+2:]
	}
	return line
}

func isClosingCodeFence(line string, char byte, minimumLen int) bool {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	start := i
	for i < len(line) && line[i] == char {
		i++
	}
	if i-start < minimumLen {
		return false
	}
	return strings.Trim(line[i:], " \t") == ""
}

func inlineCodeRanges(text string, offset int) []MarkdownCodeRange {
	type backtickRun struct {
		start       int
		end         int
		openerStart int
		openerLen   int
		closer      int
	}

	var runs []backtickRun
	for i := 0; i < len(text); {
		if text[i] != '`' {
			i++
			continue
		}
		start := i
		for i < len(text) && text[i] == '`' {
			i++
		}
		openerStart := start
		openerLen := i - start
		backslashes := 0
		for j := start - 1; j >= 0 && text[j] == '\\'; j-- {
			backslashes++
		}
		// Outside code, an odd backslash count escapes the first backtick.
		// Any remaining backticks are still an independent opener candidate.
		if backslashes%2 == 1 {
			openerStart++
			openerLen--
		}
		runs = append(runs, backtickRun{
			start:       start,
			end:         i,
			openerStart: openerStart,
			openerLen:   openerLen,
			closer:      -1,
		})
	}

	lastRawRunByLength := make(map[int]int)
	// A candidate opener pairs with the nearest later raw run of the exact
	// effective length. Raw runs are used as closers because backslashes are
	// literal inside code spans. Unmatched candidates stay literal, allowing
	// later runs to begin independent spans.
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].openerLen > 0 {
			if next, ok := lastRawRunByLength[runs[i].openerLen]; ok {
				runs[i].closer = next
			}
		}
		rawLength := runs[i].end - runs[i].start
		lastRawRunByLength[rawLength] = i
	}

	var ranges []MarkdownCodeRange
	for i := 0; i < len(runs); {
		closeIndex := runs[i].closer
		if closeIndex == -1 {
			i++
			continue
		}
		ranges = append(ranges, MarkdownCodeRange{
			Start: offset + runs[i].openerStart,
			End:   offset + runs[closeIndex].end,
		})
		i = closeIndex + 1
	}
	return ranges
}

// PositionInMarkdownCode reports whether a byte offset is protected by one of
// the source-ordered, non-overlapping ranges returned by MarkdownCodeRanges.
func PositionInMarkdownCode(ranges []MarkdownCodeRange, position int) bool {
	i := sort.Search(len(ranges), func(i int) bool { return ranges[i].End > position })
	return i < len(ranges) && ranges[i].Start <= position
}
