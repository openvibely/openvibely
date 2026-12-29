package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestChannelsPageEmailUI(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	_ = h.settingsRepo.Set(targetOwnerContext(t), "email_address", "bot@example.com")
	_ = h.settingsRepo.Set(targetOwnerContext(t), "email_password", "super-secret-app-password")
	_ = db.EmailAuth.Create(targetOwnerContext(t), &models.EmailAuthorizedSender{ProjectID: "default", EmailAddress: "alice@example.com", AddedBy: "test"})

	req := httptest.NewRequest(http.MethodGet, "/channels?project_id=default", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected channels 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "bot@example.com") || strings.Contains(body, "email_config_modal") || strings.Contains(body, "authorized_email_address") || strings.Contains(body, "email_senders_modal") {
		t.Fatal("obsolete global email controls still present")
	}
	for _, op := range []string{"configure", "remove", "test"} {
		rec := htmxPost(e, "/channels/email/"+op, url.Values{})
		if rec.Code < 400 {
			t.Fatalf("obsolete email %s accepted", op)
		}
	}
	if strings.Contains(body, "super-secret-app-password") {
		t.Fatal("email UI exposed the saved app password")
	}
	if strings.Contains(body, "pairing") || strings.Contains(body, "PIN") {
		t.Fatal("email UI should not include pairing/pin language")
	}
}
