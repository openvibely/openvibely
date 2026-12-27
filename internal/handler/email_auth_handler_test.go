package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestEmailAuthorizedSendersHandlers(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetEmailAuthRepo(db.EmailAuth)
	project := createProject(t, h, "Email Auth UI")
	otherProject := createProject(t, h, "Other Email Auth UI")

	rec := htmxGet(e, "/channels/email/authorized-senders?project_id="+project.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected list 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "No authorized senders configured. Access is denied until senders are added.") {
		t.Fatal("expected deny empty state")
	}

	form := url.Values{"project_id": {project.ID}, "email_address": {"bot@example.com"}, "authorized_email_address": {"Alice@Example.COM"}, "display_name": {"Alice"}}
	rec = postForm(e, "/channels/email/authorized-senders", form)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected add 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "alice@example.com") {
		t.Fatal("expected normalized sender in response")
	}
	otherSender := &models.EmailAuthorizedSender{ProjectID: otherProject.ID, EmailAddress: "bob@example.com", DisplayName: "Other Email Sender", AddedBy: "test"}
	if err := h.emailAuthRepo.Create(context.Background(), otherSender); err != nil {
		t.Fatalf("seed other email sender: %v", err)
	}

	listRec := htmxGet(e, "/channels/email/authorized-senders?project_id="+project.ID)
	if listRec.Code != http.StatusOK || strings.Contains(listRec.Body.String(), `data-project-id=`) || !strings.Contains(listRec.Body.String(), "Other Email Sender") {
		t.Fatalf("selected-project list did not expose only owned rows: %d %q", listRec.Code, listRec.Body.String())
	}

	senders, err := h.emailAuthRepo.ListByProject(targetOwnerContext(t), project.ID)
	if err != nil {
		t.Fatalf("list senders: %v", err)
	}
	var sender *models.EmailAuthorizedSender
	for i := range senders {
		if senders[i].EmailAddress == "alice@example.com" {
			sender = &senders[i]
			break
		}
	}
	if sender == nil {
		t.Fatalf("expected normalized authorized sender in %#v", senders)
	}
	req := httptest.NewRequest(http.MethodDelete, "/channels/email/authorized-senders/"+sender.ID+"?project_id="+project.ID, nil)
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected remove 200, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "alice@example.com") {
		t.Fatalf("expected removed sender to disappear from response, got %q", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Other Email Sender") {
		t.Fatalf("foreign sender appeared in selected-project response, got %q", rec.Body.String())
	}
	deleted, err := h.emailAuthRepo.GetByID(context.Background(), sender.ID)
	if err != nil {
		t.Fatalf("get deleted email sender: %v", err)
	}
	if deleted != nil {
		t.Fatalf("expected deleted email sender removed, got %#v", deleted)
	}
	remaining, err := h.emailAuthRepo.GetByID(context.Background(), otherSender.ID)
	if err != nil {
		t.Fatalf("get other email sender: %v", err)
	}
	if remaining == nil {
		t.Fatal("expected other project sender to remain")
	}

	foreignReq := httptest.NewRequest(http.MethodDelete, "/channels/email/authorized-senders/"+otherSender.ID+"?project_id="+project.ID, nil)
	foreignRec := httptest.NewRecorder()
	e.ServeHTTP(foreignRec, foreignReq)
	if foreignRec.Code != http.StatusOK {
		t.Fatalf("expected global delete status 200, got %d %q", foreignRec.Code, foreignRec.Body.String())
	}
	remaining, err = h.emailAuthRepo.GetByID(context.Background(), otherSender.ID)
	if err != nil {
		t.Fatalf("get foreign email sender after rejected delete: %v", err)
	}
	if remaining != nil {
		t.Fatal("global delete did not remove sender")
	}
}

func TestEmailAuthorizedSendersValidation(t *testing.T) {
	_, e, _, _ := setupTestHandlerWithStores(t)
	rec := postForm(e, "/channels/email/authorized-senders", url.Values{"email_address": {"a@example.com"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected missing project 400, got %d", rec.Code)
	}
	rec = postForm(e, "/channels/email/authorized-senders", url.Values{"project_id": {"default"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected missing address 400, got %d", rec.Code)
	}
	rec = postForm(e, "/channels/email/authorized-senders", url.Values{"project_id": {"default"}, "email_address": {"a@example.com"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected ambiguous email_address-only sender request 400, got %d", rec.Code)
	}
}

func TestChannelsPageEmailUI(t *testing.T) {
	h, e, _, _ := setupTestHandlerWithStores(t)
	_ = h.settingsRepo.Set(targetOwnerContext(t), "email_address", "bot@example.com")
	_ = h.settingsRepo.Set(targetOwnerContext(t), "email_password", "super-secret-app-password")
	_ = h.emailAuthRepo.Create(targetOwnerContext(t), &models.EmailAuthorizedSender{ProjectID: "default", EmailAddress: "alice@example.com", AddedBy: "test"})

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
