package handler

import (
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
)

func TestChatFragmentCompressionEligibility(t *testing.T) {
	e := echo.New()
	for _, tc := range []struct {
		name, site, hx, scripts, encoding string
		skip                              bool
	}{
		{"sidebar", "same-origin", "true", "ready", "gzip, br", false},
		{"full", "same-origin", "", "ready", "gzip", true},
		{"cross", "cross-site", "true", "ready", "gzip", true},
		{"fallback", "same-origin", "true", "", "gzip", true},
		{"excluded", "same-origin", "true", "ready", "gzip;q=0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/chat", nil)
			req.Header.Set("HX-Request", tc.hx)
			req.Header.Set("Sec-Fetch-Site", tc.site)
			req.Header.Set("X-OV-Chat-Scripts", tc.scripts)
			req.Header.Set("Accept-Encoding", tc.encoding)
			if got := skipChatCompression(e.NewContext(req, httptest.NewRecorder())); got != tc.skip {
				t.Fatalf("skip = %v, want %v", got, tc.skip)
			}
		})
	}
}
