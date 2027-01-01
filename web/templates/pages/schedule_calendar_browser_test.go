package pages

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/web/static"
)

func TestBrowserFunctional_ScheduleCalendarSelectionActions(t *testing.T) {
	testScheduleCalendarHeader(t, false, false, false)
}

func TestBrowserFunctional_ScheduleCalendarPausedHeader(t *testing.T) {
	testScheduleCalendarHeader(t, true, false, false)
}

func TestBrowserFunctional_ScheduleCalendarMobileSelectionPanel(t *testing.T) {
	testScheduleCalendarHeader(t, false, true, false)
}

func TestBrowserFunctional_ScheduleCalendarAllProjectsPaused(t *testing.T) {
	testScheduleCalendarHeader(t, true, false, true)
}

func TestBrowserFunctional_ScheduleCalendarMixedProjectPauses(t *testing.T) {
	testScheduleCalendarHeader(t, false, false, true)
}

// Regression for #1981: held activation keys must not toggle headings repeatedly.
func TestBrowserFunctional_ScheduleCalendarRepeatedHeadingKeys(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "calendar-key-repeat", Name: "Calendar"}
	week := 8
	for start := getStartOfWeek(week); start.AddDate(0, 0, 7).Sub(start) != 7*24*time.Hour; start = getStartOfWeek(week) {
		week++
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/schedule" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := Schedule([]models.Project{project}, &project, nil, week, nil, nil, models.ScheduleCalendarState{}).Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, fmt.Sprintf("%s/schedule?project_id=%s&week=%d", server.URL, project.ID, week), "schedule-key-repeat", func(b *composerFocusCDP) {
		b.waitFor("calendar controls", `String(!!window.updateScheduleSelection)`, "true")
		if got := b.evaluateAwait(`(async function() {
 const root=document.getElementById('schedule-content');
 const toolbar=root.querySelector('#schedule-selection-toolbar');
 const days=Array.from(root.querySelectorAll('[data-calendar-day]'));
 const hours=Array.from(root.querySelectorAll('[data-calendar-hour]'));
 const zones=Array.from(root.querySelectorAll('.drop-zone'));
 function check(value,message) { if(!value) throw new Error(message); }
 function keydown(label,key,repeat,modifiers) {
  label.focus();
  const event=new KeyboardEvent('keydown',Object.assign({key,repeat,bubbles:true,cancelable:true},modifiers));
  label.dispatchEvent(event);
  check(event.defaultPrevented,'handled key prevents default: '+JSON.stringify({key,repeat,modifiers}));
 }
 function release(label,key,modifiers) {
  label.dispatchEvent(new KeyboardEvent('keyup',Object.assign({key,bubbles:true,cancelable:true},modifiers)));
 }
 function selection(selectedDays,selectedHours,message) {
  days.forEach(label=>check(label.getAttribute('aria-pressed')===String(selectedDays.includes(label)),message+': day aria-pressed'));
  hours.forEach(label=>check(label.getAttribute('aria-pressed')===String(selectedHours.includes(label)),message+': hour aria-pressed'));
  zones.forEach(zone=>check(zone.classList.contains('schedule-day-selected')===(selectedDays.some(day=>day.dataset.calendarDay===zone.dataset.date)||selectedHours.some(hour=>hour.dataset.calendarHour===zone.dataset.hour)),message+': grid highlight'));
  const count=selectedDays.length+selectedHours.length;
  check(toolbar.querySelector('[data-selection-count]').textContent===count+' selected',message+': toolbar count');
  check(toolbar.getAttribute('aria-hidden')===String(count===0),message+': toolbar visibility');
 }
 const requests=[];
 window.fetch=async function(url,options) {
  check(url.includes('/schedule/calendar-action'),'expected calendar action');
  requests.push(JSON.parse(options.body));
  return new Response(JSON.stringify({}),{status:200,headers:{'Content-Type':'application/json'}});
 };
 htmx.ajax=function(){return Promise.resolve();};
 for (const key of ['Enter',' ']) {
  for (const label of [days[2],hours[9]]) {
   const selectedDays=label===days[2]?[label]:[];
   const selectedHours=label===hours[9]?[label]:[];
   keydown(label,key,false,{});
   selection(selectedDays,selectedHours,'initial '+key);
   for(let i=0;i<3;i++) {
    keydown(label,key,true,{});
    selection(selectedDays,selectedHours,'repeat '+key);
   }
   release(label,key,{});
   keydown(label,key,false,{});
   selection([],[],'new press deselects '+key);
   keydown(label,key,true,{});
   selection([],[],'repeat stays deselected '+key);
   release(label,key,{});
  }
  for (const modifiers of [{ctrlKey:true},{metaKey:true}]) {
   hours[14].dispatchEvent(new PointerEvent('pointerdown',{bubbles:true,cancelable:true,pointerType:'mouse',button:0,pointerId:8}));
   window.dispatchEvent(new PointerEvent('pointerup',{pointerId:8}));
   selection([],[hours[14]],'pointer selects 2 PM');
   keydown(hours[9],key,false,modifiers);
   selection([],[hours[9],hours[14]],'modified initial '+key);
   for(let i=0;i<3;i++) {
    keydown(hours[9],key,true,modifiers);
    selection([],[hours[9],hours[14]],'modified repeat '+key);
   }
   release(hours[9],key,modifiers);
   const skip=toolbar.querySelector('[data-calendar-action="skip"]');
   check(!skip.hidden && !skip.disabled,'Skip is available');
   skip.click();
   while(root.dataset.calendarBusy==='true') await new Promise(resolve=>setTimeout(resolve,10));
   check(requests.length===1,'one Skip request');
   const request=requests.pop();
   const expected=zones.filter(zone=>['9','14'].includes(zone.dataset.hour)).map(zone=>({schedule_id:'',start_at:Number(zone.dataset.start),end_at:Number(zone.dataset.end)}));
   check(expected.length===14 && expected.every(run=>run.end_at-run.start_at===3600),'ordinary week has fourteen one-hour windows');
   check(request.action==='skip' && request.skips.length===14,'Skip includes fourteen windows');
   expected.forEach(run=>check(request.skips.filter(actual=>actual.schedule_id===run.schedule_id && actual.start_at===run.start_at && actual.end_at===run.end_at).length===1,'Skip includes each exact window once'));
   keydown(hours[9],key,false,modifiers);
   selection([],[hours[14]],'new modified press removes only 9 AM');
   keydown(hours[9],key,true,modifiers);
   selection([],[hours[14]],'modified repeat stays deselected');
   release(hours[9],key,modifiers);
   toolbar.querySelector('[data-calendar-action="clear"]').click();
   selection([],[],'clear');
  }
 }
 return 'pass';
})()`); got != "pass" {
			t.Fatalf("heading keyboard regression: %s", got)
		}
	})
}

func testScheduleCalendarHeader(t *testing.T, paused, mobile, mixed bool) {
	t.Helper()
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "calendar-selection", Name: "Calendar"}
	if mixed {
		project.ID = models.AllProjectsID
	}
	day := getStartOfWeek(0).AddDate(0, 0, 1)
	var tasks []persistence.TaskWithSchedule
	for i := 0; i < 2; i++ {
		at := day.Add(8 * time.Hour)
		tasks = append(tasks, persistence.TaskWithSchedule{Task: models.Task{ID: fmt.Sprintf("t%d", i), ProjectID: project.ID, Title: fmt.Sprintf("Task %d", i)}, Schedule: &models.Schedule{ID: fmt.Sprintf("s%d", i), RunAt: at, NextRun: &at, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: i == 0 || mixed}})
	}
	for i := 2; i < 5; i++ {
		at := day.Add(12 * time.Hour)
		tasks = append(tasks, persistence.TaskWithSchedule{Task: models.Task{ID: fmt.Sprintf("t%d", i), ProjectID: project.ID, Title: fmt.Sprintf("Task %d", i)}, Schedule: &models.Schedule{ID: fmt.Sprintf("s%d", i), RunAt: at, NextRun: &at, RepeatType: models.RepeatMinutes, RepeatInterval: 10, Enabled: true}})
	}
	nine, ten := day.Add(9*time.Hour), day.Add(10*time.Hour)
	tasks = append(tasks, persistence.TaskWithSchedule{
		Task: models.Task{ID: "moved", ProjectID: project.ID, Title: "Moved run"},
		Schedule: &models.Schedule{ID: "moved", RunAt: nine, NextRun: &ten, RepeatType: models.RepeatMinutes,
			RepeatInterval: 90, Enabled: true, OccurrenceMoves: map[int64]int64{nine.Unix(): ten.Unix()}},
	})
	at := day.AddDate(0, 0, -1).Add(8 * time.Hour)
	tasks = append(tasks, persistence.TaskWithSchedule{Task: models.Task{ID: "unaffected", ProjectID: project.ID, Title: "Unaffected run"}, Schedule: &models.Schedule{ID: "unaffected", RunAt: at, NextRun: &at, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}})
	hourlyAt := day.AddDate(0, 0, -1).Add(50 * time.Minute)
	tasks = append(tasks, persistence.TaskWithSchedule{Task: models.Task{ID: "between-runs", ProjectID: project.ID, Title: "Hourly at fifty"}, Schedule: &models.Schedule{ID: "between-runs", RunAt: hourlyAt, NextRun: &hourlyAt, RepeatType: models.RepeatHours, RepeatInterval: 1, Enabled: true}})
	runner := `<script>
 window.addEventListener('DOMContentLoaded',function() {
  var nativeFetch = window.fetch;
  function report(status,message) { nativeFetch('/browser-result?status='+status+'&message='+encodeURIComponent(message||''),{method:'POST'}); }
  function check(value,message) { if(!value) throw new Error(message); }
  function tick() { return new Promise(function(resolve){setTimeout(resolve,30);}); }
  var requests=[];
  window.fetch=async function(url,opts) { if(url.includes('/schedule/calendar-action')) { var request=JSON.parse(opts.body);requests.push(request);var inverse=request.skips?{action:request.action==='skip'?'restore':'skip',skips:request.skips}:{action:'resume',schedule_ids:['s0','s1']};return new Response(JSON.stringify({undo:inverse}),{status:200,headers:{'Content-Type':'application/json'}}); } if(url.includes('/reschedule')) { requests.push({action:'drag',undo:opts.body.get('undo'),ids:opts.body.get('schedule_ids'),occurrences:JSON.parse(opts.body.get('occurrences'))});return new Response('',{status:200}); } return nativeFetch(url,opts); };
  var nativeAjax=htmx.ajax;
  htmx.ajax=function(){return Promise.resolve();};
  window.addEventListener('error',function(event){report('fail',event.message);});
  (async function(){
   var root=document.getElementById('schedule-content');
   root.querySelector('#schedule-timeline-container').scrollTop=0;
   var pageHeader=root.querySelector('[data-page-header]');
   var toolbar=root.querySelector('#schedule-selection-toolbar');
   var modifier=/Mac|iPhone|iPad|iPod/.test(navigator.platform)?'Command':'Ctrl';
   check(root.querySelector('[data-calendar-action="pause_all"]').textContent==='Pause all' && root.querySelector('[data-calendar-action="resume_all"]').textContent==='Resume all','project menu uses concise labels');
   var hintCard=root.querySelector('[data-schedule-card][data-has-schedule="true"]');
   check(!hintCard.dataset.ovTooltip.includes(hintCard.dataset.scheduleTitle) && hintCard.dataset.ovTooltip==='Select schedules ('+modifier+'+click)\nMore actions (Right-click)','card hover only shows commands on separate lines');
   check(hintCard.getAttribute('aria-description').includes(modifier+'+click'),'card selection hint available to assistive technology');
   check(root.querySelector('[data-calendar-day]').dataset.ovTooltip==='Select or deselect a day (Click)\nSelect multiple days ('+modifier+'+click)\nSelect days across headers (Click and drag)','day hover uses one line per command');
   check(!root.querySelector('#schedule-day-menu'),'day headers have no custom context menu');
   check(root.querySelector('.drop-zone').dataset.ovTooltip==='Select schedules (Drag empty space)','calendar space explains box selection');
   check(toolbar.querySelector('[data-calendar-action="clear"]').dataset.ovTooltip==='Clear selection (Esc)','clear hover explains escape shortcut');

   // Finish loading and deliver pending layout/scroll events before hovering:
   // the tooltip intentionally cancels pending hover hints when its owner scrolls.
   if(document.readyState!=='complete') await new Promise(resolve=>window.addEventListener('load',resolve,{once:true}));
   await new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)));
   hintCard.dispatchEvent(new PointerEvent('pointerover',{bubbles:true}));
   var hintDeadline=performance.now()+3000;
   while(!document.querySelector('#ov-shared-tooltip:not([hidden]) kbd') && performance.now()<hintDeadline) await tick();
   var hintKey=document.querySelector('#ov-shared-tooltip:not([hidden]) kbd');
   check(hintKey && hintKey.textContent===modifier+'+click','schedule hints use shared key badge');
   window.openVibelyTooltip.close();
   var menu=root.querySelector('#schedule-header-actions [data-menu-dropdown]');
   function checkHeaderAlignment() {
    var top=pageHeader.getBoundingClientRect().top+parseFloat(getComputedStyle(pageHeader).paddingTop);
    var titleRect=pageHeader.querySelector('h2').getBoundingClientRect();
    var navigation=pageHeader.nextElementSibling.getBoundingClientRect();
    var standardGap=8;
    check(Math.abs(navigation.top-titleRect.bottom-standardGap)<1,'navigation uses standard page header spacing, including during selection: expected '+standardGap+'px, got '+(navigation.top-titleRect.bottom)+'px; header height='+pageHeader.getBoundingClientRect().height+'px, actions height='+root.querySelector('#schedule-header-actions').getBoundingClientRect().height+'px');
    check(Math.abs(pageHeader.querySelector('h2').getBoundingClientRect().top-top)<1,'Schedule title uses standard page header top');
    check(Math.abs(root.querySelector('#schedule-header-actions').getBoundingClientRect().top-top)<1,'New button uses standard page header top');
   }
   checkHeaderAlignment();
   // The icon-only dropdown must not grow with the inherited text line box.
   // Font metrics differ between macOS and Linux browser runners.
   menu.style.lineHeight='40px';
   checkHeaderAlignment();
   menu.style.lineHeight='';
   check(pageHeader.contains(toolbar),'selection panel belongs in header');
   check(getComputedStyle(toolbar).display==='none','empty selection hides panel');
   check(!root.querySelector('#schedule-paused-status'),'no redundant paused header status');
   check(pageHeader.contains(menu),'calendar menu belongs beside New');
   check(menu.querySelector('button svg.h-5.w-5 path'),'standard SVG kebab');
   (function(){var kebab=menu.querySelector("button"),add=root.querySelector("[aria-label=\"New Scheduled Task\"]"),k=getComputedStyle(kebab),a=getComputedStyle(add),kr=kebab.getBoundingClientRect(),ar=add.getBoundingClientRect();check(kr.width===32&&kr.height===32&&kr.width===ar.width&&kr.top===ar.top&&k.borderTopLeftRadius===a.borderTopLeftRadius&&k.opacity==="0.75"&&a.opacity==="0.75"&&k.color===a.color&&kr.left-ar.right===2,"kebab matches New button: "+kr.width+"x"+kr.height+" r="+k.borderTopLeftRadius+" op="+k.opacity+"/"+a.opacity+" gap="+(kr.left-ar.right));})();
   check(!menu.hidden,'calendar menu stays visible');
   if (JSON.parse(root.querySelector('#schedule-calendar-controls').dataset.state).paused) {
    var pausedContext=root.querySelector('#schedule-context-menu');
    ['[data-calendar-day]','[data-calendar-hour]'].forEach(function(selector){
     var label=root.querySelector(selector);
     down(label);up();
     label.dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,cancelable:true,clientX:300,clientY:200}));
     check(pausedContext.classList.contains('hidden'),'paused selection must not open an empty context menu: '+selector);
     check(label.getAttribute('aria-pressed')==='true','paused right-click preserves selection: '+selector);
     check(toolbar.getAttribute('aria-hidden')==='false' && !toolbar.inert,'paused right-click keeps selection toolbar available: '+selector);
     toolbar.querySelector('[data-calendar-action="clear"]').click();
     check(label.getAttribute('aria-pressed')==='false','paused selection can still be cleared: '+selector);
    });
    check(requests.length===0,'paused selection sends no actions');
    check(root.querySelector('[data-calendar-action="pause_all"]').hidden,'paused project hides pause action');
    var resume=root.querySelector('[data-calendar-action="resume_all"]');
    check(!resume.hidden && menu.contains(resume),'resume remains in permanent menu');
    window.calendarTestRequests = requests;
    report('ready','');return;
   }
   check(root.querySelector('[data-calendar-action="resume_all"]').hidden,'active project offers pause only');
   if (JSON.parse(root.querySelector('#schedule-calendar-controls').dataset.state).project_pauses) {
    var pausedCard=root.querySelector('[data-schedule-id="s1"]');
    check(pausedCard.lastElementChild.textContent==='Paused' && pausedCard.dataset.skipStatus==='none','project pause is distinct from skip');
    selectScheduleContextCard(pausedCard);
    ['skip','restore','pause','resume'].forEach(action=>check(toolbar.querySelector('[data-calendar-action="'+action+'"]').hidden,'project-paused card hides '+action));
    toolbar.querySelector('[data-calendar-action="restore"]').click();await tick();
    check(requests.length===0 && !window._scheduleCalendarUndo,'paused-only card sends no restore or success');
    clearScheduleSelection();
    var dayHeader=root.querySelectorAll('[data-calendar-day]')[2];
    check(root.querySelector('.drop-zone[data-date="'+dayHeader.dataset.calendarDay+'"] [data-schedule-id="s1"]'),'date contains project-paused run');
    down(dayHeader);up();
    check(toolbar.querySelector('[data-calendar-action="restore"]').hidden,'date without real skips has no Unskip');
    toolbar.querySelector('[data-calendar-action="clear"]').click();
    var skipped=root.querySelector('[data-schedule-id="s0"]');
    check(skipped.lastElementChild.textContent==='Skipped','active project real skip label');
    selectScheduleContextCard(skipped);
    check(!toolbar.querySelector('[data-calendar-action="restore"]').hidden,'real skip offers Unskip');
    toolbar.querySelector('[data-calendar-action="restore"]').click();await tick();
    check(requests.length===1 && requests[0].skips[0].schedule_id==='s0','restore targets active project skip');
    check(window._scheduleCalendarUndo.message==='1 run(s) unskipped.','real restore feedback');
    window._scheduleCalendarUndo=null;
    window.fetch=async()=>new Response(JSON.stringify({undo:{action:'undo_projects',project_actions:{}}}),{status:200,headers:{'Content-Type':'application/json'}});
    toolbar.querySelector('[data-calendar-action="restore"]').click();await tick();
    check(!window._scheduleCalendarUndo,'empty inverse cannot record successful unskip');
    check(root.querySelector('[data-calendar-message]').textContent==='No skipped runs to restore.','no-op restore feedback');
    report('pass','');return;
   }
   var days=Array.from(root.querySelectorAll('[data-calendar-day]'));
   function down(el,options){ el.dispatchEvent(new PointerEvent('pointerdown',Object.assign({bubbles:true,cancelable:true,pointerType:'mouse',button:0,pointerId:8},options||{}))); }
   function up(){window.dispatchEvent(new PointerEvent('pointerup',{pointerId:8}));}
   function count(){return root.querySelectorAll('[data-calendar-day][aria-pressed="true"]').length;}
   // Model an excluded hour whose schedules have since been removed.
   root.querySelectorAll('.drop-zone[data-date="'+days[6].dataset.calendarDay+'"][data-hour="6"] [data-schedule-card]').forEach(card=>card.remove());
   down(days[6]);up();
   check(!root.querySelector('.drop-zone[data-date="'+days[6].dataset.calendarDay+'"][data-hour="6"] [data-schedule-card]'),'regression hour has no schedule cards');
   check(!toolbar.querySelector('[data-calendar-action="skip"]').hidden && !toolbar.querySelector('[data-calendar-action="restore"]').hidden,'day with only an empty-hour exclusion offers skip and unskip');
   toolbar.querySelector('[data-calendar-action="restore"]').click();await tick();
   var emptyDayRestore=requests.pop();
   check(emptyDayRestore.action==='restore' && emptyDayRestore.skips.length===1 && emptyDayRestore.skips[0].schedule_id==='' && emptyDayRestore.skips[0].start_at===Number(days[6].dataset.start) && emptyDayRestore.skips[0].end_at===Number(days[6].dataset.end),'day unskip sends the full selected date containing the empty-hour exclusion');
   toolbar.querySelector('[data-calendar-action="clear"]').click();
   var initialHeaderTop=days[1].getBoundingClientRect().top;
   check(root.querySelector('.drop-zone[data-date="'+days[6].dataset.calendarDay+'"][data-hour="23"] [data-schedule-id="between-runs"]').dataset.skipStatus==='none','pause between actual hourly runs does not mark the block skipped');
   down(days[0]);days[1].dispatchEvent(new PointerEvent('pointerover',{bubbles:true,buttons:1}));check(document.getElementById('ov-shared-tooltip').hidden,'day drag suppresses tooltip across headers');up();
   check(!toolbar.querySelector('[data-calendar-action="skip"]').hidden && toolbar.querySelector('[data-calendar-action="restore"]').hidden,'untouched day offers only skip');
   down(days[0]);up();
   check(count()===0 && getComputedStyle(toolbar).display==='none','second click deselects day and hides toolbar');
   down(days[0]);up();
   check(toolbar.querySelector('[data-calendar-action="skip"]').textContent==='Skip','single day label');
   down(days[3],{metaKey:true});up();
   check(toolbar.querySelector('[data-calendar-action="skip"]').textContent==='Skip','multiple day label');
   down(days[1]);up();
   check(toolbar.querySelector('[data-calendar-action="skip"]').textContent==='Skip' && toolbar.querySelector('[data-calendar-action="restore"]').textContent==='Unskip','one partially skipped day keeps concise action labels');
   check(days[1].getBoundingClientRect().top===initialHeaderTop,'selection toolbar must not shift headers: shift='+(days[1].getBoundingClientRect().top-initialHeaderTop)+'px, toolbar height='+toolbar.getBoundingClientRect().height+'px, scrollbar and borders='+(toolbar.offsetHeight-toolbar.clientHeight)+'px');down(days[3],{ctrlKey:true});up();check(count()===2,'nonconsecutive header selection');
   check(toolbar.querySelector('[data-calendar-action="skip"]').textContent==='Skip','partial date selection keeps the Skip label concise');
   check(toolbar.querySelector('[data-calendar-action="restore"]').textContent==='Unskip','partial date selection keeps the Unskip label concise');
   checkHeaderAlignment();
   var panel=toolbar.getBoundingClientRect(), viewport=root.querySelector('#schedule-calendar-viewport').getBoundingClientRect();
   var slot=root.querySelector('#schedule-selection-slot').getBoundingClientRect();
   var title=pageHeader.querySelector('h2').getBoundingClientRect(), actions=root.querySelector('#schedule-header-actions').getBoundingClientRect();
   check(panel.width>0 && panel.left>title.right && panel.right<actions.left,'panel has its own space between title and New');
   check(panel.bottom<=viewport.top,'selection panel never covers calendar cards');
   check(Math.abs((panel.left+panel.right)-(slot.left+slot.right))<2,'panel centered in available header space');
   check(parseFloat(getComputedStyle(toolbar).borderTopWidth)>0,'panel has visible border');
   check(parseFloat(getComputedStyle(toolbar.querySelector('[data-calendar-action="clear"]')).borderTopWidth)===0,'close button has no border');
   if(innerWidth<768) {
    toolbar.querySelector('[data-calendar-action="clear"]').click();
    check(getComputedStyle(toolbar).display==='none','clearing selection hides panel');
   report('pass','');return;
   }
   var selectionMenu=root.querySelector('#schedule-context-menu');
   function context(el){el.dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,cancelable:true,clientX:300,clientY:200}));}
   context(days[1]);
   check(count()===2 && !selectionMenu.classList.contains('hidden'),'right-click preserves selected dates and opens menu');
   check(Array.from(selectionMenu.querySelectorAll('[data-schedule-context-action]')).every(button=>button.hidden),'date menu hides task actions');
   check(selectionMenu.querySelector('[data-calendar-action="pause"]').hidden,'date menu hides pause');
   selectionMenu.querySelector('[data-calendar-action="skip"]').click();await tick();
   check(requests[0].skips.length===2,'skip must send two exact date windows');
   check(requests[0].skips[0].start_at===Number(days[1].dataset.start),'first date epoch');
   check(requests[0].skips[1].start_at===Number(days[3].dataset.start),'second date epoch');
   var hours=Array.from(root.querySelectorAll('[data-calendar-hour]'));
   function hourCount(){return hours.filter(label=>label.getAttribute('aria-pressed')==='true').length;}
   down(hours[9]);up();
   check(count()===0 && hourCount()===1,'time selection replaces day selection');
   check(root.querySelectorAll('.drop-zone.schedule-day-selected').length===7,'hour highlights every displayed date');
   check(toolbar.querySelector('[data-calendar-action="skip"]').textContent==='Skip','hour action label');
   down(hours[14],{metaKey:true});up();
   check(hourCount()===2,'Command-click adds nonadjacent hour');
   down(hours[9],{ctrlKey:true});up();
   check(hourCount()===1 && hours[14].getAttribute('aria-pressed')==='true','Ctrl-click toggles selected hour');
   hours[9].dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',metaKey:true,bubbles:true,cancelable:true}));
   check(hourCount()===2,'keyboard modifier adds hour');
   context(hours[9]);
   check(hourCount()===2 && !selectionMenu.classList.contains('hidden'),'right-click preserves nonadjacent hours');
   document.body.dispatchEvent(new PointerEvent('pointerdown',{bubbles:true,button:0}));document.body.dispatchEvent(new MouseEvent('click',{bubbles:true,cancelable:true}));
   check(selectionMenu.classList.contains('hidden') && toolbar.getAttribute('aria-hidden')==='false' && hourCount()===2,'outside click restores toolbar without clearing hours');
   var selectedZone=root.querySelector('.drop-zone[data-hour="9"]');
   context(selectedZone.querySelector('[data-schedule-card]') || selectedZone);
   check(hourCount()===2 && !selectionMenu.classList.contains('hidden'),'right-click selected grid preserves hours even over a card');
   selectionMenu.querySelector('[data-calendar-action="skip"]').click();await tick();
   var hourRequest=requests.pop();
   check(hourRequest.action==='skip' && hourRequest.skips.length===14,'two hours send fourteen exact windows');
   hourRequest.skips.forEach(function(run){
    check(run.schedule_id==='' && run.end_at>run.start_at,'hour windows apply project-wide');
    check(Array.from(root.querySelectorAll('.drop-zone')).some(zone=>['9','14'].includes(zone.dataset.hour) && Number(zone.dataset.start)===run.start_at && Number(zone.dataset.end)===run.end_at),'request uses server-local cell bounds');
   });
   root.querySelector('[data-calendar-action="undo"]').click();await tick();
   var hourUndo=requests.pop();
   check(hourUndo.action==='restore' && JSON.stringify(hourUndo.skips)===JSON.stringify(hourRequest.skips),'hour undo sends the returned inverse with exact windows');
   down(hours[8]);up();
   check(!toolbar.querySelector('[data-calendar-action="restore"]').hidden,'hour containing skipped run offers unskip');
   context(hours[8]);
   selectionMenu.querySelector('[data-calendar-action="restore"]').click();await tick();
   var restoreRequest=requests.pop();
   check(restoreRequest.action==='restore' && restoreRequest.skips.length===1 && restoreRequest.skips[0].start_at===Number(root.querySelector('.drop-zone[data-date="'+days[1].dataset.calendarDay+'"][data-hour="8"]').dataset.start),'restore targets only affected hour windows');
   down(hours[6]);up();
   check(!toolbar.querySelector('[data-calendar-action="restore"]').hidden,'empty hour with project exclusion offers unskip');
   toolbar.querySelector('[data-calendar-action="restore"]').click();await tick();
   check(requests.pop().skips.length===2,'empty hour restores only excluded dates');
   down(hours[2]);
   var savedElementFromPoint=document.elementFromPoint;
   document.elementFromPoint=function(){return hours[4];};
   window.dispatchEvent(new PointerEvent('pointermove',{pointerId:8,clientX:10,clientY:10}));up();
   document.elementFromPoint=savedElementFromPoint;
   check(hourCount()===3,'drag time column selects consecutive hours');
   toolbar.querySelector('[data-calendar-action="clear"]').click();
   check(hourCount()===0 && getComputedStyle(toolbar).display==='none','clear removes hour selection');
   down(hours[9]);up();down(hours[9]);up();
   check(hourCount()===0,'second plain click deselects hour');
   down(hours[9]);up();
   document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));
   check(hourCount()===0,'escape clears hour selection');
   down(hours[9]);up();
   hintCard.dispatchEvent(new MouseEvent('click',{bubbles:true,metaKey:true}));
   check(hourCount()===0 && selectedScheduleCards.has(hintCard),'card selection clears selected hours');
   clearScheduleSelection();
   root.querySelector('#schedule-timeline-container').scrollTop=0;
   down(days[1]);up();down(days[4],{shiftKey:true});up();check(count()===1 && days[4].getAttribute('aria-pressed')==='true','shift-click behaves like a normal click without selecting a range');
   down(days[1]);
   var headerRect=days[3].getBoundingClientRect();
   window.dispatchEvent(new PointerEvent('pointermove',{pointerId:8,clientX:headerRect.left+10,clientY:headerRect.top+10}));
   up();check(count()===3,'header drag selects range');
   document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));check(count()===0,'escape clears dates');
   function hourCard(id) { return root.querySelector('.drop-zone[data-date="'+days[1].dataset.calendarDay+'"][data-hour="12"] [data-schedule-id="'+id+'"]'); }
   ['s2','s3'].forEach(function(id) {
    var partial=hourCard(id);
    check(partial.lastElementChild.textContent==='Partially skipped · 6 runs','partial exclusion label '+id);
    check(partial.dataset.calendarMuted==='false','partial exclusion stays active '+id);
    check(!getComputedStyle(partial.firstElementChild).textDecorationLine.includes('line-through'),'partial exclusion title stays normal '+id);
   });
   var moved=root.querySelector('.drop-zone[data-date="'+days[1].dataset.calendarDay+'"][data-hour="10"] [data-schedule-id="moved"]');
   check(moved.lastElementChild.textContent==='Partially skipped · 2 runs','skipped 10 AM move and active 10:30 AM run: '+moved.lastElementChild.textContent);
   check(moved.dataset.calendarMuted==='false','mixed moved and regular runs stay active');
   check(hourCard('s4').lastElementChild.textContent==='Skipped · 6 runs','adjacent exclusions fully cover block');
   var a=root.querySelector('[data-schedule-id="s0"]'),b=root.querySelector('[data-schedule-id="s1"]');
   check(a.lastElementChild.textContent==='Skipped','skipped run status');
   check(b.lastElementChild.textContent==='Paused','paused schedule status');
   check(getComputedStyle(a.firstElementChild).textDecorationLine.includes('line-through'),'skipped name struck through');
   check(getComputedStyle(a).opacity==='0.5','skipped card muted');
   check(Array.from(root.querySelectorAll('[data-schedule-id="s0"]')).slice(1).every(function(card){return card.dataset.calendarMuted==='false';}),'other dates must stay normal');
   function visible(action) { return !root.querySelector('#schedule-context-menu [data-calendar-action="'+action+'"]').hidden; }
   var normal=Array.from(root.querySelectorAll('[data-schedule-id="s0"]'))[1];
   selectScheduleContextCard(normal);
   check(visible('skip') && visible('pause') && !visible('restore') && !visible('resume'),'normal run only offers skip and pause');
   check(toolbar.querySelector('[data-calendar-action="skip"]').textContent==='Skip' && toolbar.querySelector('[data-calendar-action="pause"]').textContent==='Pause','single occurrence uses concise action labels');
   check(root.querySelector('#schedule-context-menu [data-schedule-context-action="run"]').textContent==='Run' && root.querySelector('#schedule-context-menu [data-schedule-context-action="edit"]').textContent==='Edit','card menu uses concise Run and Edit labels');
   var grouped=Array.from(root.querySelectorAll('[data-schedule-id="s2"]')).find(c=>c.dataset.skipStatus==='none');
   check(grouped.lastElementChild.textContent.trim()==='every 10 minutes · 6 runs','grouped card shows its run count');
   down(grouped); check(!window._schedulePointerDrag,'a grouped card cannot start a drag'); up();
   grouped.dispatchEvent(new MouseEvent('click',{bubbles:true,ctrlKey:true}));
   check(selectedScheduleCards.has(normal)&&selectedScheduleCards.has(grouped),'mixed selection');
   down(normal); check(!window._schedulePointerDrag,'mixed selection cannot start a drag'); up();
   clearScheduleSelection();
   selectScheduleContextCard(hourCard('s2'));
   check(toolbar.querySelector('[data-calendar-action="skip"]').textContent==='Skip','hour block acts on multiple runs');
   clearScheduleSelection();
   selectScheduleContextCard(a);
   check(!visible('skip') && visible('restore') && visible('pause') && !visible('resume'),'skipped run only offers unskip and pause');
   check(root.querySelector('#schedule-context-menu [data-calendar-action="restore"]').textContent==='Unskip','single run uses singular unskip label');
   selectScheduleContextCard(b);
   check(!visible('skip') && !visible('restore') && !visible('pause') && visible('resume'),'paused schedule only offers resume');
   check(menu.contains(root.querySelector('[data-calendar-action="pause_all"]')),'pause all belongs in overflow');
   clearScheduleSelection();
   a.dispatchEvent(new MouseEvent('click',{bubbles:true,ctrlKey:true}));b.dispatchEvent(new MouseEvent('click',{bubbles:true,ctrlKey:true}));
   a.dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,cancelable:true,clientX:300,clientY:200}));
   b.dispatchEvent(new PointerEvent('pointerover',{bubbles:true}));check(document.getElementById('ov-shared-tooltip').hidden,'context menu suppresses other card hints');
   root.querySelector('.drop-zone').dispatchEvent(new PointerEvent('pointerover',{bubbles:true}));check(document.getElementById('ov-shared-tooltip').hidden,'context menu suppresses empty cell hints');
   check(selectedScheduleCards.size===2,'right click must preserve multi-selection');
   check(getComputedStyle(toolbar).display==='none' && toolbar.inert,'context menu hides and disables header controls for multiple cards');
   document.body.dispatchEvent(new PointerEvent('pointerdown',{bubbles:true,button:0}));document.body.dispatchEvent(new MouseEvent('click',{bubbles:true,cancelable:true}));
   check(getComputedStyle(toolbar).display!=='none' && !toolbar.inert,'dismissing context menu restores selection controls');
   clearScheduleSelection();
   a.dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,cancelable:true,clientX:300,clientY:200}));
   check(selectedScheduleCards.size===1 && getComputedStyle(toolbar).display==='none','right click on one card only shows context controls');
   document.body.dispatchEvent(new PointerEvent('pointerdown',{bubbles:true,button:0}));document.body.dispatchEvent(new MouseEvent('click',{bubbles:true,cancelable:true}));
   b.dispatchEvent(new MouseEvent('click',{bubbles:true,ctrlKey:true}));
   a.dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,cancelable:true,clientX:300,clientY:200}));
   root.querySelector('#schedule-context-menu [data-calendar-action="pause"]').click();await tick();
   check(window._scheduleCalendarUndo.message==='1 schedule(s) paused.','brief feedback counts eligible schedules');
   check(window._scheduleCalendarUndo.expires>Date.now() && window._scheduleCalendarUndo.expires<=Date.now()+6000,'feedback expires');
   check(requests[1].action==='pause' && requests[1].schedule_ids.length===1 && requests[1].schedule_ids[0]==='s0','context pause must affect only eligible schedules');
   clearScheduleSelection();
   var zone=a.closest('.drop-zone');zone.scrollIntoView({block:'center'});
   var ar=a.getBoundingClientRect(),br=b.getBoundingClientRect(),zr=zone.getBoundingClientRect();
   down(zone,{clientX:zr.left+1,clientY:ar.top-1});
   window.dispatchEvent(new PointerEvent('pointermove',{pointerId:8,clientX:zr.right-1,clientY:br.bottom+1,cancelable:true}));
   check(selectedScheduleCards.has(a)&&selectedScheduleCards.has(b),'box must select both cards');
   check(getComputedStyle(toolbar).visibility==='visible','header panel remains visible during selection drag');
   window.dispatchEvent(new PointerEvent('pointermove',{pointerId:8,clientX:innerWidth+100,clientY:innerHeight+100,cancelable:true}));
   var box=root.ownerDocument.querySelector('.schedule-selection-box').getBoundingClientRect();
   var grid=root.querySelector('#schedule-timeline-container').getBoundingClientRect();
   check(box.left>=grid.left && box.top>=grid.top && box.right<=grid.right && box.bottom<=grid.bottom,'selection box stays inside calendar');
   window.dispatchEvent(new PointerEvent('pointermove',{pointerId:8,clientX:zr.right-1,clientY:br.bottom+1,cancelable:true}));
   up();
   check(getComputedStyle(toolbar).visibility==='visible','selection panel returns after drag');
   var target=root.querySelector('.drop-zone[data-date="'+zone.dataset.date+'"][data-hour="10"]');
   var beforeRequests=requests.length, beforeUndo=window._scheduleCalendarUndo;
   var navigate=window.openVibelyNavigate, navigations=0, stopScroll=window.stopPointerAutoScroll, stops=0;
   window.openVibelyNavigate=function(){navigations++;};
   window.stopPointerAutoScroll=function(){stops++;return stopScroll.apply(this,arguments);};
   try {
    for(var grouped of [false,true]) {
     clearScheduleSelection(); selectScheduleContextCard(a);
     if(grouped)b.dispatchEvent(new MouseEvent('click',{bubbles:true,ctrlKey:true}));
     var source=a.getBoundingClientRect(), destination=target.getBoundingClientRect();
     var parentA=a.parentElement,parentB=b.parentElement;
     var send=function(type,x,y){a.dispatchEvent(new PointerEvent(type,{bubbles:true,cancelable:true,pointerType:'mouse',button:0,pointerId:19,clientX:x,clientY:y,detail:type==='click'?1:0}));};
     send('pointerdown',source.left+5,source.top+5);send('pointermove',destination.left+10,destination.top+10);
     check(a.classList.contains('dragging')&&(!grouped||b.classList.contains('dragging')),'cancel fixture starts card drag');
     var motions=window._schedulePointerDrag.motions.slice(), lastDrop=window._schedulePointerDrag.dropZone, stopsBefore=stops;
     check(lastDrop===target,'cancel fixture has valid drop target');
     document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true,cancelable:true}));
     check(!window._schedulePointerDrag && selectedScheduleCards.size===0 && !a.classList.contains('dragging') && !b.classList.contains('dragging'),'Escape clears active drag and selection immediately');
     check(!document.documentElement.classList.contains('drag-cursor-active')&&!document.body.classList.contains('drag-cursor-active')&&stops>stopsBefore && !lastDrop.style.outline && !lastDrop.style.backgroundColor,'Escape clears drag cursor, target feedback and autoscroll');
     check(a.parentElement===parentA && b.parentElement===parentB && motions.every(m=>!m.placeholder.isConnected),'Escape restores original cards and placeholders');
     await tick();send('pointermove',destination.left+10,destination.top+10);send('pointerup',destination.left+10,destination.top+10);await tick();send('click',destination.left+10,destination.top+10);
     check(requests.length===beforeRequests && navigations===0 && window._scheduleCalendarUndo===beforeUndo,'cancelled release and delayed click do not move or navigate');
    }
    var fresh=a.getBoundingClientRect();
    a.dispatchEvent(new PointerEvent('pointerdown',{bubbles:true,cancelable:true,pointerType:'mouse',button:0,pointerId:19,clientX:fresh.left+5,clientY:fresh.top+5}));
    a.dispatchEvent(new PointerEvent('pointerup',{bubbles:true,cancelable:true,pointerType:'mouse',pointerId:19,clientX:fresh.left+5,clientY:fresh.top+5}));await tick();
    a.dispatchEvent(new PointerEvent('click',{bubbles:true,cancelable:true,pointerType:'mouse',pointerId:19,detail:1}));
    check(navigations===1 && requests.length===beforeRequests,'fresh same-pointer click works after Escape');
   } finally {window.openVibelyNavigate=navigate;window.stopPointerAutoScroll=stopScroll;}
   selectScheduleContextCard(a);b.dispatchEvent(new MouseEvent('click',{bubbles:true,ctrlKey:true}));
   ar=a.getBoundingClientRect();var tr=target.getBoundingClientRect();
   a.dispatchEvent(new PointerEvent('pointerdown',{bubbles:true,cancelable:true,pointerType:'mouse',button:0,pointerId:9,clientX:ar.left+5,clientY:ar.top+5}));
   a.dispatchEvent(new PointerEvent('pointermove',{bubbles:true,cancelable:true,pointerType:'mouse',pointerId:9,clientX:tr.left+10,clientY:tr.top+10}));
   check(a.classList.contains('dragging')&&b.classList.contains('dragging'),'box-selected group must move together');
   a.dispatchEvent(new PointerEvent('pointerup',{bubbles:true,cancelable:true,pointerType:'mouse',pointerId:9,clientX:tr.left+10,clientY:tr.top+10}));await tick();
   check(requests[2].action==='drag'&&requests[2].ids==='s0,s1','group drag must send both IDs');
   check(requests[2].occurrences.s0[0]===Number(a.dataset.occurrenceFirst)&&requests[2].occurrences.s1[0]===Number(b.dataset.occurrenceFirst),'group drag must identify each occurrence');
   var pending=window._scheduleCalendarUndo;
   check(pending.message==='2 runs moved.' && pending.action.action==='move' && pending.expires>Date.now()+5000 && pending.expires<=Date.now()+6000,'drag replaces previous Undo for six seconds');
   root.querySelector('[data-calendar-action="undo"]').click();await tick();
   var reverse=requests.pop();
   check(reverse.action==='drag' && reverse.undo==='true' && reverse.ids==='s0,s1' && JSON.stringify(reverse.occurrences)===JSON.stringify(requests[2].occurrences),'Undo reverses the whole drag');
   check(!window._scheduleCalendarUndo.action && window._scheduleCalendarUndo.message==='Change undone.','drag undo consumed');
   var dragFetch=window.fetch, dragAjax=htmx.ajax, dragToast=window.showToast, conflictMessage, conflictRefresh;
   window.fetch=async()=>new Response('',{status:409});
   window.showToast=message=>{conflictMessage=message;};
   htmx.ajax=async(method,url,options)=>{conflictRefresh=method==='GET' && url.startsWith('/schedule?') && options.target==='#schedule-content';};
   a.dispatchEvent(new PointerEvent('pointerdown',{bubbles:true,cancelable:true,pointerType:'mouse',button:0,pointerId:10,clientX:ar.left+5,clientY:ar.top+5}));
   a.dispatchEvent(new PointerEvent('pointermove',{bubbles:true,cancelable:true,pointerType:'mouse',pointerId:10,clientX:tr.left+10,clientY:tr.top+10}));
   a.dispatchEvent(new PointerEvent('pointerup',{bubbles:true,cancelable:true,pointerType:'mouse',pointerId:10,clientX:tr.left+10,clientY:tr.top+10}));await tick();
   check(conflictRefresh && conflictMessage.includes('schedule changed'),'stale drag must explain conflict and reload calendar');
   window.fetch=dragFetch;htmx.ajax=dragAjax;window.showToast=dragToast;
   selectScheduleContextCard(a);
   root.querySelector('#schedule-context-menu [data-calendar-action="restore"]').click();await tick();
   check(requests[3].action==='restore' && requests[3].skips.length===1 && requests[3].skips[0].schedule_id==='s0','unskip targets only selected skipped runs');
   check(window._scheduleCalendarUndo.message==='1 run(s) unskipped.','unskip feedback uses matching terminology');
   // A later failure gets a fresh notification lifetime even after Undo expired.
   window._scheduleCalendarUndo.expires=Date.now()-1000;
   var nativeTimeout=window.setTimeout, feedbackDelay;
   window.setTimeout=function(callback,delay) {
    if (String(callback).includes("box.classList.add('hidden')")) feedbackDelay=delay;
    return nativeTimeout(callback,delay);
   };
   window.fetch=async function(){return new Response(JSON.stringify({message:'Calendar update failed'}),{status:500,headers:{'Content-Type':'application/json'}});};
   root.querySelector('#schedule-context-menu [data-calendar-action="restore"]').click();await tick();
   var feedback=root.querySelector('#schedule-calendar-feedback');
   check(feedbackDelay===6000,'failed action must receive a fresh six-second lifetime');
   check(!feedback.classList.contains('hidden'),'error must remain visible after expired success');
   check(feedback.querySelector('[data-calendar-message]').textContent==='Calendar update failed','server error is displayed');
   check(feedback.querySelector('[data-calendar-action="undo"]').classList.contains('hidden'),'failed action must not offer Undo');
   window.setTimeout=nativeTimeout;
   var style=document.createElement('style'); style.textContent='#schedule-timeline-container {max-width:600px; max-height:320px;}'; document.head.appendChild(style);
   // Use the real HTMX replacement path for scroll preservation.
   htmx.ajax=nativeAjax;
   window.fetch=async function(){return new Response(JSON.stringify({undo:{action:'resume_all'}}),{status:200,headers:{'Content-Type':'application/json'}});};
   var timeline=root.querySelector('#schedule-timeline-container');
   timeline.style.height='320px'; timeline.style.flex='none'; timeline.style.width='600px';
   timeline.scrollTop=143; timeline.scrollLeft=89;
   var expectedTop=timeline.scrollTop, expectedLeft=timeline.scrollLeft;
   check(expectedTop>0 && expectedLeft>0,'scroll regression exercises both axes');
   var swapped=new Promise(function(resolve){document.body.addEventListener('htmx:afterSettle',resolve,{once:true});});
   root.querySelector('[data-calendar-action="pause_all"]').click();
   await swapped;
   var replacement=document.querySelector('#schedule-content');
   check(replacement!==root && !root.isConnected,'calendar action really replaces the fragment');
   timeline=replacement.querySelector('#schedule-timeline-container');
   check(timeline.scrollTop===expectedTop && timeline.scrollLeft===expectedLeft,'calendar action preserves both scroll axes after scripts and HTMX settle');
   var originalToast=window.showToast,permissionToasts=[];window.showToast=m=>permissionToasts.push(m);
   window.fetch=async()=>new Response(JSON.stringify({message:'Editor access required'}),{status:403,headers:{'X-OpenVibely-Permission-Denied':'true'}});
   var feedbackBefore=replacement.querySelector('#schedule-calendar-feedback').innerHTML;
   var undoBefore=window._scheduleCalendarUndo;
   // Permission handling reads a cloned response body asynchronously. Observe the
   // action's completion instead of assuming that a timer means the body was read.
   var permissionActionFinished=new Promise(function(resolve){
    var observer=new MutationObserver(function(){
     if(replacement.dataset.calendarBusy==='false') { observer.disconnect();resolve(); }
    });
    observer.observe(replacement,{attributes:true,attributeFilter:['data-calendar-busy']});
   });
   replacement.querySelector('[data-calendar-action="pause_all"]').click();
   await permissionActionFinished;
   check(permissionToasts.length===1&&permissionToasts[0]==='Editor access required','calendar permission toast');
   check(replacement.isConnected&&replacement.querySelector('#schedule-calendar-feedback').innerHTML===feedbackBefore&&window._scheduleCalendarUndo===undoBefore,'denial preserves calendar and feedback');
   window.showToast=originalToast;
   report('pass','');
  })().catch(function(error){report('fail',error.stack||error.message);});
 });
 </script>`
	result := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/browser-result" {
			result <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path != "/schedule" {
			http.NotFound(w, r)
			return
		}
		var out bytes.Buffer
		state := models.ScheduleCalendarState{Paused: paused, Skips: []models.ScheduleSkip{
			{StartAt: day.Add(6 * time.Hour).Unix(), EndAt: day.Add(7 * time.Hour).Unix()},
			// An exclusion between actual hourly runs must not mark the block skipped.
			{StartAt: day.AddDate(0, 0, 5).Add(23 * time.Hour).Unix(), EndAt: day.AddDate(0, 0, 5).Add(23*time.Hour + 30*time.Minute).Unix()},
			// A partial exclusion without cards must still be restorable from its date header.
			{StartAt: day.AddDate(0, 0, 5).Add(6 * time.Hour).Unix(), EndAt: day.AddDate(0, 0, 5).Add(7 * time.Hour).Unix()},
			{ScheduleID: "moved", StartAt: ten.Unix(), EndAt: ten.Unix() + 1},
			{ScheduleID: "s0", StartAt: day.Add(8 * time.Hour).Unix(), EndAt: day.Add(8*time.Hour).Unix() + 1},
			{ScheduleID: "s2", StartAt: day.Add(12*time.Hour + 20*time.Minute).Unix(), EndAt: day.Add(12*time.Hour + 30*time.Minute).Unix()},
			{ScheduleID: "s3", ProjectWide: true, StartAt: day.Add(12 * time.Hour).Unix(), EndAt: day.Add(13 * time.Hour).Unix()},
			{ScheduleID: "s3", StartAt: day.Add(12*time.Hour + 20*time.Minute).Unix(), EndAt: day.Add(12*time.Hour + 30*time.Minute).Unix(), Restored: true},
			{ScheduleID: "s4", StartAt: day.Add(12 * time.Hour).Unix(), EndAt: day.Add(12*time.Hour + 30*time.Minute).Unix()},
			{ScheduleID: "s4", StartAt: day.Add(12*time.Hour + 30*time.Minute).Unix(), EndAt: day.Add(13 * time.Hour).Unix()},
		}}
		if mixed {
			state.ProjectPauses = map[string]int64{"s1": day.AddDate(0, 0, -1).Unix()}
		}
		component := Schedule([]models.Project{project}, &project, tasks, 0, nil, nil, state)
		if r.Header.Get("HX-Request") == "true" {
			component = ScheduleContent(&project, tasks, 0, nil, nil, state)
		}
		if err := component.Render(context.Background(), &out); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(strings.Replace(out.String(), "</head>", runner+"</head>", 1)))
	}))
	defer server.Close()
	if paused {
		runComposerFocusCDP(t, chrome, server.URL+"/schedule?project_id="+project.ID, "schedule-paused-menu", func(b *composerFocusCDP) {
			select {
			case outcome := <-result:
				if outcome != "ready:" {
					t.Fatalf("paused calendar setup: %s", outcome)
				}
			case <-time.After(60 * time.Second):
				t.Fatal("timed out waiting for paused calendar setup")
			}
			b.waitFor("setup notifications to clear", `String(!document.querySelector('.toast-notification'))`, "true")
			b.click(`#schedule-header-actions [aria-label="Calendar actions"]`)
			b.click(`#schedule-header-actions [data-calendar-action="resume_all"]`)
			b.waitFor("resume action finished", `document.querySelector('#schedule-content').dataset.calendarBusy`, "false")
			if got := b.evaluate(`JSON.stringify(window.calendarTestRequests.map(request => request.action))`); got != `["resume_all"]` {
				t.Fatalf("expected exactly one resume_all request, got %s", got)
			}
		})
		return
	}
	windowSize := "--window-size=1440,1200"
	if mobile {
		windowSize = "--window-size=500,900"
	}
	// --test-type suppresses the --no-sandbox warning infobar, which can appear mid-test and resize the viewport.
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--test-type", "--disable-gpu", "--disable-dev-shm-usage", "--disable-background-networking", "--disable-background-timer-throttling", "--no-first-run", windowSize, server.URL+"/schedule?project_id="+project.ID)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatal(err)
	}
	var outcome string
	select {
	case outcome = <-result:
	case <-time.After(60 * time.Second):
		outcome = "fail: timed out"
	}
	stopBrowserProcess(cmd)
	if !strings.HasPrefix(outcome, "pass:") {
		t.Fatalf("calendar browser test: %s\n%s", outcome, stderr.String())
	}
}

func reloadScheduleCalendar(b *composerFocusCDP) {
	b.t.Helper()
	// Consume the initial navigation's load event before waiting for the reload.
	b.waitForPageLoad(0)
	b.evaluate(`window.calendarBeforeReload=true; "marked"`)
	b.reload()
}

func TestBrowserFunctional_ScheduleCalendarAggregateEmptyIntervals(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, mode := range []string{"day", "hour", "partial", "exception"} {
		t.Run(mode, func(t *testing.T) {
			project := models.Project{ID: models.AllProjectsID, Name: "All Projects"}
			friday := getStartOfWeek(0).AddDate(0, 0, 5)
			duration := 24 * time.Hour
			if mode == "hour" {
				duration = time.Hour
			}
			interval := models.ScheduleSkip{StartAt: friday.Unix(), EndAt: friday.Add(duration).Unix()}
			state := models.ScheduleCalendarState{ProjectSkips: map[string][]models.ScheduleSkip{"first": {interval}, "second": {interval}}}
			expected := []models.ScheduleSkip{interval}
			if mode == "hour" {
				// Hour labels select the same time window across all seven dates.
				expected = nil
				for i := 0; i < 7; i++ {
					start := getStartOfWeek(0).AddDate(0, 0, i)
					expected = append(expected, models.ScheduleSkip{StartAt: start.Unix(), EndAt: start.Add(time.Hour).Unix()})
				}
				state.ProjectSkips["first"] = expected
				state.ProjectSkips["second"] = expected
			}
			var tasks []persistence.TaskWithSchedule
			if mode == "partial" || mode == "exception" {
				if mode == "partial" {
					state.ProjectSkips["second"] = []models.ScheduleSkip{}
				}
				at := friday.Add(30 * time.Minute)
				for _, id := range []string{"first", "second"} {
					tasks = append(tasks, persistence.TaskWithSchedule{Task: models.Task{ID: id, ProjectID: id, Title: id}, Schedule: &models.Schedule{ID: id, RunAt: at, NextRun: &at, RepeatType: models.RepeatOnce, Enabled: true}})
				}
				skip := interval
				skip.ProjectWide = true
				skip.ScheduleID = "first"
				state.Skips = append(state.Skips, skip)
				if mode == "exception" {
					skip.ScheduleID = "second"
					state.Skips = append(state.Skips, skip)
					state.Skips = append(state.Skips, models.ScheduleSkip{ScheduleID: "second", StartAt: at.Unix(), EndAt: at.Unix() + 1, Restored: true})
				}
			}
			requests := make(chan models.ScheduleCalendarAction, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/schedule/calendar-action" {
					var action models.ScheduleCalendarAction
					if err := json.NewDecoder(r.Body).Decode(&action); err != nil {
						t.Error(err)
						return
					}
					requests <- action
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"undo":{"action":"skip","skips":[]}}`))
					return
				}
				if r.URL.Path != "/schedule" {
					http.NotFound(w, r)
					return
				}
				var out bytes.Buffer
				if err := Schedule([]models.Project{project}, &project, tasks, 0, nil, nil, state).Render(r.Context(), &out); err != nil {
					t.Error(err)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write(out.Bytes())
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/schedule?project_id="+project.ID, "calendar-aggregate-"+mode, func(b *composerFocusCDP) {
				// Reload so selection cannot depend on an in-memory Undo action.
				reloadScheduleCalendar(b)
				b.waitFor("calendar loaded", `String(!window.calendarBeforeReload && document.readyState==='complete' && !!document.querySelector('#schedule-calendar-controls') && typeof updateScheduleSelection==='function')`, "true")
				daySelector := fmt.Sprintf(`[data-calendar-day="%s"]`, friday.Format("2006-01-02"))
				expectedMarker := "true"
				if mode == "hour" || mode == "partial" {
					expectedMarker = "false"
				}
				b.waitFor("day coverage", fmt.Sprintf(`document.querySelector('%s').dataset.skipped`, daySelector), expectedMarker)
				selector := daySelector
				if mode == "hour" {
					selector = `[data-calendar-hour="0"]`
				}
				b.evaluate(fmt.Sprintf(`document.querySelector('%s').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true})); "selected"`, selector))
				b.waitFor("Unskip available", `String(document.querySelector('#schedule-selection-toolbar [data-calendar-action="restore"]').hidden)`, "false")
				skipHidden := "true"
				if mode == "partial" || mode == "exception" {
					skipHidden = "false"
				}
				b.waitFor("Skip eligibility", `String(document.querySelector('#schedule-selection-toolbar [data-calendar-action="skip"]').hidden)`, skipHidden)
				if mode == "partial" || mode == "exception" {
					b.waitFor("other project card remains active", `document.querySelector('[data-schedule-id="second"]').dataset.calendarMuted`, "false")
					b.waitFor("excluded project card muted", `document.querySelector('[data-schedule-id="first"]').dataset.calendarMuted`, "true")
				}
				b.evaluate(`document.querySelector('#schedule-selection-toolbar [data-calendar-action="restore"]').click(); "submitted"`)
				select {
				case action := <-requests:
					if action.Action != "restore" || !reflect.DeepEqual(action.Skips, expected) {
						t.Fatalf("restore must submit original interval with empty schedule ID: %+v", action)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("restore was not submitted")
				}
			})
		})
	}
}

// Regression for #2113: a modified press on empty grid space must refresh the toolbar when it clears the selection.
func TestBrowserFunctional_ScheduleCalendarModifiedEmptyPressClearsToolbar(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "calendar-empty-press", Name: "Calendar"}
	week := 8
	for start := getStartOfWeek(week); start.AddDate(0, 0, 7).Sub(start) != 7*24*time.Hour; start = getStartOfWeek(week) {
		week++
	}
	monday := getStartOfWeek(week)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/schedule" {
			http.NotFound(w, r)
			return
		}
		var out bytes.Buffer
		if err := Schedule([]models.Project{project}, &project, nil, week, nil, nil, models.ScheduleCalendarState{}).Render(r.Context(), &out); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(out.Bytes())
	}))
	defer server.Close()

	for _, modifier := range []string{"ctrlKey", "metaKey"} {
		for _, target := range []string{"day", "hour"} {
			for _, move := range []float64{0, 2} {
				name := fmt.Sprintf("%s-%s-move%g", modifier, target, move)
				t.Run(name, func(t *testing.T) {
					runComposerFocusCDP(t, chrome, server.URL+"/schedule?project_id="+project.ID, "calendar-empty-press-"+name, func(b *composerFocusCDP) {
						reloadScheduleCalendar(b)
						b.waitFor("calendar loaded", `String(!window.calendarBeforeReload && document.readyState==='complete' && !!document.querySelector('#schedule-calendar-controls') && typeof updateScheduleSelection==='function')`, "true")
						selector := fmt.Sprintf(`[data-calendar-day="%s"]`, monday.Format("2006-01-02"))
						if target == "hour" {
							selector = `[data-calendar-hour="0"]`
						}
						b.evaluate(fmt.Sprintf(`document.querySelector('%s').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true})); "selected"`, selector))
						b.waitFor("selection visible", `document.querySelector('#schedule-selection-toolbar').getAttribute('aria-hidden')`, "false")
						// Modified press on an empty drop zone, optionally moving less than the 4px drag threshold, then release.
						b.evaluate(fmt.Sprintf(`(function() {
							var zone = Array.from(document.querySelectorAll('#schedule-content .drop-zone')).find(function(z) { return !z.querySelector('[data-schedule-card]'); });
							var rect = zone.getBoundingClientRect();
							var x = rect.left + rect.width / 2, y = rect.top + rect.height / 2;
							zone.dispatchEvent(new PointerEvent('pointerdown', {bubbles:true, cancelable:true, button:0, pointerId:1, clientX:x, clientY:y, %s:true}));
							if (%v) window.dispatchEvent(new PointerEvent('pointermove', {bubbles:true, cancelable:true, pointerId:1, clientX:x+%v, clientY:y}));
							window.dispatchEvent(new PointerEvent('pointerup', {bubbles:true, cancelable:true, pointerId:1, clientX:x, clientY:y}));
							return 'released';
						})()`, modifier, move != 0, move))
						b.waitFor("day unpressed after modified empty press", fmt.Sprintf(`document.querySelector('%s').getAttribute('aria-pressed')`, selector), "false")
						b.waitFor("toolbar hidden after modified empty press cleared selection", `document.querySelector('#schedule-selection-toolbar').getAttribute('aria-hidden')`, "true")
						b.waitFor("toolbar inert after modified empty press", `String(document.querySelector('#schedule-selection-toolbar').inert)`, "true")
						b.waitFor("zero selected", `document.querySelector('[data-selection-count]').textContent`, "0 selected")
						b.waitFor("skip disabled", `String(document.querySelector('#schedule-selection-toolbar [data-calendar-action="skip"]').disabled)`, "true")
						if name != "ctrlKey-day-move0" {
							return
						}
						// Simulate a stale Skip button. apply calls fetch before its first await yields.
						if got := b.evaluate(`(function() {
							const button = document.querySelector('#schedule-selection-toolbar [data-calendar-action="skip"]');
							button.hidden = button.disabled = false;
							const originalFetch = window.fetch;
							let request = '';
							window.fetch = (url, options) => {
								if (url.includes('/schedule/calendar-action')) request = options.body;
								return originalFetch(url, options);
							};
							try { button.click(); } finally { window.fetch = originalFetch; }
							return request;
						})()`); got != "" {
							t.Fatalf("empty calendar action submitted after selection cleared: %s", got)
						}
					})
				})
			}
		}
	}
}
