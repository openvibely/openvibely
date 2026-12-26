package service

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestComputerChromeImportResumesProfiles(t *testing.T) {
	writes := 0
	db, svc, p, _ := computerParityFixture(t, func(w http.ResponseWriter, r *http.Request) { writes++; w.Write([]byte(`{}`)) })
	require.NoError(t, svc.repo.RequestHandoff(testOrgContext(t), p.ID, "request_chrome_login", "https://example.test", "", ""))
	picks := []models.ChromeCookieSelection{{Profile: "Default", Domain: "example.test", Name: "session", Path: "/"}, {Profile: "Profile 1", Domain: "example.test", Name: "session", Path: "/"}}
	g, err := svc.repo.CreateChromeGrant(testOrgContext(t), p.ID, "task", picks, -1)
	require.NoError(t, err)
	load := func(profile string) ([]map[string]any, error) {
		if profile == "Profile 1" {
			return nil, errors.New("unavailable")
		}
		return []map[string]any{{"name": "session", "value": "fixture"}}, nil
	}
	count, err := svc.installChromeProfiles(testOrgContext(t), p.ID, g, map[string]int{}, false, load)
	require.Equal(t, 1, count)
	var partial *ChromeImportIncomplete
	require.ErrorAs(t, err, &partial)
	require.Equal(t, g.ID, partial.GrantID)
	// Completed, expired and revoked grants can push this one-time import out
	// of the old 200-row list, but must not hide its saved recovery state.
	for i := 0; i < 303; i++ {
		other, err := svc.repo.CreateChromeGrant(testOrgContext(t), p.ID, "task", picks, time.Now().Add(24*time.Hour).Unix())
		require.NoError(t, err)
		require.NoError(t, svc.repo.RecordChromeProfile(testOrgContext(t), p.ID, other.ID, "Default", 1))
		switch i % 3 {
		case 0:
			require.NoError(t, svc.repo.RecordChromeProfile(testOrgContext(t), p.ID, other.ID, "Profile 1", 1))
		case 1:
			require.NoError(t, svc.repo.RevokeChromeGrant(testOrgContext(t), p.ID, other.ID))
		case 2:
			require.NoError(t, db.Fixtures.ExpireComputerChromeGrant(testOrgContext(t), other.ID))
		}
	}
	listed, err := svc.repo.ChromeGrants(testOrgContext(t), p.ID)
	require.NoError(t, err)
	require.Len(t, listed, 200)
	for _, item := range listed {
		require.NotEqual(t, g.ID, item.ID)
	}
	pending, err := svc.PendingChromeImport(testOrgContext(t), p.ID)
	require.NoError(t, err)
	require.Equal(t, g.ID, pending.ID)
	// Recovery belongs to the originating task, not every task that can list
	// project-wide permissions, and never crosses project boundaries.
	otherTask := &models.Task{ProjectID: p.ID, Title: "Other recovery task", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, db.Tasks.Create(testOrgContext(t), otherTask))
	otherService, err := svc.ForTask(testOrgContext(t), p.ID, otherTask.ID)
	require.NoError(t, err)
	if err := otherService.SetEnabled(testOrgContext(t), p.ID, true); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, otherService.SetTaskEnabled(testOrgContext(t), p.ID, true))
	absent, err := otherService.PendingChromeImport(testOrgContext(t), p.ID)
	require.NoError(t, err)
	require.Nil(t, absent)
	absent, err = svc.PendingChromeImport(testOrgContext(t), "another-project")
	require.NoError(t, err)
	require.Nil(t, absent)

	progress, err := svc.repo.ChromeImportProgress(testOrgContext(t), p.ID, g.ID)
	require.NoError(t, err)
	require.Equal(t, 1, progress["Default"])
	before := writes
	count, err = svc.installChromeProfiles(testOrgContext(t), p.ID, g, progress, true, func(profile string) ([]map[string]any, error) {
		require.Equal(t, "Profile 1", profile)
		return []map[string]any{{"name": "session", "value": "fixture"}}, nil
	})
	require.NoError(t, err)
	require.Equal(t, 2, count)
	require.Equal(t, before+1, writes)
	pending, err = svc.PendingChromeImport(testOrgContext(t), p.ID)
	require.NoError(t, err)
	require.Nil(t, pending)
	require.NoError(t, svc.repo.RevokeChromeGrant(testOrgContext(t), p.ID, g.ID))
	_, err = svc.installChromeGrant(testOrgContext(t), p.ID, g)
	require.Error(t, err)
}

func TestManualChromeImportDoesNotResumeTask(t *testing.T) {
	db, svc, p, task := computerParityFixture(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) })
	picks := []models.ChromeCookieSelection{{Profile: "Default", Domain: "example.test", Name: "session", Path: "/"}}
	// Manual consent creates a grant without synthesizing an agent handoff.
	grant, err := svc.repo.CreateChromeGrant(testOrgContext(t), p.ID, "task", picks, -1)
	require.NoError(t, err)
	count, err := svc.installChromeProfiles(testOrgContext(t), p.ID, grant, map[string]int{}, false, func(string) ([]map[string]any, error) {
		return []map[string]any{{"name": "session", "value": "fixture"}}, nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, count)
	state, err := svc.Get(testOrgContext(t), p.ID)
	require.NoError(t, err)
	require.Empty(t, state.HandoffKind)
	input, err := db.ThreadInputs.FindOldestQueuedForTask(testOrgContext(t), task.ID)
	require.NoError(t, err)
	require.Nil(t, input)
	require.NoError(t, svc.SetTaskEnabled(testOrgContext(t), p.ID, false))
	_, err = svc.repo.CreateChromeGrant(testOrgContext(t), p.ID, "task", picks, -1)
	require.Error(t, err)
}
