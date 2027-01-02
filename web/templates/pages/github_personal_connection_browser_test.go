package pages

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/a-h/templ"
)

func TestBrowserComponent_PersonalGitHubIdentityLookup(t *testing.T) {
	view := defaultChannelsSettingsView("project-1")
	view.GitHubAuthMode = "pat"
	script := `<script>(async()=>{
 const result=document.getElementById('result');
 const assert=(ok,msg)=>{if(!ok)throw Error(msg)};
 try {
 openGitHubConfigModal({ID:'example',Name:'Work',Mode:'pat',Revision:3,Enabled:true});
 assert(document.querySelector('[name=github_named]').value==='1','expected named connection');
 document.getElementById('github_pat').value='entered-token';
 await lookupGitHubCommitIdentity();
 const name=document.getElementById('github_author_name'),email=document.getElementById('github_author_email');
 assert(name.value==='Alice GitHub'&&email.value==='alice@example.com','lookup did not prefill');
 name.value='Custom author';email.value='custom@example.com';
 await lookupGitHubCommitIdentity();
 assert(name.value==='Custom author'&&email.value==='custom@example.com','lookup overwrote editable identity');
 toggleGitHubAuthMode('app');
 assert(name.disabled&&email.disabled,'App mode must not submit personal identity');
 toggleGitHubAuthMode('pat');
 assert(!name.disabled&&!email.disabled,'PAT identity stayed disabled');
 const data=new FormData(document.getElementById('github_config_form'));
 assert(data.get('github_revision')==='3','missing concurrency revision');
 assert(data.get('github_author_name')==='Custom author','edited author not submitted');
 result.textContent='pass';
 }catch(e){result.textContent=String(e.stack)}
})();</script>`
	var requests atomic.Int32
	server := fragmentFixture(t, templ.Join(templ.Raw(`<div id="result">pending</div>`), channelSettingsFragment(t, view), templ.Raw(script)), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/channels/github/identity" {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				http.Error(w, "bad form", 400)
				return
			}
			if r.Method != http.MethodPost || r.FormValue("github_connection_id") != "example" || r.FormValue("github_revision") != "3" || r.FormValue("github_pat") != "entered-token" {
				http.Error(w, "incorrect identity request", 400)
				return
			}
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"author_name":"Alice GitHub","author_email":"alice@example.com"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	runFragmentCDP(t, chatNavigationChromePath(t), server.URL, "github-personal-identity", func(b *composerFocusCDP) {
		b.waitFor("GitHub identity lookup", `document.getElementById('result')?.textContent ?? ''`, "pass")
	})
	if requests.Load() != 2 {
		t.Errorf("expected two bound identity lookups, got %d", requests.Load())
	}
}
