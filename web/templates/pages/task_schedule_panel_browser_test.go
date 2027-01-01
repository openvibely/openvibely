package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
)

func TestTaskPanelScheduleSummary(t *testing.T) {
	for repeat, unit := range map[models.RepeatType]string{models.RepeatSeconds: "second", models.RepeatMinutes: "minute", models.RepeatHours: "hour", models.RepeatDaily: "day", models.RepeatWeekly: "week", models.RepeatMonthly: "month"} {
		for interval, want := range map[int]string{1: "Every " + unit, 2: "Every 2 " + unit + "s"} {
			if got := taskPanelScheduleLabel(models.Schedule{RepeatType: repeat, RepeatInterval: interval}); got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		}
	}
	next := time.Date(2026, 12, 22, 19, 28, 0, 0, time.Local)
	s := models.Schedule{RepeatType: models.RepeatOnce, Enabled: true, NextRun: &next}
	if got := taskPanelScheduleTiming(s); got != "Next: Dec 22, 2026 at 7:28 PM" {
		t.Error(got)
	}
	if got := taskPanelScheduleLabel(s); got != "Run once" {
		t.Error(got)
	}
	s.Enabled = false
	if got := taskPanelScheduleTiming(s); got != "Paused" {
		t.Error(got)
	}
}

// Regression for #1976: explicitly removing a schedule must discard its pause
// and other settings, while editing or canceling must retain the saved draft.
func TestBrowserFunctional_TaskScheduleDraftRemoval(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><html><head><link rel="stylesheet" href="%s"><link rel="stylesheet" href="%s"></head><body><form id="task-thread-form"></form>`, static.URL("app.css"), static.URL("app-utilities.css"))
		if err := TaskSchedulePanel(&models.Task{}, nil).Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `</body></html>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "draft-schedule-removal", func(b *composerFocusCDP) {
		b.waitFor("panel ready", `String(!!document.querySelector('[data-schedule-editor]')?.openScheduleEditor)`, "true")
		b.waitFor("empty schedule has the same gap as empty Workflow", `String(Math.abs(
			document.querySelector('[data-schedule-empty]').getBoundingClientRect().top -
			document.querySelector('[data-task-schedule-panel] h3').getBoundingClientRect().bottom - 12
		) < 1)`, "true")
		b.evaluate(`window.draftData=()=>JSON.stringify(Object.fromEntries(new FormData(document.getElementById('task-thread-form')))); window.setEditor=(date,repeat='once',interval='1',clear=true)=>{const f=document.querySelector('[data-schedule-editor-form]');f.elements.run_at.value=date;f.elements.repeat_type.value=repeat;f.elements.repeat_type.dispatchEvent(new Event('change'));f.elements.repeat_interval.value=interval;f.querySelector('[type="checkbox"]').checked=clear;window.refreshScheduleDateTimes(f);}; 'ready'`)
		initial := b.evaluate(`draftData()`)
		b.click(`[aria-label="Add schedule"]`)
		b.evaluate(`setEditor('2099-01-01T09:00'); 'set'`)
		b.click(`[data-schedule-save]`)
		b.click(`[data-draft-schedule-enabled]`)
		b.waitFor("paused card", `document.querySelector('[data-summary-timing]').textContent`, "Paused")
		b.click(`[data-draft-schedule-card] [data-schedule-open]`)
		b.click(`[data-draft-schedule-remove]`)
		b.waitFor("all fields reset", `draftData()`, initial)
		b.waitFor("removed card hidden", `String(document.querySelector('[data-draft-schedule-card]').hidden && !document.querySelector('[data-schedule-empty]').hidden)`, "true")
		b.click(`[aria-label="Add schedule"]`)
		b.evaluate(`setEditor('2099-02-01T10:30'); 'set'`)
		b.click(`[data-schedule-save]`)
		b.waitFor("replacement enabled toggle", `String(document.querySelector('[data-draft-schedule-enabled]').checked)`, "true")
		b.waitFor("replacement enabled submission", `new FormData(document.getElementById('task-thread-form')).get('schedule_enabled')`, "true")
		b.waitFor("one time label", `document.querySelector('[data-summary-title]').textContent`, "Run once")
		b.waitFor("replacement start time", `document.querySelector('[data-summary-timing]').textContent`, "Starts: Feb 1, 2099 at 10:30 AM")
		b.waitFor("replacement submitted time", `new FormData(document.getElementById('task-thread-form')).get('run_at')`, "2099-02-01T10:30")

		// Saving edits keeps the pause; canceling discards every unsaved editor field.
		b.click(`[data-draft-schedule-enabled]`)
		b.click(`[data-draft-schedule-card] [data-schedule-open]`)
		b.evaluate(`setEditor('2099-03-01T11:00','weekly','3',false); 'set'`)
		b.click(`[data-schedule-save]`)
		b.waitFor("edit retains pause", `new FormData(document.getElementById('task-thread-form')).get('schedule_enabled')`, "false")
		b.waitFor("edit retains unchecked toggle", `String(document.querySelector('[data-draft-schedule-enabled]').checked)`, "false")
		saved := b.evaluate(`draftData()`)
		b.click(`[data-draft-schedule-card] [data-schedule-open]`)
		b.evaluate(`setEditor('2099-04-01T12:00','daily','2',true); 'set'`)
		b.click(`[data-schedule-cancel]`)
		b.waitFor("cancel preserves saved settings", `draftData()`, saved)
		b.click(`[data-draft-schedule-card] [data-schedule-open]`)
		b.waitFor("reopen restores saved editor", `(function(){const f=document.querySelector('[data-schedule-editor-form]');return JSON.stringify([f.elements.run_at.value,f.elements.repeat_type.value,f.elements.repeat_interval.value,f.querySelector('[type="checkbox"]').checked]);})()`, `["2099-03-01T11:00","weekly","3",false]`)
		b.click(`[data-draft-schedule-remove]`)
		b.waitFor("recurring removal clears submitted settings", `draftData()`, initial)
		b.click(`[aria-label="Add schedule"]`)
		// The saved draft date is empty; opening the picker seeds the next minute.
		b.waitFor("fresh Add defaults", `(function(){const f=document.querySelector('[data-schedule-editor-form]');const delta=new Date(f.elements.run_at.value).getTime()-Date.now();return JSON.stringify([delta>0 && delta<=60000,f.elements.repeat_type.value,f.elements.repeat_interval.value,f.querySelector('[type="checkbox"]').checked,document.querySelector('[data-draft-schedule-enabled]').checked]);})()`, `[true,"once","1",true,true]`)
		b.click(`[data-schedule-cancel]`)
		b.waitFor("cancel fresh Add leaves no schedule", `draftData()`, initial)
	})
}
