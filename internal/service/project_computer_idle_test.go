package service

import (
	"context"
	"encoding/json"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestComputerIdlePolicyProtectsWorkAndHandoffs(t *testing.T) {
	db := teststores.New(t)
	project := &models.Project{Name: "Idle policy"}
	require.NoError(t, db.Projects.Create(testOrgContext(t), project))
	var candidates []string
	seconds, calls := 0, 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/desktop-idle-protection" {
			w.Write([]byte(`[]`))
			return
		}
		require.Equal(t, "/desktop-reap-one", r.URL.Path)
		var input struct {
			Candidates []string `json:"candidates"`
			Seconds    int      `json:"idle_seconds"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&input))
		candidates = append(candidates, input.Candidates...)
		seconds = input.Seconds
		calls++
		w.Write([]byte(`[]`))
	}))
	defer backend.Close()
	svc := NewProjectComputerService(db.Projects, &fakeComputerProvisioner{connection: ComputerConnection{Endpoint: backend.URL}})
	require.NoError(t, svc.repo.Configure(testOrgContext(t), project.ID, "local"))
	if err := svc.repo.SetEnabled(testOrgContext(t), project.ID, true); err != nil {
		t.Fatal(err)
	}
	state, err := svc.Get(testOrgContext(t), project.ID)
	require.NoError(t, err)
	require.Equal(t, 30, state.IdleMinutes)
	eligible := []string{}
	var unlocks []func()
	for _, kind := range []string{"completed", "pending", "running", "queued", "handoff", "lease", "operation", "control"} {
		status := models.StatusPending
		if kind == "running" {
			status = models.StatusRunning
		}
		if kind == "queued" {
			status = models.StatusQueued
		}
		if kind == "completed" {
			status = models.StatusCompleted
		}
		task := &models.Task{ProjectID: project.ID, Title: kind, Status: status, Category: models.CategoryActive, Priority: 2}
		require.NoError(t, db.Tasks.Create(testOrgContext(t), task))
		scoped, err := svc.ForTask(testOrgContext(t), project.ID, task.ID)
		require.NoError(t, err)
		if err := scoped.SetEnabled(testOrgContext(t), project.ID, true); err != nil {
			t.Fatal(err)
		}
		require.NoError(t, scoped.SetTaskEnabled(testOrgContext(t), project.ID, true))
		switch kind {
		case "operation":
			lock := scoped.lock(project.ID)
			lock.Lock()
			unlocks = append(unlocks, lock.Unlock)
		case "control":
			value, _ := svc.locks.LoadOrStore("control:"+project.ID+":"+task.ID, &sync.Mutex{})
			lock := value.(*sync.Mutex)
			lock.Lock()
			unlocks = append(unlocks, lock.Unlock)
		case "completed", "pending":
			eligible = append(eligible, ComputerDesktopID(task.ID))
		case "handoff":
			require.NoError(t, scoped.repo.RequestHandoff(testOrgContext(t), project.ID, "request_computer_help", "", "help", ""))
		case "lease":
			require.NoError(t, scoped.repo.Reserve(testOrgContext(t), project.ID, "agent"))
		}
	}
	require.NoError(t, svc.reapIdleDesktops(testOrgContext(t), project.ID))
	require.ElementsMatch(t, eligible, candidates)
	require.Equal(t, 1800, seconds)
	for _, unlock := range unlocks {
		unlock()
	}
	require.NoError(t, svc.SetIdleMinutes(testOrgContext(t), project.ID, 0))
	require.NoError(t, svc.reapIdleDesktops(testOrgContext(t), project.ID))
	require.Equal(t, 2, calls, "Never must not reap")
	require.Error(t, svc.SetIdleMinutes(testOrgContext(t), project.ID, -1))
	require.Error(t, svc.SetIdleMinutes(testOrgContext(t), project.ID, 10081))
	require.NoError(t, svc.SetIdleMinutes(testOrgContext(t), project.ID, 15))
	require.NoError(t, svc.reapIdleDesktops(testOrgContext(t), project.ID))
	require.Equal(t, 900, seconds)
}

func TestComputerIdleMaintenanceRestoresAndRetries(t *testing.T) {
	db := teststores.New(t)
	project := &models.Project{Name: "existing desktop"}
	require.NoError(t, db.Projects.Create(testOrgContext(t), project))
	calls := make(chan struct{}, 16)
	var count atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) == 1 {
			http.Error(w, "temporary failure", 503)
		} else {
			w.Write([]byte(`[]`))
		}
		calls <- struct{}{}
	}))
	defer backend.Close()
	svc := NewProjectComputerService(db.Projects, &fakeComputerProvisioner{connection: ComputerConnection{Endpoint: backend.URL}})
	require.NoError(t, svc.repo.Configure(testOrgContext(t), project.ID, "local"))
	if err := svc.repo.SetEnabled(testOrgContext(t), project.ID, true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(testOrgContext(t))
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); svc.runIdleMaintenance(ctx, 20*time.Millisecond) }()
	// Neither starting nor connecting to a desktop is necessary after app startup.
	for i := 0; i < 2; i++ {
		select {
		case <-calls:
		case <-time.After(5 * time.Second):
			t.Fatal("maintenance did not start or retry")
		}
	}
	cancel()
	<-done
	require.Eventually(t, func() bool { _, busy := svc.active.Load("idle-maintenance:" + project.ID); return !busy }, time.Second, time.Millisecond)
}

// Use the real hosted provisioner: the old per-tool sweep was conditional on
// concrete provisioner types and would not be exercised by a fake.
func TestComputerToolsDoNotWaitForIdleShutdown(t *testing.T) {
	db := teststores.New(t)
	project := &models.Project{Name: "Concurrent maintenance"}
	require.NoError(t, db.Projects.Create(testOrgContext(t), project))
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.Write([]byte(`{"ready":true,"isolation":1,"viewer_connections":1}`))
		case "/desktop-reap-one":
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.Write([]byte(`[]`))
		default:
			w.Write([]byte(`{"entries":[]}`))
		}
	}))
	defer backend.Close()
	defer close(release)
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(ComputerConnection{Endpoint: backend.URL, Token: "test-token"})
	}))
	defer control.Close()
	svc := NewProjectComputerService(db.Projects, &HostedComputerProvisioner{URL: control.URL, Token: "test-token"})
	require.NoError(t, svc.repo.Configure(testOrgContext(t), project.ID, "hosted"))
	if err := svc.repo.SetEnabled(testOrgContext(t), project.ID, true); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Active desktop", Status: models.StatusRunning, Category: models.CategoryActive, Priority: 2}
	require.NoError(t, db.Tasks.Create(testOrgContext(t), task))
	enabledTask, err := svc.ForTask(testOrgContext(t), project.ID, task.ID)
	require.NoError(t, err)
	if err := enabledTask.SetEnabled(testOrgContext(t), project.ID, true); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, enabledTask.SetTaskEnabled(testOrgContext(t), project.ID, true))
	idle := &models.Task{ProjectID: project.ID, Title: "Idle desktop", Status: models.StatusCompleted, Category: models.CategoryCompleted, Priority: 2}
	require.NoError(t, db.Tasks.Create(testOrgContext(t), idle))
	_, err = svc.ForTask(testOrgContext(t), project.ID, idle.ID)
	require.NoError(t, err)
	maintenanceCtx, cancel := context.WithCancel(testOrgContext(t))
	defer cancel()
	maintenanceDone := make(chan error, 1)
	go func() { maintenanceDone <- svc.reapIdleDesktops(maintenanceCtx, project.ID) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not start")
	}
	call, cancelCall := context.WithTimeout(testOrgContext(t), 2*time.Second)
	defer cancelCall()
	tools := svc.RuntimeTools(call, project.ID, task.ID)
	require.NotNil(t, tools)
	_, handled, bad, err := tools.Executor(call, "computer_files", json.RawMessage(`{"operation":"list_files","input":{}}`))
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, bad)
	select {
	case <-started:
		t.Fatal("tool started another cleanup sweep")
	default:
	}
	// It succeeded while cleanup was still blocked, not merely after a fast stop.
	select {
	case err := <-maintenanceDone:
		t.Fatalf("cleanup finished early: %v", err)
	default:
	}
	cancel()
	select {
	case <-maintenanceDone:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not cancel")
	}
}

func TestComputerCleanupDoesNotLockOtherCandidates(t *testing.T) {
	db := teststores.New(t)
	project := &models.Project{Name: "Separate cleanup locks"}
	require.NoError(t, db.Projects.Create(testOrgContext(t), project))
	started := make(chan string, 2)
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/desktop-reap-one" {
			var input struct {
				Candidates []string `json:"candidates"`
			}
			json.NewDecoder(r.Body).Decode(&input)
			started <- input.Candidates[0]
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		if strings.HasSuffix(r.URL.Path, "/recording") {
			w.Write([]byte(`{}`))
			return
		}
		w.Write([]byte(`[]`))
	}))
	defer backend.Close()
	defer close(release)
	svc := NewProjectComputerService(db.Projects, &fakeComputerProvisioner{connection: ComputerConnection{Endpoint: backend.URL}})
	require.NoError(t, svc.repo.Configure(testOrgContext(t), project.ID, "local"))
	if err := svc.repo.SetEnabled(testOrgContext(t), project.ID, true); err != nil {
		t.Fatal(err)
	}
	scopes := map[string]*ProjectComputerService{}
	for _, title := range []string{"A", "B"} {
		task := &models.Task{ProjectID: project.ID, Title: title, Status: models.StatusCompleted, Category: models.CategoryCompleted, Priority: 2}
		require.NoError(t, db.Tasks.Create(testOrgContext(t), task))
		scoped, err := svc.ForTask(testOrgContext(t), project.ID, task.ID)
		require.NoError(t, err)
		if err := scoped.SetEnabled(testOrgContext(t), project.ID, true); err != nil {
			t.Fatal(err)
		}
		require.NoError(t, scoped.SetTaskEnabled(testOrgContext(t), project.ID, true))
		scopes[ComputerDesktopID(task.ID)] = scoped
	}
	ctx, cancel := context.WithCancel(testOrgContext(t))
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- svc.reapIdleDesktops(ctx, project.ID) }()
	var stopping string
	select {
	case stopping = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not start")
	}
	for name, scoped := range scopes {
		if name == stopping {
			continue
		}
		taken := make(chan error, 1)
		go func() {
			tools := scoped.runtimeTools(ctx, project.ID, scoped.taskID)
			_, _, _, err := tools.Executor(ctx, "request_computer_help", json.RawMessage(`{"reason":"Help with this desktop"}`))
			taken <- err
		}()
		select {
		case err := <-taken:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("private handoff waited for unrelated shutdown")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not cancel")
	}
}
