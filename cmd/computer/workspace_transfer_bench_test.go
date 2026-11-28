//go:build linux

package main

import (
	"fmt"
	"github.com/openvibely/openvibely/internal/testutil/transferbench"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkWorkspacePUT(b *testing.B) {
	for _, size := range []int64{1 << 20, 10 << 20, 25 << 20} {
		b.Run(fmt.Sprintf("%dMiB", size>>20), func(b *testing.B) {
			previous := computerHomeRoot
			computerHomeRoot = b.TempDir()
			defer func() { computerHomeRoot = previous }()
			b.Setenv("OPENVIBELY_DESKTOP_ID", "")
			b.Setenv("OPENVIBELY_ISOLATED", "")
			mux := http.NewServeMux()
			workspaceRoutes(mux)
			fixturePath := filepath.Join(b.TempDir(), "source")
			fixture, err := os.Create(fixturePath)
			if err != nil {
				b.Fatal(err)
			}
			if _, err = io.CopyN(fixture, transferbench.Pattern{}, size); err != nil {
				b.Fatal(err)
			}
			if err = fixture.Close(); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.SetBytes(size)
			stop := transferbench.Peak(b)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				source, err := os.Open(fixturePath)
				if err != nil {
					b.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPut, "/files?path=payload", source)
				res := httptest.NewRecorder()
				mux.ServeHTTP(res, req)
				_ = req.Body.Close()
				if res.Code != 200 {
					b.Fatal(res.Code, res.Body.String())
				}
				if err := os.Remove(filepath.Join(computerHome(), "payload")); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			stop()
		})
	}
}
