package handler

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestOrganizationSettingsBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	tc, e := organizationTestApp(t, true)
	owner := orgCookie(t, orgRequest(e, http.MethodPost, "/login", url.Values{"username": {"alice"}, "password": {"alice-password-long"}}, nil))
	for _, username := range []string{"bob", "maya"} {
		token, err := tc.handler.organizationSvc.Invite(t.Context(), models.BootstrapUserID, "member")
		require.NoError(t, err)
		_, err = tc.handler.organizationSvc.Accept(t.Context(), token, username, "long-password-value", "")
		require.NoError(t, err)
	}
	release := make(chan struct{})
	runLiveProjectBrowser(t, chrome, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/release-refresh" {
			close(release)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/organization" && r.Header.Get("HX-Request") == "true" {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		r.AddCookie(owner)
		e.ServeHTTP(w, r)
	}), "/organization", "", `<script>
(async()=>{
 const q=s=>document.querySelector(s), root=()=>q('#organization-container'), bob=()=>q('[aria-label="New role for bob"]');
 const wait=async(p,label)=>{for(let i=0;i<150;i++){
   if(p()&&!q('#main-content .htmx-request,#main-content.htmx-settling'))return;
   await new Promise(r=>setTimeout(r,40));
 }throw Error(label+' '+root()?.innerText)};
 const checkDraft=()=>{if(q('#org-name').value!=='Draft' || bob()?.value!=='admin')throw Error('lost pending changes')};
 try {
 await wait(()=>document.readyState==='complete'&&bob(),'load');
 for(const theme of ['light','dark']){
   document.documentElement.dataset.theme=theme;
   if(getComputedStyle(root()).maxWidth!=='760px'||q('.org-actions button').offsetWidth!==24)throw Error('settings sizing');
   root().style.width='320px';
   if(root().scrollWidth>root().clientWidth)throw Error('narrow layout overflow');
   root().style.width='';
 }
 if(!q('[aria-label="New role for alice"]').disabled)throw Error('last owner editable');
 q('#org-name').value='Draft';bob().value='admin';bob().dispatchEvent(new Event('input',{bubbles:true}));
 q('form[action="/organization/invitations"] button').click();
 await wait(()=>q('#organization-invite-link .code-copy-btn'),'invite');checkDraft();
 q('form[action$="/revoke"] button').click();
 await wait(()=>root().innerText.includes('Revoked'),'revoke');checkDraft();
 q('[aria-label="Remove maya from organization"]').click();
 await wait(()=>!q('[aria-label="New role for maya"]'),'remove');checkDraft();
 const save=()=>q('[form="organization-settings"]');
 const locked=()=>q('#org-name').disabled && bob().disabled && save().disabled;
 const posted=new Promise(resolve=>q('#organization-settings').addEventListener('htmx:beforeSend',event=>{
   event.detail.xhr.addEventListener('loadend',resolve);
 },{once:true}));
 save().click();
 const duringPost=locked();
 await posted;
 await new Promise(resolve=>setTimeout(resolve,50));
 const duringRefresh=locked();
 await fetch('/release-refresh');
 if(!duringPost||!duringRefresh)throw Error('settings editable during save or refresh');
 await wait(()=>q('[name=original_name]')?.value==='Draft'&&bob()?.dataset.original==='admin','save');
 const other=await fetch('/organization',{method:'POST',body:new URLSearchParams({name:'Other'}),headers:{'HX-Request':'true'}});
 if(!other.ok)throw Error('concurrent edit');
 q('#org-name').value='Keep this';bob().value='member';q('[form="organization-settings"]').click();
 await wait(()=>q('#organization-error')?.textContent.includes('Reload'),'conflict');
 if(q('#org-name').disabled||bob().disabled||save().disabled||!q('[aria-label="New role for alice"]').disabled)throw Error('incorrect controls restored after conflict');
 if(q('#org-name').value!=='Keep this'||bob().value!=='member')throw Error('lost draft after conflict');
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)});return}
 await fetch('/browser-result',{method:'POST',body:'pass'});
})();</script>`)
}
