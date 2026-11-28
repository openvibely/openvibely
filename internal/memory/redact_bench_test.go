package memory

import (
	"fmt"
	"strings"
	"testing"
)

var redactBenchmarkSink string

// All inputs are synthetic. Keep construction outside the measured loop.
func BenchmarkRedact(b *testing.B) {
	benchmarkRedact(b, Redact)
}

func BenchmarkRedactLegacy(b *testing.B) {
	benchmarkRedact(b, legacyRedact)
}

// Quantify the extra prefix scan of the simpler MatchString guard.
func BenchmarkRedactGuard(b *testing.B) {
	benchmarkRedact(b, func(input string) string {
		for _, re := range redactionPatterns {
			if re.MatchString(input) {
				input = re.ReplaceAllString(input, "[REDACTED]")
			}
		}
		return input
	})
}

func benchmarkRedact(b *testing.B, redact func(string) string) {
	for _, n := range []int{1 << 10, 64 << 10, 1 << 20} {
		benign := strings.Repeat("ordinary documentation text. ", n/29+1)[:n]
		secrets := "api_key=AAAAAAAAAAAAAAAAAAAAAAAA AKIAABCDEFGHIJKLMNOP aws_secret_access_key=AAAAAAAAAAAAAAAAAAAAAAAA ghp_AAAAAAAAAAAAAAAAAAAAAAAA sk-AAAAAAAAAAAAAAAAAAAAAAAA sk-ant-AAAAAAAAAAAAAAAAAAAAAAAA xoxb-AAAAAAAAAAAAAAAAAAAA eyJabc.abc.abc -----BEGIN RSA PRIVATE KEY-----\nAAAA\n-----END RSA PRIVATE KEY-----\n"
		for _, fixture := range []struct{ name, text string }{
			{"benign", benign},
			{"sparse", benign[:n-len(secrets)] + secrets},
			{"dense", strings.Repeat(secrets, n/len(secrets)+1)[:n]},
		} {
			b.Run(fmt.Sprintf("%s/%d", fixture.name, n), func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(fixture.text)))
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					redactBenchmarkSink = redact(fixture.text)
				}
			})
		}
	}
}
