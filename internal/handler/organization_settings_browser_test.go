package handler

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_OrganizationSettingsBrowser(t *testing.T) {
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
		if r.URL.Path == "/release-removal" {
			close(release)
			return
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/organization/members/") {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		if r.URL.Path != "/invite" {
			r.AddCookie(owner)
		} else {
			// The browser harness injects a principal even for public requests.
			r = r.WithContext(context.Background())
			r.Header.Del("Cookie")
		}
		e.ServeHTTP(w, r)
	}), "/organization", "", `<script>
(async()=>{
 const q=s=>document.querySelector(s), root=()=>q('#organization-container'), bob=()=>q('[aria-label="New role for bob"]');
 const wait=async(p,label)=>{for(let i=0;i<150;i++){
   if(p()&&!q('#main-content .htmx-settling'))return;
   await new Promise(r=>setTimeout(r,40));
 }throw Error(label+' '+root()?.innerText)};
 const save=()=>q('[form="organization-settings"]');
 const edit=(field,value)=>{field.value=value;field.dispatchEvent(new Event('input',{bubbles:true}))};
 const immediate=selector=>{
   q(selector).click();
   if(!q(selector).disabled || save().disabled)throw Error('incorrect pending controls for '+selector);
 };
 const checkDraft=()=>{if(save().disabled || q('#org-name').value!=='Draft' || bob()?.value!=='admin')throw Error('lost pending changes')};
 try {
 await wait(()=>document.readyState==='complete'&&bob(),'load');
 if(!q('#org-picker').hidden)throw Error('single organization picker');
 if(getComputedStyle(q('#organization-container h2')).fontSize!=='11px'||getComputedStyle(q('#organization-container .muted')).opacity!=='0.55'||bob().offsetHeight!==34)throw Error('organization style');
 for(const theme of ['light','dark']){
   document.documentElement.dataset.theme=theme;
   if(getComputedStyle(root()).maxWidth!=='760px'||q('.org-actions button').offsetWidth!==24)throw Error('settings sizing');
   root().style.width='320px';
   if(root().scrollWidth>root().clientWidth)throw Error('narrow layout overflow');
   root().style.width='';
 }
 if(!q('[aria-label="New role for alice"]').disabled)throw Error('last owner editable');
 const name=q('#org-name'), original=name.value;
 if(!save().disabled)throw Error('Save enabled initially');
 edit(name,'😀'.repeat(101));if(!save().disabled || name.checkValidity())throw Error('long name accepted');
 edit(name,'😀'.repeat(100));if(save().disabled || !name.checkValidity() || name.maxLength!==-1)throw Error('valid emoji name rejected');
 edit(name,original);
 edit(q('[aria-label="Invitation role"]'),'admin');
 if(!save().disabled)throw Error('invite enabled Save');
 edit(name,'Draft');
 if(save().disabled)throw Error('name edit ignored');
 edit(name,original);
 if(!save().disabled)throw Error('name revert ignored');
 edit(bob(),'admin');
 if(save().disabled)throw Error('role edit ignored');
 edit(bob(),'member');
 if(!save().disabled)throw Error('role revert ignored');
 edit(name,'Draft');edit(bob(),'admin');
 // Force a rejected invite without replacing the current form.
 const inviteRole=q('[aria-label="Invitation role"]');
 inviteRole.add(new Option('Invalid','invalid',false,true));
 immediate('form[action="/organization/invitations"] button');
 await wait(()=>!q('[data-create] button').disabled,'recover after rejected invite');checkDraft();
 edit(inviteRole,'member');
 immediate('form[action="/organization/invitations"] button');
 edit(name,'Updated draft');
 if(save().disabled)throw Error('invite blocked Save');
 edit(name,'Draft');
 await wait(()=>q('#organization-invite-link .code-copy-btn'),'invite');checkDraft();
 // A second session joins without refreshing the administrator's page.
 const token=new URL(q('#organization-invite-link code').textContent.trim()).searchParams.get('token');
 const revokePath=q('[data-revoke]').getAttribute('action');
 const join=await fetch('/invite',{method:'POST',credentials:'omit',redirect:'manual',body:new URLSearchParams({token,username:'newperson',password:'newperson-password-long'})});
 if(join.type!=='opaqueredirect')throw Error('join failed '+join.status);
 await wait(()=>q('[aria-label="New role for newperson"]')&&!q('[data-revoke]')&&!q('#organization-invite-link'),'live acceptance');
 if(!q('[data-invitation]').textContent.includes('Accepted'))throw Error('missing accepted status');
 checkDraft();
 const stale=await fetch(revokePath,{method:'POST',headers:{'HX-Request':'true'},body:new URLSearchParams({inline:'1'})});
 if(stale.headers.get('X-Invitation-Status')!=='accepted')throw Error('stale revoke misreported');
 immediate('form[action="/organization/invitations"] button');
 await wait(()=>q('#organization-invite-link .code-copy-btn'),'second invite');checkDraft();
 const remove='[aria-label="Remove maya from organization"]';
 immediate(remove);
 immediate('form[action$="/revoke"] button');
 // Wait for the independent request without waiting for the blocked removal.
 await wait(()=>root().innerText.includes('Revoked')&&!q('#organization-invite-link'),'revoke during removal');
 checkDraft();
 save().click();
 if(!name.disabled||!bob().disabled||!save().disabled||q('[data-create] button').disabled)throw Error('incorrect save lock');
 await wait(()=>!name.disabled&&bob().dataset.original==='admin'&&save().disabled,'save during removal');
 edit(name,'Next draft');edit(bob(),'member');
 await fetch('/release-removal');
 await wait(()=>!q(remove),'remove');
 if(!root().innerText.includes('Revoked')||name.value!=='Next draft'||bob().value!=='member'||save().disabled)throw Error('late removal replaced newer changes');
 const alice=q('[aria-label="New role for alice"]');
 edit(bob(),'owner');save().click();
 await wait(()=>!alice.disabled&&bob().dataset.original==='owner','second owner');
 edit(bob(),'admin');save().click();
 await wait(()=>alice.disabled&&bob().dataset.original==='admin','last owner');
 const other=await fetch('/organization',{method:'POST',body:new URLSearchParams({name:'Other'}),headers:{'HX-Request':'true'}});
 if(!other.ok)throw Error('concurrent edit');
 edit(q('#org-name'),'Keep this');edit(bob(),'member');save().click();
 await wait(()=>q('#organization-error')?.textContent.includes('Reload'),'conflict');
 if(q('#org-name').disabled||bob().disabled||save().disabled||!q('[aria-label="New role for alice"]').disabled)throw Error('incorrect controls restored after conflict');
 if(q('#org-name').value!=='Keep this'||bob().value!=='member')throw Error('lost draft after conflict');
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)});return}
 await fetch('/browser-result',{method:'POST',body:'pass'});
})();</script>`)
}
