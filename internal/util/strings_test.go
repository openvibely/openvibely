package util

import (
	"testing"
	"unicode/utf8"
)

func TestTruncate(t *testing.T) {
	tests := []struct {
		input    string
		maxLen   int
		expected string
	}{
		{"hello", 10, "hello"},
		{"hello world", 5, "hello..."},
		{"", 5, ""},
		{"abc", 3, "abc"},
	}
	for _, tt := range tests {
		result := Truncate(tt.input, tt.maxLen)
		if result != tt.expected {
			t.Errorf("Truncate(%q, %d) = %q, want %q", tt.input, tt.maxLen, result, tt.expected)
		}
	}
}

func TestTruncateWithSuffix(t *testing.T) {
	tests := []struct {
		input    string
		maxLen   int
		suffix   string
		expected string
	}{
		{"hello", 10, "...", "hello"},
		{"hello world", 5, "... (truncated)", "hello... (truncated)"},
		{"", 5, "...", ""},
		{"abc", 3, "...", "abc"},
	}
	for _, tt := range tests {
		result := TruncateWithSuffix(tt.input, tt.maxLen, tt.suffix)
		if result != tt.expected {
			t.Errorf("TruncateWithSuffix(%q, %d, %q) = %q, want %q", tt.input, tt.maxLen, tt.suffix, result, tt.expected)
		}
	}
}

func TestTruncateMultibyteKeepsRuneBoundary(t *testing.T) {
	// 24 runes * 3 bytes = 72 bytes. A 47-byte budget lands inside the 16th rune.
	input := "修复登录页面的错误并添加测试用例以及更新文档说明"
	result := Truncate(input, 47)
	if !utf8.ValidString(result) {
		t.Fatalf("Truncate(%q, 47) returned invalid UTF-8: %q", input, result)
	}
	// Budget is bytes: 15 full runes (45 bytes) then "...".
	expected := "修复登录页面的错误并添加测试用" + "..."
	if result != expected {
		t.Errorf("Truncate(%q, 47) = %q, want %q", input, result, expected)
	}

	result = TruncateWithSuffix(input, 47, "...")
	if !utf8.ValidString(result) {
		t.Fatalf("TruncateWithSuffix(%q, 47, ...) returned invalid UTF-8: %q", input, result)
	}
}
