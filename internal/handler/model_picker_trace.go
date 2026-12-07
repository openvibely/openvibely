package handler

import (
	"encoding/json"
	"log"
	"net/http"

	"github.com/labstack/echo/v4"
)

// ModelPickerTrace records bounded client diagnostics on the UI's owning server.
// Keep this separate from project routing: the trace describes a server switch.
func (h *Handler) ModelPickerTrace(c echo.Context) error {
	if !computerSameOrigin(c.Request()) {
		return echo.NewHTTPError(http.StatusForbidden)
	}
	var trace struct {
		Session  string          `json:"session"`
		Sequence int             `json:"sequence"`
		Event    string          `json:"event"`
		Data     json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(c.Response(), c.Request().Body, 16<<10)).Decode(&trace); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid model picker trace")
	}
	if len(trace.Session) > 80 || trace.Session == "" || len(trace.Event) > 80 || trace.Event == "" || trace.Sequence < 1 || trace.Sequence > 200 {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid model picker trace")
	}
	// Re-encode untrusted input so newlines cannot forge additional log entries.
	encoded, err := json.Marshal(trace)
	if err != nil {
		return err
	}
	log.Printf("[model-picker-trace] %s", encoded)
	return c.NoContent(http.StatusNoContent)
}
