package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"
)

// referenceTruncateXPost preserves the implementation preceding #1656 as a
// byte-for-byte compatibility oracle, including prefix-sensitive URL rules.
func referenceTruncateXPost(v string) string {
	text := strings.TrimSpace(v)
	normalized := norm.NFC.String(text)
	if xWeightedPostLength(normalized) <= xMaxWeightedPostLength {
		return text
	}

	entities := xTextEntityRanges(normalized)
	entityIndex := 0
	originalEnd := 0
	normalizedEnd := 0
	graphemes := uniseg.NewGraphemes(text)
	for graphemes.Next() {
		_, nextOriginalEnd := graphemes.Positions()
		nextNormalizedEnd := len(norm.NFC.String(text[:nextOriginalEnd]))
		for entityIndex < len(entities) && entities[entityIndex].end <= normalizedEnd {
			entityIndex++
		}

		candidateOriginalEnd := nextOriginalEnd
		candidateNormalizedEnd := nextNormalizedEnd
		if entityIndex < len(entities) && entities[entityIndex].start >= normalizedEnd && entities[entityIndex].start < nextNormalizedEnd {
			entityEnd := entities[entityIndex].end
			for candidateNormalizedEnd < entityEnd && graphemes.Next() {
				_, candidateOriginalEnd = graphemes.Positions()
				candidateNormalizedEnd = len(norm.NFC.String(text[:candidateOriginalEnd]))
			}
			entityIndex++
		}

		if xWeightedPostLength(text[:candidateOriginalEnd]+"…") > xMaxWeightedPostLength {
			break
		}
		originalEnd = candidateOriginalEnd
		normalizedEnd = candidateNormalizedEnd
	}
	return text[:originalEnd] + "…"
}

func longXReply(length int) string {
	u := "https://example.com/" + strings.Repeat("a", length-len("https://example.com/"))
	return strings.Repeat(u+" ", 11) + strings.Repeat("x", 100)
}
func BenchmarkTruncateXPost(b *testing.B) {
	cases := map[string]string{
		"ASCII":        strings.Repeat("x", 400),
		"emoji":        strings.Repeat("👩🏽‍💻", 160),
		"CJK":          strings.Repeat("界", 200),
		"decomposed":   strings.Repeat("e\u0301", 400),
		"short":        "Thanks for the update!",
		"within_limit": strings.Repeat("e\u0301", 100),
	}
	for _, n := range []int{256, 1024, 2048, 4096} {
		cases[fmt.Sprintf("URLs_%d", n)] = longXReply(n)
	}
	for name, text := range cases {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				truncateXPost(text)
			}
		})
	}
}
func TestTruncateXPostReference(t *testing.T) {
	cases := map[string]string{
		"empty":                            "",
		"whitespace":                       "  ",
		"trim short":                       " short reply ",
		"ASCII at limit":                   strings.Repeat("x", 280),
		"ASCII over limit":                 strings.Repeat("x", 281),
		"CJK":                              strings.Repeat("界", 200),
		"decomposed":                       strings.Repeat("e\u0301", 400),
		"emoji sequences":                  strings.Repeat("👩🏽‍💻", 160),
		"URL at limit":                     strings.Repeat("x", 256) + " https://example.com/long",
		"entity cannot fit":                strings.Repeat("x", 260) + " https://example.com/long",
		"decomposed before and inside URL": strings.Repeat("e\u0301", 240) + " https://example.com/e\u0301" + strings.Repeat("x", 100),
		"tco":                              strings.Repeat("x", 240) + " https://t.co/abc " + strings.Repeat("x", 100),
		"long URL and prose":               "https://example.com/" + strings.Repeat("a", 3000) + " " + strings.Repeat("x", 300),
	}
	for _, n := range []int{256, 1024, 2048, 4096} {
		text := longXReply(n)
		require.Len(t, xURLRanges(text), 11)
		require.Greater(t, xWeightedPostLength(text), 280)
		cases[fmt.Sprintf("URLs_%d", n)] = text
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			got := truncateXPost(text)
			require.Equal(t, referenceTruncateXPost(text), got)
			require.LessOrEqual(t, xWeightedPostLength(got), 280)
		})
	}
}
func TestXReplyLongURLsFormatting(t *testing.T) {
	ctx, svc, _, _, _, _, _ := setupXServiceTest(t)
	api := &fakeXAPI{}
	svc.SetAPI(api)
	text := longXReply(4096)
	want := referenceTruncateXPost(text)
	svc.SendReply(ctx, "tweet", text, "")
	require.Equal(t, []string{"tweet|" + want}, api.posted)
	require.LessOrEqual(t, xWeightedPostLength(want), 280)
}

func TestTruncateXPostPrefixCompatibility(t *testing.T) {
	domain := "é.example.com"
	encoded, err := idna.Punycode.ToASCII(domain)
	require.NoError(t, err)
	atLimit := "https://" + domain + "/" + strings.Repeat("a", xMaxURLLength-len("https:///")-len(encoded))
	require.Len(t, xURLRanges(norm.NFC.String(atLimit)), 1)
	require.Empty(t, xURLRanges(norm.NFC.String(atLimit+"a")))
	cases := map[string]string{
		"IDNA at limit":       atLimit,
		"IDNA over limit":     atLimit + "a",
		"oversized ASCII":     "https://example.com/" + strings.Repeat("a", 4096),
		"decomposed URL":      "https://example.com/" + strings.Repeat("e\u0301", 2000),
		"decomposed domain":   "https://e\u0301.example.com/path",
		"adjacent labels":     "example.com.例.foo.org",
		"invalid domain":      "https://" + strings.Repeat("a", 64) + ".com/abc",
		"tco slug too long":   "https://t.co/" + strings.Repeat("a", 41),
		"variation selectors": "✈︎✈️😀\u200d😀",
		"combining run":       "e" + strings.Repeat("\u0301", 65),
		"Hangul":              "\u1100\u1161\u11a8",
	}
	for name, middle := range cases {
		t.Run(name, func(t *testing.T) {
			for _, prefix := range []int{0, 241, 260} {
				text := strings.Repeat("x", prefix) + " " + middle + " " + strings.Repeat("x", 300)
				want := referenceTruncateXPost(text)
				got := truncateXPost(text)
				require.Equal(t, want, got, "prefix %d", prefix)
				require.LessOrEqual(t, xWeightedPostLength(got), xMaxWeightedPostLength)
			}
		})
	}
}

// BenchmarkXShortReplyComparison runs both implementations in the same process
// to distinguish short-reply overhead from variation between benchmark runs.
func BenchmarkXShortReplyComparison(b *testing.B) {
	for _, tc := range []struct{ name, text string }{
		{"ASCII", "Thanks for the update!"},
		{"Unicode", strings.Repeat("e\u0301", 100)},
	} {
		for _, impl := range []struct {
			name     string
			truncate func(string) string
		}{
			{"reference", referenceTruncateXPost}, {"optimized", truncateXPost},
		} {
			b.Run(tc.name+"/"+impl.name, func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					impl.truncate(tc.text)
				}
			})
		}
	}
}

func TestTruncateXPostMixedBoundaryCorpus(t *testing.T) {
	for _, prefix := range []int{0, 241, 260} {
		for _, middle := range []string{
			"example.com.例.foo.org", "https://example.com/path",
			"https://t.co/abc", "https://" + strings.Repeat("a", 64) + ".com",
			"https://example.com/" + strings.Repeat("a", 100),
			"https://abc😀.com", "abc.com😀.invalid", "✈︎.example.com",
		} {
			for _, suffix := range []string{"😀", ".com", "\u0301", "@", ".invalid"} {
				text := strings.Repeat("x", prefix) + " " + middle + suffix + strings.Repeat("x", 300)
				require.Equal(t, referenceTruncateXPost(text), truncateXPost(text), "prefix=%d middle=%q suffix=%q", prefix, middle, suffix)
			}
		}
	}
}

func TestTruncateXPostCandidateURLAtEmojiBoundary(t *testing.T) {
	prefix := strings.Repeat("x", 230) + " https://" + strings.Repeat("a", 34) + ".com"
	for _, emoji := range []string{"😀", "👩🏽‍💻"} {
		t.Run(emoji, func(t *testing.T) {
			text := prefix + emoji + ".invalid " + strings.Repeat("x", 300)
			require.Empty(t, xURLRanges(norm.NFC.String(text)))
			require.Len(t, xURLRanges(norm.NFC.String(prefix+emoji+"…")), 1)
			want := referenceTruncateXPost(text)
			require.Contains(t, want, emoji)
			got := truncateXPost(text)
			require.Equal(t, want, got)
			require.LessOrEqual(t, xWeightedPostLength(got), xMaxWeightedPostLength)
		})
	}
}

func TestXSplitReply(t *testing.T) {
	link := "https://example.com/" + strings.Repeat("x", 320)
	emoji := "👩‍💻"
	for _, tc := range []struct {
		text string
		want []string
	}{
		{" short reply ", []string{"short reply"}},
		{strings.Repeat("a", 270) + " Saturday morning", []string{strings.Repeat("a", 270) + " Saturday", "morning"}},
		{strings.Repeat("界", 141), []string{strings.Repeat("界", 140), "界"}},
		{strings.Repeat("a", 279) + emoji, []string{strings.Repeat("a", 279), emoji}},
		{strings.Repeat("a", 256) + " " + link + " more", []string{strings.Repeat("a", 256) + " " + link, "more"}},
		{strings.Repeat("a", 561), []string{strings.Repeat("a", 280), strings.Repeat("a", 280), "a"}},
	} {
		parts := splitXReply(tc.text)
		require.Equal(t, tc.want, parts)
		for _, part := range parts {
			require.True(t, xValidPost(part))
		}
	}
}
