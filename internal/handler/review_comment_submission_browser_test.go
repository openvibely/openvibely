package handler

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

// Exercise the real Changes editor, persistence, live feed and review submission.
func TestBrowserFunctional_LiveWebSocketBrowserReviewCommentSubmission(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	for _, layout := range []string{"inline", "split"} {
		t.Run(layout, func(t *testing.T) {
			h, app, repo, executions, _, id := setupReviewHandler(t)
			ctx := testOrgContext(t)
			task, err := h.taskRepo.GetByID(ctx, id)
			require.NoError(t, err)
			task.Category, task.Status = models.CategoryActive, models.StatusRunning
			require.NoError(t, h.taskRepo.Update(ctx, task))
			ex := &models.Execution{TaskID: id, AgentConfigID: *task.AgentID, Status: models.ExecRunning}
			require.NoError(t, executions.Create(ctx, ex))
			require.NoError(t, executions.UpdateDiffOutput(ctx, ex.ID, "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1 +1,2 @@\n-old\n+new\n+more\n"))
			path := "/tasks/" + id
			app.GET("/review-test-state", func(c echo.Context) error {
				comments, err := repo.ListByTask(c.Request().Context(), id)
				if err != nil {
					return err
				}
				counts := map[string]int{}
				for _, comment := range comments {
					counts[comment.CommentText]++
				}
				return c.JSON(http.StatusOK, counts)
			})
			var posts atomic.Int32
			gated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == path+"/reviews" {
					posts.Add(1)
					if r.Header.Get("X-OV-Tab-Org") != models.DefaultOrgID {
						t.Error("missing organization on review submission")
					}
					switch r.Header.Get("X-Test-Save-Failure") {
					case "500":
						http.Error(w, "save failed", 500)
						return
					case "403":
						w.Header().Set("X-OpenVibely-Permission-Denied", "true")
						http.Error(w, "permission denied", 403)
						return
					}
				}
				app.ServeHTTP(w, r)
			})
			runner := strings.ReplaceAll(reviewCommentSubmissionRunner, "LAYOUT", layout)
			runLiveProjectBrowser(t, chrome, gated, path, task.ProjectID, runner)
			// Seven successful creates, two server rejections, and one rejected network attempt.
			require.EqualValues(t, 9, posts.Load())
			pending, err := h.threadInputRepo.ListPendingForTask(ctx, id)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			for _, text := range []string{"RepeatedEnter", "DoubleClick", "EnterClick", "Retry500", "Retry403"} {
				require.Equal(t, 1, strings.Count(pending[0].Content, text), text)
			}
			require.Equal(t, 2, strings.Count(pending[0].Content, "Retrynetwork"), "a fresh editor may intentionally save identical text")
			comments, err := repo.ListByTask(ctx, id)
			require.NoError(t, err)
			require.Empty(t, comments)
		})
	}
}

const reviewCommentSubmissionRunner = `<script>window.addEventListener('load',async()=>{
 const pause=ms=>new Promise(r=>setTimeout(r,ms));
 const wait=async f=>{for(let i=0;i<150;i++){if(f())return;await pause(20)}throw Error('timeout '+f)};
 const assert=(ok,message)=>{if(!ok)throw Error(message)};
 const find=s=>document.querySelector(s);
 const viewer=()=>find('#diff-viewer');
 const rows=text=>Array.from(viewer().querySelectorAll('tr.review-inline-comment[data-review-layout="LAYOUT"] .review-comment-text')).filter(e=>e.textContent===text);
 const rawFetch=window.fetch.bind(window);
 const reviewURL=location.pathname+'/reviews?project_id='+encodeURIComponent(new URLSearchParams(location.search).get('project_id'));
 let attempts=0, release, responseReady=false, failure='';
 // Hold delivery to the save callback; the real POST and live feed run normally.
 window.fetch=async(input,options)=>{
  if(String(input)===reviewURL&&options?.method==='POST'){
   attempts++;
   const gate=new Promise(resolve=>{release=resolve});
   const kind=failure;
   const response=kind==='network'?null:await rawFetch(input,{...options,headers:{...options.headers,'X-Test-Save-Failure':kind}});
   responseReady=true;
   await gate;
   if(kind==='network')throw new TypeError('network unavailable');
   return response;
  }
  return rawFetch(input,options);
 };
 const key=(textarea,options={})=>textarea.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true,...options}));
 const open=text=>{
  const layoutSelector='LAYOUT'==='split'?'[data-review-layout="split"]':':not([data-review-layout="split"])';
  const add=viewer().querySelector('tr.diff-review-line'+layoutSelector+'[data-line-num="1"][data-line-type="new"] .diff-add-comment-btn');
  assert(add,'missing add button');add.click();
  const form=viewer().querySelector('.review-comment-form');
  const textarea=form.querySelector('textarea'), button=form.querySelector('.review-submit-btn');
  textarea.value=text;
  return {form,textarea,button};
 };
 const save=async(text,gesture)=>{
  const {form,textarea,button}=open(text), before=attempts;
  responseReady=false;
  key(textarea,{shiftKey:true});key(textarea,{isComposing:true});key(textarea,{repeat:true});
  assert(attempts===before,'Shift+Enter, composition or held Enter submitted');
  if(gesture==='double') {button.click();button.click()}
  else {key(textarea);assert(button.disabled,'Comment not synchronously disabled');key(textarea,{repeat:true});key(textarea);if(gesture==='mixed')button.click()}
  assert(button.disabled,'Comment enabled during save');
  assert(attempts===before+1,'multiple POSTs for '+gesture);
  await wait(()=>responseReady);
  await wait(()=>rows(text).length===1);
  assert(form.isConnected&&button.disabled,'live update removed pending editor');
  release();
  await wait(()=>!form.isConnected);
  assert(rows(text).length===1,'response duplicated live comment');
 };
 let result='pass';
 try {
  await wait(()=>window._sidebarSSE?.taskQueue&&find('[data-review-changes]'));
  find('[data-review-changes]').click();
  await wait(()=>viewer()?._diffControls);
  window.diffElement(viewer(),'diff-btn-LAYOUT').click();
  await wait(()=>window.diffElement(viewer(),'diff-content-LAYOUT')?.querySelector('.diff-add-comment-btn'));
  if(!sessionStorage.getItem('review-saved')){
   await save('RepeatedEnter','enter');
   await save('DoubleClick','double');
   await save('EnterClick','mixed');
   let permissionToasts=0;
   const showToast=window.showToast;
   window.showToast=(...args)=>{permissionToasts++;return showToast?.(...args)};
   for(const kind of ['500','403','network']){
    failure=kind;responseReady=false;
    const text='Retry'+kind, {form,textarea,button}=open(text), before=attempts;
    key(textarea);key(textarea,{repeat:true});button.click();
    assert(attempts===before+1&&button.disabled,'failure request not guarded');
    await wait(()=>responseReady);release();
    await wait(()=>!button.disabled);
    assert(form.isConnected&&textarea.value===text,'failed save lost draft');
    assert(rows(text).length===0,'failed save rendered comment');
    key(textarea,{repeat:true});
    assert(attempts===before+1,'held Enter retried after failure');
    failure='';responseReady=false;button.click();button.click();
    assert(attempts===before+2&&button.disabled,'deliberate retry not guarded');
    await wait(()=>responseReady);release();await wait(()=>!form.isConnected);
    await wait(()=>rows(text).length===1);
   }
   assert(permissionToasts===1,'permission rejection did not use notification handler');
   // A new editor has its own submission state, even for identical text.
   const {form,button}=open('Retrynetwork');responseReady=false;button.click();
   await wait(()=>responseReady);release();await wait(()=>!form.isConnected);
   assert(attempts===10,'unexpected create attempts '+attempts);
   sessionStorage.setItem('review-saved','true');location.reload();return;
  }
  const expected={RepeatedEnter:1,DoubleClick:1,EnterClick:1,Retry500:1,Retry403:1,Retrynetwork:2};
  const counts=await (await rawFetch('/review-test-state')).json();
  assert(JSON.stringify(Object.keys(counts).sort())===JSON.stringify(Object.keys(expected).sort()),'unexpected persisted comments');
  for(const [text,count] of Object.entries(expected)){
   assert(counts[text]===count,'persisted duplicate '+text);
   await wait(()=>rows(text).length===count);
  }
  const response=await rawFetch(location.pathname+'/reviews/submit'+location.search,{method:'POST',headers:{'HX-Request':'true'}});
  assert(response.ok,'review submission failed '+response.status);
 }catch(e){result=String(e)+' '+e.stack}
 await rawFetch('/browser-result',{method:'POST',body:result});
});</script>`
