package memory

import (
	"strings"
	"testing"
	"unsafe"
)

// Keep the original sequential replacement algorithm as an output oracle.
func legacyRedact(input string) string {
	for _, re := range redactionPatterns {
		input = re.ReplaceAllString(input, "[REDACTED]")
	}
	return input
}

func TestRedactExactOutput(t *testing.T) {
	key := "sk-AAAAAAAAAAAAAAAAAAAAAAAA"
	cases := []struct{ name, input, want string }{
		{"empty", "", ""},
		{"whitespace", " \t\r\n", " \t\r\n"},
		{"invalid utf8", "\xff " + key + " \xfe", "\xff [REDACTED] \xfe"},
		{"late generic match", strings.Repeat("ordinary text ", 100) + "api_key=AAAAAAAAAAAA", strings.Repeat("ordinary text ", 100) + "[REDACTED]"},
		{"jwt boundary", "éeyJabc.def.ghi eyJabc.def.ghiSuffix", "é[REDACTED] [REDACTED]"},
		{"unicode", "日本語 café 🔑\nordinary documentation", "日本語 café 🔑\nordinary documentation"},
		{"multiple", "one " + key + " two ghp_AAAAAAAAAAAAAAAAAAAAAAAA end", "one [REDACTED] two [REDACTED] end"},
		{"adjacent", "AKIAABCDEFGHIJKLMNOPghp_AAAAAAAAAAAAAAAAAAAAAAAA", "[REDACTED][REDACTED]"},
		{"overlapping providers", "sk-ant-AAAAAAAAAAAAAAAAAAAAAAAA " + key, "[REDACTED] [REDACTED]"},
		{"overlapping generic", "api_key=" + key + " token=sk-ant-AAAAAAAAAAAAAAAAAAAAAAAA", "[REDACTED] [REDACTED]"},
		{"multiline private keys", "before\n-----BEGIN RSA PRIVATE KEY-----\nAAAA\nBBBB\n-----END RSA PRIVATE KEY-----\n-----BEGIN PRIVATE KEY-----\nCCCC\n-----END PRIVATE KEY-----\nafter", "before\n[REDACTED]\n[REDACTED]\nafter"},
		{"markers", "[REDACTED] " + key + " [REDACTED]", "[REDACTED] [REDACTED] [REDACTED]"},
		{"quotes and case", `PASSWORD: 'AAAAAAAAAAAA' API-KEY="BBBBBBBBBBBB"`, "[REDACTED] [REDACTED]"},
		{"aws slack jwt", "aws_secret_access_key=AAAAAAAAAAAAAAAAAAAA xoxb-AAAAAAAAAAAA eyJabc.def.ghi", "[REDACTED] [REDACTED] [REDACTED]"},
		{"boundaries", "aeyJabc.def.ghi aAKIAABCDEFGHIJKLMNOP " + key + key, "aeyJabc.def.ghi a[REDACTED] [REDACTED]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := legacyRedact(tc.input); got != tc.want {
				t.Fatalf("oracle: got %q, want %q", got, tc.want)
			}
			if got := Redact(tc.input); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			stripped := strings.Join(strings.Fields(tc.want), " ")
			wantDominated := strings.TrimSpace(tc.input) != "" && (stripped == "" || float64(strings.Count(stripped, "[REDACTED]")*len("[REDACTED]"))/float64(len(stripped)) >= 0.6)
			if got := LooksDominatedBySecrets(tc.input); got != wantDominated {
				t.Fatalf("dominated = %v, want %v", got, wantDominated)
			}
		})
	}
}

func TestRedactNonmatchReusesInput(t *testing.T) {
	input := strings.Repeat("ordinary documentation text. ", 40000)
	if got := Redact(input); got != input || unsafe.StringData(got) != unsafe.StringData(input) {
		t.Fatal("nonmatching redaction must return the original string storage")
	}
}

func FuzzRedactMatchesLegacy(f *testing.F) {
	for _, seed := range []string{"", "café 🔑", "sk-ant-AAAAAAAAAAAAAAAAAAAAAAAA", "api_key=AAAAAAAAAAAAAAAAAAAA", "AKIAABCDEFGHIJKLMNOPghp_AAAAAAAAAAAAAAAAAAAAAAAA", "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----", "[REDACTED]"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		if got, want := Redact(input), legacyRedact(input); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}
