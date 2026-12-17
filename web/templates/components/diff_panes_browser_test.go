package components

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/openvibely/openvibely/internal/models"
	"testing"
	"time"
)

// Mount the real diff components and fetch real chunk markup for both owners.
// Exercise controls through their DOM handlers, including a hidden first pane.
func TestBrowserFunctional_DiffPaneIsolation(t *testing.T) {
	runDiffPanesBrowser(t, false)
}

func TestBrowserFunctional_DiffReviewProjectOwnership(t *testing.T) {
	runDiffPanesBrowser(t, true)
}

func runDiffPanesBrowser(t *testing.T, review bool) {
	chrome := testChromePath(t)
	var diff strings.Builder
	for i := 0; i < 3; i++ {
		fmt.Fprintf(&diff, "diff --git a/file%d.go b/file%d.go\n--- a/file%d.go\n+++ b/file%d.go\n@@ -1,80 +1,80 @@\n", i, i, i, i)
		for j := 0; j < 80; j++ {
			fmt.Fprintf(&diff, "-old %d\n+new %d\n", j, j)
		}
	}
	files := ParseDiffOutput(diff.String())
	var markup bytes.Buffer
	for _, id := range []string{"left", "right"} {
		fmt.Fprintf(&markup, `<section id="task-detail-content--%s" data-task-pane data-task-workspace-root data-task-id="%s" data-project-id="project-%s"><div id="tab-changes--%s" class="scroller">`, id, id, id, id)
		if err := DiffViewer(diff.String(), id, nil, "inline").Render(context.Background(), &markup); err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(&markup, `</div></section>`)
	}
	runner := diffPanesBrowserScript
	if review {
		runner = diffReviewOwnershipBrowserScript
	}
	var mu sync.Mutex
	comments := map[string][]models.ReviewComment{}
	requests := map[string]int{}
	results := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/result":
			select {
			case results <- r.URL.Query().Get("result"):
			default:
			}
			w.WriteHeader(204)
		case strings.HasSuffix(r.URL.Path, "/reviews") || strings.HasPrefix(r.URL.Path, "/reviews/"):
			id := strings.Split(r.URL.Path, "/")[2]
			id = strings.TrimSuffix(id, "-comment")
			if (id != "left" && id != "right") || r.URL.Query().Get("project_id") != "project-"+id {
				t.Errorf("review request used wrong owner: %s %s", r.Method, r.URL)
				http.Error(w, "wrong owner", http.StatusForbidden)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			requests[id+":"+r.Method]++
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				return
			}
			switch r.Method {
			case http.MethodPost:
				line, _ := strconv.Atoi(r.Form.Get("line_number"))
				comments[id] = []models.ReviewComment{{ID: id + "-comment", TaskID: id, FilePath: r.Form.Get("file_path"), LineNumber: line, LineType: r.Form.Get("line_type"), CommentText: r.Form.Get("comment_text")}}
			case http.MethodPatch:
				if len(comments[id]) != 1 {
					http.Error(w, "missing comment", 404)
					return
				}
				comments[id][0].CommentText = r.Form.Get("comment_text")
			case http.MethodDelete:
				delete(comments, id)
			}
			if err := ReviewCommentList(comments[id], id, "project-"+id).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
		case r.URL.Path == "/fragment":
			if err := DiffViewer(diff.String(), "right", nil, "inline").Render(r.Context(), w); err != nil {
				t.Error(err)
			}
		case r.URL.Path == "/htmx.js":
			w.Header().Set("Content-Type", "text/javascript")
			w.Write(htmx2011)
		case strings.HasSuffix(r.URL.Path, "/changes/file"):
			id := strings.Split(r.URL.Path, "/")[2]
			if r.URL.Query().Get("project_id") != "project-"+id {
				http.Error(w, "wrong owner", 400)
				return
			}
			index, _ := strconv.Atoi(r.URL.Query().Get("file_index"))
			chunk, _ := strconv.Atoi(r.URL.Query().Get("chunk"))
			if index < 0 || index >= len(files) {
				http.NotFound(w, r)
				return
			}
			// Switching layouts or closing a pane aborts its outstanding chunk fetches.
			if err := DiffChunk([]DiffFile{files[index]}, index, r.URL.Query().Get("view"), id, nil, chunk, DiffCodeRevision(files[index])).Render(r.Context(), w); err != nil && r.Context().Err() == nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
				t.Error(err)
			}
		default:
			fmt.Fprint(w, `<!doctype html><html><head><script>window.errors=[];window.addEventListener("error",e=>window.errors.push(e.message));</script><script src="/htmx.js"></script><style>section{width:48%;min-width:0}.scroller{height:500px;overflow:auto}#main-content{display:flex;gap:12px}.hidden,[hidden]{display:none!important}svg{width:16px;height:16px}td{height:20px}.diff-file-body{overflow:hidden}</style></head><body><main id="main-content">`+markup.String()+`</main>`+runner+`</body></html>`)
		}
	}))
	defer server.Close()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-background-networking", "--disable-background-timer-throttling", "--no-first-run", "--no-default-browser-check", server.URL+"/?project_id=project-left")
	configureTestBrowserProcess(cmd)
	if err := startTestBrowserProcess(t, cmd); err != nil {
		t.Fatal(err)
	}
	defer stopTestBrowserProcess(cmd)
	select {
	case result := <-results:
		if result != "pass" {
			t.Fatal(result)
		}
		if review {
			mu.Lock()
			defer mu.Unlock()
			for _, id := range []string{"left", "right"} {
				for _, method := range []string{"POST", "PATCH", "DELETE"} {
					if requests[id+":"+method] != 1 {
						t.Errorf("%s %s: got %d requests", id, method, requests[id+":"+method])
					}
				}
				if requests[id+":GET"] < 3 {
					t.Errorf("missing comment refreshes for %s", id)
				}
				if len(comments[id]) != 0 {
					t.Errorf("comment was not deleted for %s", id)
				}
			}
		}
	case <-time.After(40 * time.Second):
		t.Fatal("diff pane test timed out")
	}
}

const diffPanesBrowserScript = `<script>
window.addEventListener('load',async()=>{
 const wait=async(fn)=>{for(let i=0;i<400;i++){if(fn())return;await new Promise(r=>setTimeout(r,20));}throw Error('timeout: '+fn);};
 const assert=(ok,message)=>{if(!ok)throw Error(message);};
 let [left,right]=document.querySelectorAll('[data-diff-viewer]');
 const el=(v,id)=>window.diffElement(v,id);
 let result='pass';
 try {
  await wait(()=>el(left,'diff-file-0')?.querySelector('tr')&&el(right,'diff-file-0')?.querySelector('tr'));
  const ids=Array.from(document.querySelectorAll('[id]'),n=>n.id);assert(new Set(ids).size===ids.length,'duplicate mounted IDs');
  const leftBody=el(left,'diff-body-0');let rightBody=el(right,'diff-body-0');
  el(right,'diff-file-0').querySelector('[data-diff-toggle]').click();
  assert(rightBody.style.maxHeight==='0px'&&leftBody.style.maxHeight!=='0px','collapse crossed panes');
  assert(diffFileStateBucket(left)[0]!==false&&diffFileStateBucket(right)[0]===false,'collapse state crossed panes');
  el(right,'diff-file-0').querySelector('[data-diff-toggle]').click();
  const ls=left.closest('.scroller'),rs=right.closest('.scroller');
  ls.scrollTop=170;rs.scrollTop=350;const leftScroll=ls.scrollTop;
  el(right,'diff-btn-split').click();
  await wait(()=>el(right,'diff-file-split-0')?.querySelector('tr'));
  assert(!el(left,'diff-content-inline').classList.contains('hidden'),'layout changed other pane');
  assert(ls.scrollTop===leftScroll,'layout scrolled other pane');
  assert(left._diffPerformance&&right._diffPerformance,'missing independent controllers');
  // A real HTMX replacement must initialize its own controls and keep the neighbor alive.
  const leftController=left._diffPerformance;
  await htmx.ajax('GET','/fragment',{target:rs,swap:'innerHTML'});
  right=rs.querySelector('[data-diff-viewer]');
  await wait(()=>el(right,'diff-file-0')?.querySelector('tr'));
  rightBody=el(right,'diff-body-0');
  assert(left._diffPerformance===leftController&&el(left,'diff-body-0')===leftBody,'refresh replaced neighboring runtime');
  left.closest('section').hidden=true;
  el(right,'diff-btn-inline').click();
  el(right,'diff-file-0').querySelector('[data-diff-toggle]').click();
  assert(rightBody.style.maxHeight==='0px'&&leftBody.style.maxHeight!=='0px','hidden tab caught click');
  const survivor=right._diffPerformance;
  await htmx.swap(left.closest('section'),'',{swapStyle:'innerHTML'});
  assert(right._diffPerformance===survivor,'closing neighbor replaced surviving controller');
  toggleAllDiffFiles(true,right);
  // Load the intervening file before scrolling to the last one. Expanding its
  // placeholder preserves the current reading anchor and can move the last
  // file out of view, where virtualization correctly removes its rows.
  el(right,'diff-file-1').scrollIntoView();
  await wait(()=>el(right,'diff-file-1')?.querySelector('tr'));
  el(right,'diff-file-2').scrollIntoView();
  window._refreshDiffPerformance(right);
  await wait(()=>el(right,'diff-file-2')?.querySelector('tr'));
  assert(el(right,'diff-body-2'),'surviving pane stopped loading');
  const finalIDs=Array.from(document.querySelectorAll('[id]'),n=>n.id);assert(new Set(finalIDs).size===finalIDs.length,'lazy response introduced duplicate IDs');
 } catch(error) {result=String(error)+' errors='+JSON.stringify(window.errors)+' statuses='+Array.from(document.querySelectorAll('[data-diff-load-status]')).map(e=>e.textContent);}
 await fetch('/result?result='+encodeURIComponent(result));
});
</script>`

// The address-bar project deliberately differs from the task being reviewed.
// Use actual click handlers and rendered forms, never call scopedReviewURL directly.
const diffReviewOwnershipBrowserScript = `<script>
window.addEventListener('load',async()=>{
 const wait=async(fn)=>{for(let i=0;i<400;i++){if(fn())return;await new Promise(r=>setTimeout(r,20));}throw Error('timeout: '+fn);};
 const assert=(ok,message)=>{if(!ok)throw Error(message);};
 const [left,right]=document.querySelectorAll('[data-diff-viewer]');
 const commentText=v=>v.querySelector('.review-comment-text')?.textContent;
 const refreshed=v=>Object.values(v._diffReviewComments||{}).flat();
 let result='pass';
 try {
  await wait(()=>left.querySelector('.diff-add-comment-btn')&&right.querySelector('.diff-add-comment-btn'));
  for(const [viewer,other] of [[right,left],[left,right]]) {
   history.replaceState(null,'','/?project_id='+other.closest('[data-project-id]').dataset.projectId);
   other.closest('section').hidden=true;
   viewer.closest('section').hidden=false;
   // Cover both diff layouts and a hidden neighboring task.
   if(viewer===right) {
    window.diffElement(viewer,'diff-btn-split').click();
   }
   const panel=viewer.querySelector('[data-diff-id^=diff-content-]:not(.hidden)');
   assert(panel===window.diffElement(viewer,viewer===right?'diff-content-split':'diff-content-inline'),'wrong review layout');
   // Revealing a pane restores virtualized chunks asynchronously. Use the
   // first visible file, not whichever offscreen chunk is still mounted.
   const firstFile=window.diffElement(viewer,viewer===right?'diff-file-split-0':'diff-file-0');
   await wait(()=>firstFile.querySelector('.diff-add-comment-btn'));
   firstFile.querySelector('.diff-add-comment-btn').click();
   let form=viewer.querySelector('.review-comment-form');
   assert(form,'add form missing');
   form.querySelector('textarea').value='new '+viewer.dataset.taskId;
   form.querySelector('.review-submit-btn').click();
   await wait(()=>refreshed(viewer).some(c=>c.commentText==='new '+viewer.dataset.taskId));
   assert(!other.querySelector('.review-inline-comment'),'add changed neighboring task');
   panel.querySelector('.review-inline-comment-box').click();
   form=viewer.querySelector('.review-comment-form');
   assert(form,'edit form missing');
   form.querySelector('textarea').value='edited '+viewer.dataset.taskId;
   form.querySelector('.review-submit-btn').click();
   await wait(()=>refreshed(viewer).some(c=>c.commentText==='edited '+viewer.dataset.taskId));
   assert(commentText(viewer)==='edited '+viewer.dataset.taskId,'edit not displayed');
   panel.querySelector('.review-delete-btn').click();
   await wait(()=>refreshed(viewer).length===0&&!viewer.querySelector('.review-inline-comment'));
   assert(!other.querySelector('.review-inline-comment, .review-comment-form'),'delete changed neighboring task');
  }
 } catch(error) { result=String(error)+' errors='+JSON.stringify(window.errors); }
 await fetch('/result?result='+encodeURIComponent(result));
});
</script>`
