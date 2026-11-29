package service

import (
	"fmt"
	"strings"
	"testing"
)

// Keep the pre-optimization implementation as the compatibility and benchmark baseline.
func escapeTelegramMarkdownV2Baseline(text string) string {
	replacer := strings.NewReplacer(
		"\\", "\\\\",
		"_", "\\_",
		"*", "\\*",
		"[", "\\[",
		"]", "\\]",
		"(", "\\(",
		")", "\\)",
		"~", "\\~",
		"`", "\\`",
		">", "\\>",
		"#", "\\#",
		"+", "\\+",
		"-", "\\-",
		"=", "\\=",
		"|", "\\|",
		"{", "\\{",
		"}", "\\}",
		".", "\\.",
		"!", "\\!",
	)
	return replacer.Replace(text)
}

func TestTelegramMarkdownV2Compatibility(t *testing.T) {
	inputs := []string{"", "plain ASCII 123", `\_*[]()~` + "`" + `>#+-=|{}.!`, `\*\\_!\[x]\.`, "こんにちは *世界*! 👋 café", strings.Repeat(`\*hello_!`, 100)}
	for i, input := range inputs {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			want := escapeTelegramMarkdownV2Baseline(input)
			for j := 0; j < 100; j++ {
				if got := escapeTelegramMarkdownV2(input); got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
			}
		})
	}
}

func TestTelegramMarkdownV2Concurrent(t *testing.T) {
	for i := 0; i < 32; i++ {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			input := strings.Repeat(fmt.Sprintf("worker %d: 世界 ", i)+`\_*[]()~`+"`"+`>#+-=|{}.!`, i+1)
			want := escapeTelegramMarkdownV2Baseline(input)
			for j := 0; j < 100; j++ {
				if got := escapeTelegramMarkdownV2(input); got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
			}
		})
	}
}

var telegramMarkdownBenchmarkSink string

func BenchmarkTelegramMarkdownV2(b *testing.B) {
	for _, n := range []int{64, 1024, 4000} {
		input := strings.Repeat("Hello *world*! [link](url). code_ + - ", n/36+1)[:n]
		for _, impl := range []struct {
			name   string
			escape func(string) string
		}{
			{"current", escapeTelegramMarkdownV2Baseline},
			{"reused", escapeTelegramMarkdownV2},
		} {
			b.Run(fmt.Sprintf("%d/%s", n, impl.name), func(b *testing.B) {
				impl.escape(input) // Initialize the shared table before measuring steady-state calls.
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					telegramMarkdownBenchmarkSink = impl.escape(input)
				}
			})
		}
	}
}
