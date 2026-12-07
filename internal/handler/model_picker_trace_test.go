package handler

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
)

func TestModelPickerTrace(t *testing.T) {
	h := &Handler{}
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	for _, tc := range []struct {
		name, body, origin string
		status             int
	}{
		{"valid", `{"session":"test-session","sequence":1,"event":"menu-render-error","data":{"message":"broken\nforged entry","stack":"renderRail"}}`, "http://example.com", http.StatusNoContent},
		{"cross origin", `{"session":"test","sequence":1,"event":"test"}`, "http://other.example", http.StatusForbidden},
		{"invalid JSON", `{`, "", http.StatusBadRequest},
		{"missing fields", `{}`, "", http.StatusBadRequest},
		{"over event limit", `{"session":"test","sequence":201,"event":"test"}`, "", http.StatusBadRequest},
		{"oversized", `{"session":"test","sequence":1,"event":"test","data":"` + strings.Repeat("a", 17<<10) + `"}`, "", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output.Reset()
			e := echo.New()
			e.POST("/ui/model-picker-trace", h.ModelPickerTrace)
			req := httptest.NewRequest(http.MethodPost, "http://example.com/ui/model-picker-trace", strings.NewReader(tc.body))
			req.Header.Set("Origin", tc.origin)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == http.StatusNoContent {
				require.Contains(t, output.String(), "[model-picker-trace]")
				require.Contains(t, output.String(), `broken\nforged entry`)
				require.Equal(t, 1, strings.Count(output.String(), "\n"))
			} else {
				require.Empty(t, output.String())
			}
		})
	}
}
