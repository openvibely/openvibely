package pages

import (
	"net/http"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
)

func TestBrowserComponent_ScheduleContentTimelineFillsAvailableHeightInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)

	page := templ.Join(templ.Raw(`<div class="drawer lg:drawer-open h-full"><div class="drawer-content flex flex-col h-full overflow-hidden"><main id="main-content" class="p-6 flex-1 overflow-y-auto overflow-x-hidden">`),
		ScheduleContent(&models.Project{ID: "project-1", Name: "Project 1"}, nil, 0, nil, nil), templ.Raw(`</main></div></div>`))
	server := fragmentFixture(t, page, http.NotFoundHandler())
	defer server.Close()
	const checkLayout = `(async()=>{
 await new Promise(resolve=>requestAnimationFrame(resolve));
  function fail(message) { throw new Error(message); }
  function assertDesktopLayout() {
    var main = document.getElementById('main-content');
    var timeline = document.getElementById('schedule-timeline-container');
    var wrapper = timeline && timeline.querySelector(':scope > div');
    var gridBody = wrapper && wrapper.querySelector(':scope > .relative');
    var rows = gridBody ? Array.from(gridBody.querySelectorAll(':scope > .schedule-grid-row')) : [];
    if (!main || !timeline || !wrapper || !gridBody || rows.length !== 24) fail('desktop: missing schedule height-chain elements');
    var timelineRect = timeline.getBoundingClientRect();
    var wrapperRect = wrapper.getBoundingClientRect();
    var bodyRect = gridBody.getBoundingClientRect();
    if (timeline.clientHeight < 500) fail('desktop: timeline is unexpectedly short at ' + timeline.clientHeight + 'px');
    if (main.scrollHeight > main.clientHeight + 2) fail('desktop: page-level vertical overflow escaped main content');
    if (main.scrollWidth > main.clientWidth + 2) fail('desktop: page-level horizontal overflow escaped main content');
    if (timeline.scrollHeight > timeline.clientHeight + 2) fail('desktop: timeline gained avoidable vertical overflow (scroll=' + timeline.scrollHeight + ', client=' + timeline.clientHeight + ', wrapper=' + wrapperRect.height + ', body=' + bodyRect.height + ', timelineRect=' + timelineRect.height + ')');
    if (Math.abs((timelineRect.bottom - 1) - bodyRect.bottom) > 2) fail('desktop: grid body leaves a bottom gap of ' + ((timelineRect.bottom - 1) - bodyRect.bottom) + 'px');
    if (Math.abs(wrapperRect.bottom - bodyRect.bottom) > 1) fail('desktop: grid body does not fill its width wrapper');
    if (Math.abs(timelineRect.left - 24) > 1) fail('desktop: main-content padding was not preserved');
    var heights = rows.map(function(row) { return row.getBoundingClientRect().height; });
    if (heights[0] <= 32) fail('desktop: hour rows did not grow beyond their 32px minimum');
    if (heights.some(function(height) { return Math.abs(height - heights[0]) > 1; })) fail('desktop: hour rows have inconsistent heights: ' + heights.map(function(height) { return height.toFixed(2); }).join(','));
  }
  function assertMobileLayout() {
    var main = document.getElementById('main-content');
    var timeline = document.getElementById('schedule-timeline-container');
    if (!main || !timeline) fail('mobile: missing shell elements');
    if (main.scrollHeight > main.clientHeight + 2) fail('mobile: page-level vertical overflow escaped main content');
    if (main.scrollWidth > main.clientWidth + 2) fail('mobile: page-level horizontal overflow escaped main content');
    if (timeline.scrollHeight <= timeline.clientHeight + 2) fail('mobile: vertical scrolling moved out of the timeline');
    if (timeline.scrollWidth < 800) fail('mobile: schedule width wrapper no longer preserves horizontal scrolling');
  }
  if (innerWidth<=600) assertMobileLayout(); else assertDesktopLayout();
  const timeline=document.getElementById('schedule-timeline-container');
  timeline.scrollTop=timeline.scrollHeight;
  const last=timeline.querySelectorAll('.schedule-grid-row')[23].getBoundingClientRect();
  const bounds=timeline.getBoundingClientRect();
  if(last.top<bounds.top || last.bottom>bounds.bottom+2)fail('last hour is unreachable');
  return 'pass';
 })()`

	cases := []struct {
		name   string
		width  int
		height int
	}{
		{name: "desktop", width: 1440, height: 1400},
		{name: "mobile", width: 390, height: 520},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runFragmentCDP(t, chrome, server.URL, "schedule-layout-"+tc.name, func(b *composerFocusCDP) {
				b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": tc.width, "height": tc.height, "deviceScaleFactor": 1, "mobile": false}, nil)
				if got := b.evaluateAwait(checkLayout); got != "pass" {
					t.Fatal(got)
				}
			})
		})
	}
}
