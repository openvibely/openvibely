package pages

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestMailboxVerificationWarning(t *testing.T) {
	const warning = "Sender verification delayed. Retrying automatically."
	a := service.NativeAccount{Connection: channel.Connection{Provider: "email", Enabled: true}, Running: true, Warning: warning}
	var buf bytes.Buffer
	render := func() string {
		buf.Reset()
		require.NoError(t, nativeCard(defaultChannelsSettingsView("p"), a).Render(t.Context(), &buf))
		return buf.String()
	}
	require.Regexp(t, `Connected</span></div>\s*<p role="status"[^>]*>Sender verification delayed. Retrying automatically.</p>`, render())
	a.Warning = ""
	require.NotContains(t, render(), warning)
}

func TestBrowserFunctional_NativeChannels(t *testing.T) {
	v := defaultChannelsSettingsView("p")
	v.NativeAvailable = true
	v.ManagedBots = true
	v.NativeAccounts = append(v.NativeAccounts, service.NativeAccount{Connection: channel.Connection{ID: "gh", Provider: "github", Enabled: true, DisplayName: "Work"}, GitHub: &service.GitHubChannel{ID: "gh", Name: "Work", Mode: "pat", Default: true, Enabled: true, Revision: 3}})
	for i, id := range []string{"one", "two"} {
		v.NativeAccounts = append(v.NativeAccounts, service.NativeAccount{Mailbox: &service.MailboxSettings{Provider: "custom", IMAPHost: "imap.example.org", IMAPPort: 999, SMTPHost: "smtp.example.org", SMTPPort: 587, PollSeconds: 27, SkipAttachments: i == 0, MarkExistingSeenOnStart: i == 0}, Status: []string{"Authentication failed", "Reconnecting"}[i], Connection: channel.Connection{ID: id, DisplayName: id + "@example.org", Provider: "email", Enabled: true}, Assignment: channel.Assignment{Active: true}})
	}
	var buf bytes.Buffer
	require.NoError(t, SettingsContent(v).Render(context.Background(), &buf))
	require.NotContains(t, buf.String(), "email_config_modal")
	require.Contains(t, buf.String(), ">Authentication failed</span>")
	require.Contains(t, buf.String(), ">Reconnecting</span>")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.FileServer(http.Dir("../../static/dist")).ServeHTTP(w, r)
			return
		}
		w.Write([]byte(`<!doctype html><meta name="viewport" content="width=device-width"><link rel="stylesheet" href="/app.css"><link rel="stylesheet" href="/app-utilities.css"><body>` + buf.String()))
	}))
	defer s.Close()
	runComposerFocusCDP(t, chatNavigationChromePath(t), s.URL, "channels", func(b *composerFocusCDP) {
		b.waitFor("render", `document.readyState`, "complete")
		require.Equal(t, "ok", b.evaluate(`(()=>{
			for (const id of ['add-email','add-slack','add-discord','add-telegram','github_config_modal']) {
				const dialog = document.getElementById(id), form = dialog.querySelector('form');
				const field = form.elements.installation || form.elements.address || form.elements.github_name;
				dialog.showModal();
				field.value = 'bot@example.org';
				const xhr = {status:429, responseText:'Rate limited. Try again in 5 minutes.'};
				new Function('event', form.getAttribute('hx-on::response-error')).call(form, {detail:{xhr}});
				const out = form.querySelector('output');
				if (!dialog.open || field.value !== 'bot@example.org' || out.textContent !== xhr.responseText || !out.classList.contains('text-warning')) return id;
				dialog.close();
			}
			return 'ok';
		})()`))
		require.Equal(t, service.ErrMailboxSettingsUnreadable.Error(), b.evaluate(`(()=>{
			const form = document.querySelector('#account-one form');
			const xhr = {status:422, responseText:`+strconv.Quote(service.ErrMailboxSettingsUnreadable.Error())+`};
			new Function('event', form.getAttribute('hx-on::response-error')).call(form, {detail:{xhr}});
			return form.querySelector('output').textContent;
		})()`))
		require.Equal(t, "ok", b.evaluate(`(()=>{
			const form = document.querySelector('#account-one form'), out = form.querySelector('output');
			const start = new Function('event', form.getAttribute('hx-on::before-request'));
			const failed = new Function('event', form.getAttribute('hx-on::response-error'));
			for(const [status, responseText, color] of [[429,'Rate limited. Try again in 5 minutes.','warning'],[503,'Service temporarily unavailable.','warning'],[422,'Authentication failed.','error']]) {
				start.call(form);
				if(out.textContent || !out.classList.contains('text-success'))return 'stale result';
				failed.call(form,{detail:{xhr:{status,responseText}}});
				if(out.textContent!==responseText || !out.classList.contains('text-'+color))return 'wrong result '+status;
			}
			return 'ok';
		})()`))
		// Exercise the browser's implicit submit without sending a request.
		b.evaluate(`(()=>{
			const dialog = document.getElementById('account-one'), form = dialog.querySelector('form');
			window.mailActions = [];
			window.confirm = () => { mailActions.push('confirm'); return false };
			form.addEventListener('submit', e => { e.preventDefault(); mailActions.push(e.submitter.value) }, true);
			dialog.showModal();
			form.elements.poll_seconds.value = 33;
			form.elements.poll_seconds.focus();
			return 'ready';
		})()`)
		for _, event := range []string{"keyDown", "keyUp"} {
			b.call("Input.dispatchKeyEvent", map[string]any{"type": event, "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "text": "\r"}, nil)
		}
		require.Equal(t, "save", b.evaluate(`mailActions.join(',')`))
		require.Equal(t, "save,disconnect,confirm", b.evaluate(`(()=>{
			const dialog = document.getElementById('account-one');
			dialog.querySelector('button[value=disconnect]').click();
			dialog.close();
			delete window.confirm;
			return mailActions.join(',');
		})()`))
		for _, width := range []int{375, 768, 1280} {
			// The dialog's close event resets the form asynchronously.
			b.waitFor("mailbox reset", `document.querySelector('#account-one form').elements.poll_seconds.value + ':' + document.querySelector('#account-one select').value`, "27:custom")
			b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 800, "deviceScaleFactor": 1, "mobile": width < 500}, nil)
			require.Equal(t, "ok", b.evaluate(`(()=>{
                if(document.getElementById('email_senders_modal')||document.querySelector('[onclick*=email_senders_modal]'))return 'global sender editor';
                const add=document.querySelector('#add-email form').elements;
                if(add.skip_attachments.checked||add.mark_existing_seen_on_start.checked)return 'unsafe intake defaults';
                if(add.poll_seconds.value!=='15'||!add.send_responses.checked)return 'add defaults';
                add.poll_seconds.value=4;if(add.poll_seconds.checkValidity())return 'minimum';add.poll_seconds.value=15;
                const d=document.getElementById('account-one'),f=d.querySelector('form'),e=f.elements;
                d.showModal();if(d.querySelector('.modal-box').getBoundingClientRect().width>innerWidth)return 'clipped';
                if(e.address||e.password.value||e.imap.value!=='imap.example.org'||e.imap_port.value!=='999'||e.smtp.value!=='smtp.example.org'||e.poll_seconds.value!=='27'||e.send_responses.checked)return 'edit settings';
                if(!e.skip_attachments.checked || !e.mark_existing_seen_on_start.checked)return 'saved intake settings';
                e.skip_attachments.click();e.mark_existing_seen_on_start.click();
                const edit=new FormData(f);
                if(!edit.has('intake_present')||edit.has('skip_attachments')||edit.has('mark_existing_seen_on_start'))return 'clear intake';
                e.preset.value='gmail';e.preset.dispatchEvent(new Event('change'));const values=new FormData(f);
                if(values.has('imap')||!values.has('responses_present')||values.has('send_responses'))return 'edit submission';
                d.close();return 'ok'})()`))
			require.Equal(t, "ok", b.evaluate(`(()=>{for(const id of ['one','two']){document.querySelector('[data-search-card][data-modal=account-'+id+']').click();const d=document.querySelector('dialog[open]');if(!d || d.querySelector('input[name=connection]').value!==id)return 'wrong account';if(d.querySelector('.modal-box').getBoundingClientRect().width>innerWidth)return 'clipped';d.close()}if(document.getElementById('add-github'))return 'duplicate modal';document.querySelector('[data-modal=account-gh]').click();const g=document.getElementById('github_config_modal'),f=g.querySelector('form').elements;if(!g.open||f.github_name.value!=='Work'||!f.github_default.checked||f.github_original_default.value!=='on')return 'edit';f.github_default.checked=false;if(new FormData(g.querySelector('form')).get('github_original_default')!=='on')return 'original default changed';f.github_pat.value='private';g.close();openGitHubChannelFromMenu();if(!g.open||f.github_name.value||f.github_default.checked||f.github_original_default.value!=='off'||f.github_pat.value||f.github_connection_id.value)return 'not reset';f.github_auth_mode.value='app';f.github_auth_mode.dispatchEvent(new Event('change'));if(!f.github_installation.getClientRects().length)return 'app unavailable';g.close();return 'ok'})()`))
		}
	})
}

func TestBrowserFunctional_GitHubProjectSelection(t *testing.T) {
	channels := []service.GitHubChannel{{Name: "One", ID: "1", Enabled: true}, {Name: "Two", ID: "2", Enabled: true, Default: true}, {Name: "Three", ID: "3", Enabled: true, Selected: true}}
	var html bytes.Buffer
	require.NoError(t, NewProjectDialog(nil, true, 2, channels...).Render(t.Context(), &html))
	require.NoError(t, EditProjectDialog(&models.Project{ID: "p", RepoURL: "https://github.com/acme/repo"}, nil, true, 2, models.ProjectRepoPathHealth{}, false, false, channels...).Render(t.Context(), &html))
	html.WriteString(`<form id="private-selection">`)
	require.NoError(t, projectGitHubSelector([]service.GitHubChannel{{ID: "opaque", Name: "@sarah's GitHub connection", Private: true, Selected: true}, channels[0]}, false, true).Render(t.Context(), &html))
	html.WriteString(`</form>`)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write(html.Bytes())
	}))
	defer s.Close()
	runComposerFocusCDP(t, chatNavigationChromePath(t), s.URL, "github-project", func(b *composerFocusCDP) {
		b.waitFor("render", `document.readyState`, "complete")
		require.Equal(t, "ok", b.evaluate(`(()=>{
 const [create,edit,shared]=document.querySelectorAll('select[name=github_connection_id]');
 const selected=shared.selectedOptions[0];
 if(!selected.disabled||selected.textContent.trim()!=="@sarah's GitHub connection")return 'private label';
 const before=new FormData(shared.form);
 if(before.get('github_original_id')!=='opaque'||before.has('github_connection_id'))return 'private value submitted';
 shared.value='1';const after=new FormData(shared.form);
 if(after.get('github_original_id')!=='opaque'||after.get('github_connection_id')!=='1')return 'replacement lost';
 if(create.disabled||create.required||create.value||create.closest('label').hidden||edit.disabled||edit.value!=='3')return 'wrong edit or local selection';
 const source=document.getElementById('new-project-repo-source');source.value='github';source.dispatchEvent(new Event('change'));
 if(create.disabled||create.value!=='2')return 'missing default';
 create.value='1';if(new FormData(create.form).get('github_connection_id')!=='1'||edit.value!=='3')return 'override lost';
 source.value='local';source.dispatchEvent(new Event('change'));if(create.required||create.value)return 'local inherited default';
 create.value='3';if(new FormData(create.form).get('github_connection_id')!=='3')return 'missing local token';
 const editSource=document.getElementById('edit-project-repo-source');editSource.value='local';editSource.dispatchEvent(new Event('change'));
 if(edit.disabled||edit.required||edit.value!=='3'||edit.closest('label').hidden)return 'hidden local selection';
 edit.value='';if(new FormData(edit.form).get('github_connection_id')!=='')return 'cannot clear';return 'ok';})()`))
	})
}

func TestBrowserFunctional_BotInstallations(t *testing.T) {
	v := defaultChannelsSettingsView("p")
	v.NativeAvailable = true
	v.ManagedBots = true
	for _, provider := range []string{"telegram", "discord", "slack"} {
		for _, suffix := range []string{"1", "2"} {
			id := provider + suffix
			v.NativeAccounts = append(v.NativeAccounts, service.NativeAccount{Connection: channel.Connection{ID: id, DisplayName: id, Provider: provider, Enabled: true}, Assignment: channel.Assignment{Active: true, Default: suffix == "1"}, Bot: &service.BotFields{Name: id, HasToken: true, Mode: "manual", ClientID: "123"}})
		}
	}
	limited := v.NativeAccounts[len(v.NativeAccounts)-1].Bot
	limited.Mode = "oauth"
	limited.ScopeWarning = "Reconnect Slack to verify users and conversations in Permissions."
	var buf bytes.Buffer
	require.NoError(t, SettingsContent(v).Render(t.Context(), &buf))
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.FileServer(http.Dir("../../static/dist")).ServeHTTP(w, r)
			return
		}
		w.Write([]byte(`<!doctype html><meta name="viewport" content="width=device-width"><link rel="stylesheet" href="/app.css"><link rel="stylesheet" href="/app-utilities.css"><body>` + buf.String()))
	}))
	defer s.Close()
	runComposerFocusCDP(t, chatNavigationChromePath(t), s.URL, "channels", func(b *composerFocusCDP) {
		b.waitFor("render", `document.readyState`, "complete")
		for _, width := range []int{375, 1280} {
			b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 800, "deviceScaleFactor": 1, "mobile": width < 500}, nil)
			require.Equal(t, "ok", b.evaluate(`(()=>{for(const p of ['slack','discord','telegram']){
 if(document.querySelector('[id^='+p+'_authorized],#'+p+'_users_modal,#'+p+'_config_modal'))return 'legacy '+p;
 for(const suffix of ['','1','2']){const id=suffix?'account-'+p+suffix:'add-'+p,d=document.getElementById(id);if(!d)return 'missing '+id;
 if(suffix)document.querySelector('[data-search-card][data-modal='+id+']').click();else document.querySelector('[data-add-bot='+p+']').click();if(!d.open||d.querySelector('.modal-box').getBoundingClientRect().width>innerWidth)return 'dialog '+id;
 const f=d.querySelector('form'),e=f.elements;if(e.installation.value!==(suffix?p+suffix:'')||e.assigned||e.default)return 'assignment '+id;
 if(suffix){e.installation.value='Renamed';const edit=new FormData(f);if(edit.get('original_name')!==p+suffix||edit.get('installation')!=='Renamed')return 'original name '+id;e.installation.value=p+suffix}
 if(!e[p==='telegram'?'token':p+'_bot_token']||e[p==='telegram'?'token':p+'_bot_token'].value)return 'token '+id;
 if(e[p==='telegram'?'enabled':p+'_send_responses'].checked!==!suffix)return 'response '+id;
 if(p==='telegram'&&e.telegram_rich_messages_v2.checked!==!suffix)return 'rich '+id;
 if(p==='slack'){if(!e.slack_client_secret||!e.slack_app_token||e.slack_client_id.value!==(suffix?'123':'')||e.slack_bot_token_mode.value!==(suffix==='1'?'manual':'oauth'))return 'slack '+id;
 if((f.querySelector('[data-connect]').textContent.trim()==='Reconnect Slack')!==(suffix==='2'))return 'consent '+id;
 e.slack_bot_token_mode.value='manual';e.slack_bot_token_mode.dispatchEvent(new Event('change'));if(f.querySelector('[data-override]').hidden||!f.querySelector('[data-connect]').hidden)return 'manual'}
 if(suffix&&['test','disconnect','disable','save'].some(op=>!f.querySelector('button[value='+op+']')))return 'controls '+id;d.close()}}
 return 'ok'})()`))
		}
	})
}
