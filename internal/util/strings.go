package util

import "unicode/utf8"

// cutAtRuneBoundary returns the longest prefix of s that is at most maxLen bytes
// and does not end in the middle of a UTF-8 sequence.
func cutAtRuneBoundary(s string, maxLen int) string {
	cut := maxLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Truncate truncates s to at most maxLen bytes, appending "..." if truncated.
// The cut is moved back to a UTF-8 rune boundary so the result is valid UTF-8,
// so the returned string may be up to maxLen+3 bytes long.
func Truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return cutAtRuneBoundary(s, maxLen) + "..."
}

// TruncateWithSuffix truncates s to at most maxLen bytes, appending the given suffix if truncated.
// The cut is moved back to a UTF-8 rune boundary so the result is valid UTF-8,
// so the returned string may be up to maxLen+len(suffix) bytes long.
func TruncateWithSuffix(s string, maxLen int, suffix string) string {
	if len(s) <= maxLen {
		return s
	}
	return cutAtRuneBoundary(s, maxLen) + suffix
}
