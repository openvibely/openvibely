package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScheduleWeekBlockNegotiation(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	project := createProject(t, h, "Calendar")
	get := func(week, key, target, site string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/schedule?project_id="+project.ID+"&week="+week, nil)
		req.Header.Set("HX-Request", "true")
		req.Header.Set("HX-Target", target)
		req.Header.Set("Sec-Fetch-Site", site)
		req.Header.Set(paneBlocksHeader, key)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assertCode(t, rec, http.StatusOK)
		return rec
	}
	const target = "schedule-content"
	const site = "same-origin"
	for _, rec := range []*httptest.ResponseRecorder{
		get("0", "", target, site), get("0", "new", "main-content", site), get("0", "new", target, "cross-site"),
	} {
		assertContains(t, rec, `id="schedule-content"`)
		if rec.Header().Get(paneBlocksHeader) != "" {
			t.Fatal("unnegotiated response included a digest")
		}
	}
	var prior []string
	key := "new"
	for _, week := range []string{"1", "2", "3"} {
		if week == "3" {
			key = "outdated"
		}
		rec := get(week, key, target, site)
		var payload struct{ Parts, Blocks []string }
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		key = rec.Header().Get(paneBlocksHeader)
		if key == "" || (len(payload.Blocks) == 0) != (week == "2") {
			t.Fatalf("week %s: unexpected block reuse", week)
		}
		if len(payload.Blocks) > 0 {
			prior = payload.Blocks
		}
		if len(payload.Parts) != len(prior)+1 {
			t.Fatal("missing HTML parts")
		}
		var html strings.Builder
		html.WriteString(payload.Parts[0])
		for i, block := range prior {
			html.WriteString(block)
			html.WriteString(payload.Parts[i+1])
		}
		if html.String() != get(week, "", target, site).Body.String() {
			t.Fatalf("week %s: reassembled response differs from normal HTML", week)
		}
	}
}
