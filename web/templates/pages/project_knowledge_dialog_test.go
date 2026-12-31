package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_ProjectKnowledgeDialog(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<!doctype html><html><body><dialog open><form>")
		if err := ProjectSettingsTabs("test").Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `<section id="test-general" data-project-panel="general"><input name="name" required>`)
		if err := ProjectDefaultsFields("test", &models.Project{}, nil, 4, true).Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, "</section>")
		if err := ProjectKnowledgePanel("test", models.SkillMemoryPermissions{ReadSkills: true, WriteSkills: true, AllowGlobalSkillWrites: true}).Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, "</form></dialog>")
		if err := templateui.Tooltips().Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, "</body></html>")
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "knowledge-dialog", func(b *composerFocusCDP) {
		b.waitFor("ready", `String(document.readyState === 'complete')`, "true")
		for _, expression := range []string{
			`document.querySelector('[data-project-tab="knowledge"]').click(); String(document.getElementById('test-general').hidden && !document.getElementById('test-knowledge').hidden)`,
			`String(document.querySelectorAll('[data-model-help] svg.h-4.w-4').length === 5)`,
			`document.querySelector('[aria-label="About Write"]').click(); String(document.getElementById('ov-shared-tooltip').matches(':popover-open') && document.getElementById('ov-shared-tooltip').textContent.includes('Ordinary chat cannot write'))`,
			`document.dispatchEvent(new KeyboardEvent('keydown', {key: 'Escape', bubbles: true})); String(!document.getElementById('ov-shared-tooltip').matches(':popover-open'))`,
			`document.querySelector('[name="write_skills"]').click(); String(document.querySelector('[data-global-skill-switch]').disabled && !document.querySelector('[data-global-skill-switch]').checked && new FormData(document.querySelector('form')).get('allow_global_skill_writes') === 'off')`,
			`document.querySelector('[name="write_skills"]').click(); String(!document.querySelector('[data-global-skill-switch]').disabled && !document.querySelector('[data-global-skill-switch]').checked)`,
			`document.querySelector('[data-global-skill-switch]').click(); document.querySelector('form').reset(); String(new FormData(document.querySelector('form')).get('allow_global_skill_writes') === 'on')`,
			`document.querySelector('form').reportValidity(); String(!document.getElementById('test-general').hidden)`,
			`document.querySelector('[data-project-tab="knowledge"]').click(); document.querySelector('[name="max_workers"]').value = '5'; document.querySelector('[name="max_workers"]').reportValidity(); String(!document.getElementById('test-general').hidden)`,
			`document.querySelector('[name="max_workers"]').value = '2'; document.querySelector('[data-project-tab="knowledge"]').click(); String(new FormData(document.querySelector('form')).get('max_workers') === '2')`,
		} {
			if got := b.evaluate(expression); got != "true" {
				t.Fatalf("%s returned %s", expression, got)
			}
		}
	})
}

func TestBrowserFunctional_ProjectDialogStableTabHeight(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, mode := range []string{"new", "edit"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				// Only the page route renders a dialog; ancillary browser requests
				// must not start a render that can outlive their canceled request.
				if r.URL.Path != "/" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				fmt.Fprintf(w, `<!doctype html><html><head><meta name="viewport" content="width=device-width, initial-scale=1"><link rel="stylesheet" href="%s"><link rel="stylesheet" href="%s"><style>*,*::before,*::after { animation: none !important; transition: none !important; }</style></head><body>`, static.URL("app.css"), static.URL("app-utilities.css"))
				dialog := NewProjectDialog(nil, true, 4)
				if mode == "edit" {
					dialog = EditProjectDialog(&models.Project{ID: "test", Name: "Test project", RepoPath: "/tmp/project", IsDefault: true}, nil, true, 4, models.ProjectRepoPathHealth{}, true, false)
				}
				if err := dialog.Render(models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID, IsServerAdmin: true}), w); err != nil {
					t.Error(err)
				}
				fmt.Fprint(w, `<input id="standard-modal-input" class="input input-bordered" aria-label="Standard input" style="position:fixed;visibility:hidden"></body></html>`)
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL, "project-tab-height-"+mode, func(b *composerFocusCDP) {
				b.waitFor("dialog ready", `String(document.readyState === 'complete' && document.querySelector('dialog').open)`, "true")
				for _, viewport := range []struct{ width, height int }{{1728, 1080}, {1280, 900}, {1280, 640}, {390, 640}} {
					b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": viewport.width, "height": viewport.height, "deviceScaleFactor": 1, "mobile": false}, nil)
					result := b.evaluate(`(() => {
					 const box = document.querySelector('.modal-box');
					 const footer = box.querySelector('.modal-action');
					 const content = box.querySelector('[data-project-tab-content]');
					 const before = box.getBoundingClientRect();
					 const general = box.querySelector('[data-project-panel="general"]');
					 if (innerWidth > 640 && innerHeight >= 900 && content.clientHeight - general.getBoundingClientRect().height > 80) return 'excess empty space below general fields';
					 const footerBefore = footer.getBoundingClientRect();
					 if (footerBefore.bottom > innerHeight || before.top < 0) return 'modal actions outside viewport ' + JSON.stringify({box:before.toJSON(),footer:footerBefore.toJSON(),content:content.getBoundingClientRect().toJSON(),scroll:content.scrollHeight});
					 for (const tab of ['knowledge', 'general', 'knowledge', 'general']) {
					   box.querySelector('[data-project-tab="' + tab + '"]').click();
					   if (tab === 'general') {
					     const model = box.querySelector('[name="default_agent_config_id"]');
					     const workers = box.querySelector('[name="max_workers"]');
					     if (model.closest('[data-project-panel]').dataset.projectPanel !== 'general' || workers.closest('[data-project-panel]').dataset.projectPanel !== 'general') return 'defaults outside general';
					     const m = model.getBoundingClientRect(), w = workers.getBoundingClientRect();
					     if (innerWidth > 640 ? Math.abs(m.top - w.top) > 1 || w.left <= m.left : w.top <= m.top) return 'incorrect field layout';
					     for (const field of box.querySelectorAll('[data-project-panel="general"] input:not([type="hidden"]):not([type="checkbox"]), [data-project-panel="general"] select')) {
					       const bounds = field.getBoundingClientRect();
					       if (bounds.height && Math.abs(bounds.height - w.height) > 1) return 'inconsistent control heights';
					     }
					     if (Math.abs(w.height - document.getElementById('standard-modal-input').getBoundingClientRect().height) > 1) return 'controls differ from standard modal height';
					     if (content.scrollWidth > content.clientWidth) return 'controls overflow';
					     if (innerWidth > 640 && innerHeight >= 900 && (content.scrollHeight > content.clientHeight || Math.max(m.bottom, w.bottom) > content.getBoundingClientRect().bottom)) return 'defaults require desktop scrolling ' + JSON.stringify({content:content.getBoundingClientRect().toJSON(),scrollHeight:content.scrollHeight,general:general.getBoundingClientRect().toJSON()});
					   }
					   if (box.querySelector('thead th').textContent !== 'Resource') return 'missing resource heading';
					   const after = box.getBoundingClientRect();
					   if (Math.abs(after.height - before.height) > 1 || Math.abs(after.top - before.top) > 1 || Math.abs(footer.getBoundingClientRect().top - footerBefore.top) > 1) return 'modal moved on ' + tab;
					 }
					 content.scrollTop = content.scrollHeight;
					 if (content.scrollHeight > content.clientHeight && content.scrollTop === 0) return 'content cannot scroll';
					 return 'stable';
					})()`)
					if result != "stable" {
						t.Fatalf("%dx%d: %s", viewport.width, viewport.height, result)
					}
				}
			})
		})
	}
}

func TestBrowserFunctional_ProjectRepoRecovery(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		fmt.Fprintf(w, `<!doctype html><html><head><link rel="stylesheet" href="%s"><link rel="stylesheet" href="%s"></head><body>`, static.URL("app.css"), static.URL("app-utilities.css"))
		if err := EditProjectDialog(&models.Project{ID: "recover-test", Name: "Test", RepoURL: "https://github.com/acme/widgets", RepoPath: "/missing", IsDefault: true}, nil, true, 4, models.ProjectRepoPathHealth{Status: models.RepoPathHealthMissing}, false, false).Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `<script src="/static/permission-errors.js"></script></body></html>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "project-recovery", func(b *composerFocusCDP) {
		// The button is parsed before the external permission-error script loads.
		b.waitFor("recovery controls and permission handler ready", `String(document.readyState === 'complete' && !!document.querySelector('[data-recover-repo]') && typeof window.openVibelyPermissionErrors?.fetch === 'function')`, "true")
		result := b.evaluateAwait(`(async()=>{
 const button=document.querySelector('[data-recover-repo]');window.deniedRecoveryToasts=[];window.showToast=m=>deniedRecoveryToasts.push(m);window.fetch=async()=>new Response(JSON.stringify({message:'Maintainer access required'}),{status:403,headers:{'X-OpenVibely-Permission-Denied':'true'}});
 button.click();for(let i=0;i<100&&button.disabled;i++)await new Promise(r=>setTimeout(r,10));
 return deniedRecoveryToasts.length===1&&deniedRecoveryToasts[0]==='Maintainer access required'&&!button.disabled&&document.querySelector('[data-recovery-feedback]').classList.contains('hidden')&&document.querySelector('[name="repo_url"]').value==='https://github.com/acme/widgets'?'ok':'denied recovery changed form';})()`)
		if result != "ok" {
			t.Fatal(result)
		}
		b.evaluate(`window.recoveryRequests=[]; window.fetch=(url,options)=>{recoveryRequests.push([url,options.method]);return new Promise(resolve=>window.finishRecovery=resolve)};document.querySelector('[data-recover-repo]').click();document.querySelector('[data-recover-repo]').click();'ok'`)
		b.waitFor("single in-flight request", `String(recoveryRequests.length===1 && recoveryRequests[0][0]==='/projects/recover-test/reclone' && recoveryRequests[0][1]==='POST' && document.querySelector('[data-recover-repo]').disabled)`, "true")
		b.evaluate(`finishRecovery({ok:false,json:async()=>({error:'Check GitHub access'})});'ok'`)
		b.waitFor("retry after error", `String(!document.querySelector('[data-recover-repo]').disabled && document.querySelector('[data-recovery-feedback]').textContent==='Check GitHub access' && !document.querySelector('[data-recovery-feedback]').classList.contains('hidden'))`, "true")
		b.evaluate(`document.querySelector('[data-recover-repo]').click();finishRecovery({ok:true,json:async()=>({status:'healthy'})});'ok'`)
		b.waitFor("healthy after recovery", `String(document.querySelector('[data-repo-path-health]').dataset.repoPathHealth==='healthy' && !document.querySelector('[data-recover-repo]') && document.querySelector('[name="repo_url"]').value==='https://github.com/acme/widgets')`, "true")
	})
}

func TestBrowserFunctional_ProjectRepositorySourceVisibility(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, mode := range []string{"new", "edit", "edit-remote", "edit-legacy-local"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/" {
					if err := layout.Base("Projects", nil, "default").Render(r.Context(), w); err != nil {
						t.Error(err)
					}
					return
				}
				if r.URL.Path != "/dialog" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				dialog := NewProjectDialog(nil, true, 4)
				if mode != "new" {
					project := &models.Project{ID: "test", Name: "Test", RepoPath: "/tmp/project", IsDefault: true}
					if mode == "edit-remote" {
						project.RepoURL = "https://github.com/acme/widgets"
					}
					dialog = EditProjectDialog(project, nil, mode != "edit-legacy-local", 4, models.ProjectRepoPathHealth{}, true, false)
				}
				if err := dialog.Render(r.Context(), w); err != nil {
					t.Error(err)
				}

			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL, "repo-source-"+mode, func(b *composerFocusCDP) {
				b.waitFor("shell ready", `String(document.readyState==='complete' && !!window.htmx && !!document.getElementById('project-settings-container'))`, "true")
				b.evaluate(`document.body.addEventListener('htmx:beforeSwap', function onDialogSwap(e) {
 if (e.detail.pathInfo.requestPath !== '/dialog') return;
 document.body.removeEventListener('htmx:beforeSwap', onDialogSwap);
 const parsed = new DOMParser().parseFromString(e.detail.serverResponse, 'text/html');
 const remote = parsed.querySelector('[name="repo_source"]').value === 'github';
 window.initialRepoVisibility = parsed.querySelector('[id$="-local-fields"]').hidden === remote && parsed.querySelector('[id$="-github-fields"]').hidden === !remote;
 });htmx.ajax('GET','/dialog',{target:'#project-settings-container',swap:'innerHTML'});'ok'`)
				b.waitFor("ready", `String(document.readyState==='complete' && !!document.querySelector('dialog[open]'))`, "true")
				b.waitFor("server-rendered source visibility", `String(window.initialRepoVisibility)`, "true")
				check := `(() => {
     const source=document.querySelector('[name="repo_source"]');
     const remote=source.value==='github';
     const local=document.querySelector('[id$="-local-fields"]');
     const github=document.querySelector('[id$="-github-fields"]');
     const localVisible=local.getBoundingClientRect().height>0;
     const githubVisible=github.getBoundingClientRect().height>0;
     const url=document.querySelector('[name="repo_url"]');
     return String(localVisible===!remote && githubVisible===remote && url.required===remote);
    })()`
				if got := b.evaluate(check); got != "true" {
					t.Fatalf("initial repository fields visibility: %s", got)
				}
				for _, source := range []string{"github", "local"} {
					b.evaluate(fmt.Sprintf(`var source=document.querySelector('[name="repo_source"]');source.value=%q;source.dispatchEvent(new Event('change'));'ok'`, source))
					if got := b.evaluate(check); got != "true" {
						t.Fatalf("%s fields visibility: %s", source, got)
					}
				}
			})
		})
	}
}

func TestBrowserFunctional_ProjectSubmitProgress(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, tc := range []struct{ mode, source, label string }{
		{"new", "local", "Creating..."}, {"new", "github", "Cloning repository..."},
		{"edit", "local", "Saving..."}, {"edit", "github", "Cloning repository..."}, {"edit-remote", "github", "Saving..."}, {"edit-parent", "github", "Saving..."},
	} {
		t.Run(tc.mode+"-"+tc.source, func(t *testing.T) {
			computerEnabled := tc.source == "local"
			responses := make(chan int, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/" {
					if err := layout.Base("Projects", nil, "default").Render(r.Context(), w); err != nil {
						t.Error(err)
					}
					return
				}
				if r.URL.Path == "/api/tasks/git-targets" {
					fmt.Fprint(w, `{"repositories":[{"url":"https://github.com/acme/new","name":"acme/new"},{"url":"https://github.com/team/original","name":"team/original","upstream":true}]}`)
					return
				}
				if r.URL.Path == "/submit" {
					if tc.mode != "new" {
						if err := r.ParseForm(); err != nil {
							t.Error(err)
						}
						if r.PostForm.Has("max_workers") {
							t.Error("unchanged worker limit included in project edit")
						}
					}
					select {
					case status := <-responses:
						if tc.mode != "new" {
							// Only submit the Auto-PR destination if the user changed it.
							changed := status == http.StatusOK
							if changed && (tc.mode == "edit-parent" || tc.mode == "edit-remote") {
								if got := r.PostForm.Get("auto_pr_target"); got != "upstream:team/original" {
									t.Errorf("expected the selected upstream repository, got %q", got)
								}
							} else if r.PostForm.Has("auto_pr_target") {
								t.Error("unchanged Auto-PR target included in project edit")
							}
							if r.PostForm.Has("computer_setting_present") != changed || r.PostForm.Has("computer_enabled") != (changed && !computerEnabled) {
								t.Errorf("unexpected computer fields in project edit: %v", r.PostForm)
							}
						}
						w.WriteHeader(status)
					case <-r.Context().Done():
					}
					return
				}
				if r.URL.Path != "/dialog" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				dialog := NewProjectDialog(nil, true, 4)
				if tc.mode != "new" {
					limit := 2
					project := &models.Project{ID: "test", Name: "Test", RepoPath: "/tmp/project", MaxWorkers: &limit}
					if tc.mode == "edit-parent" {
						project.AutoPRTargetURL = "https://github.com/team/old"
					}
					if tc.mode == "edit-remote" || tc.mode == "edit-parent" {
						project.RepoURL = "https://github.com/acme/new"
					}
					dialog = EditProjectDialog(project, nil, true, 4, models.ProjectRepoPathHealth{}, true, computerEnabled)
				}
				if err := dialog.Render(r.Context(), w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL, "submit-progress", func(b *composerFocusCDP) {
				b.waitFor("shell", `String(document.readyState==='complete' && !!window.htmx)`, "true")
				b.evaluate(`htmx.ajax('GET','/dialog',{target:'#project-settings-container',swap:'innerHTML'});'ok'`)
				b.waitFor("dialog", `String(!!document.querySelector('dialog[open] form[hx-swap]'))`, "true")
				// Change a non-repository field even when the remote URL is unchanged.
				// A no-op edit correctly closes without a request or busy indicator.
				b.evaluate(fmt.Sprintf(`window.submitForm=document.querySelector('dialog[open] form[hx-swap]');window.submitButton=submitForm.querySelector('[type="submit"]');window.submitSpinner=submitButton.querySelector('.htmx-indicator');window.normalWidth=submitButton.getBoundingClientRect().width;
     submitForm.setAttribute(submitForm.hasAttribute('hx-put')?'hx-put':'hx-post','/submit');htmx.process(submitForm);
     submitForm.elements.description.value='Updated description';submitForm.elements.name.value='Test';submitForm.elements.repo_path.value='/tmp/project';submitForm.elements.repo_url.value='https://github.com/acme/new';submitForm.elements.repo_source.value=%q;submitForm.elements.repo_source.dispatchEvent(new Event('change'));'ok'`, tc.source))
				for _, status := range []int{http.StatusBadRequest, http.StatusOK} {
					if tc.mode != "new" && status == http.StatusOK {
						b.evaluate(`submitForm.elements.computer_enabled.click();'ok'`)
						if tc.mode == "edit-parent" {
							b.waitFor("saved target stays selected until the current parent is picked", `String(submitForm.elements.auto_pr_target.selectedOptions[0].textContent==='team/old' && submitForm.elements.auto_pr_target.querySelector('[data-current-parent]')?.textContent==='team/original')`, "true")
							b.evaluate(`submitForm.elements.auto_pr_target.querySelector('[data-current-parent]').selected=true;'ok'`)
						}
						if tc.mode == "edit-remote" {
							b.waitFor("project setting names both repositories", `Array.from(submitForm.elements.auto_pr_target.querySelectorAll('option:not([hidden])'),o=>o.textContent).join(' ')`, "acme/new team/original")
							b.evaluate(`submitForm.elements.auto_pr_target.querySelector('[data-current-parent]').selected=true;'ok'`)
						}
					}
					b.evaluate(`submitForm.requestSubmit();'ok'`)
					b.waitFor("busy label and spinner", fmt.Sprintf(`String(submitButton.disabled && submitButton.innerText.trim()===%q && submitSpinner.getBoundingClientRect().width>0 && getComputedStyle(submitSpinner).opacity==='1' && submitForm.querySelector('[id$="-cancel-button"]').disabled)`, tc.label), "true")
					for _, viewport := range []struct{ width, height int }{{1280, 900}, {390, 640}, {320, 640}} {
						b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": viewport.width, "height": viewport.height, "deviceScaleFactor": 1, "mobile": false}, nil)
						result := b.evaluate(`(() => {
                            const footer=submitForm.querySelector('.modal-action');
                            const bounds=footer.getBoundingClientRect();
                            for (const button of footer.querySelectorAll('button')) {
                                const r=button.getBoundingClientRect();
                                if(r.left < Math.max(0,bounds.left)-1 || r.right > Math.min(innerWidth,bounds.right)+1 || r.bottom > innerHeight+1) return 'button outside footer or viewport: '+button.textContent.trim();
                            }
                            if(document.querySelector('dialog[open] .modal-box').scrollWidth > innerWidth) return 'horizontal overflow';
                            return 'ok';
                        })()`)
						if result != "ok" {
							t.Errorf("%dx%d: %s", viewport.width, viewport.height, result)
						}
					}
					responses <- status
					b.waitFor("idle button restored", `String(!submitButton.disabled && submitSpinner.getBoundingClientRect().width===0 && Math.abs(submitButton.getBoundingClientRect().width-normalWidth)<1 && !submitForm.querySelector('[id$="-cancel-button"]').disabled)`, "true")
				}
			})
		})
	}
}

func TestBrowserFunctional_ProjectPartialSaveRetry(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/":
			if err := layout.Base("Projects", nil, "default").Render(r.Context(), w); err != nil {
				t.Error(err)
			}
		case "/dialog":
			limit := 5
			project := &models.Project{ID: "test", Name: "Test", RepoPath: "/tmp/project", MaxWorkers: &limit}
			if err := EditProjectDialog(project, nil, true, 5, models.ProjectRepoPathHealth{}, true, true).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "partial-save", func(b *composerFocusCDP) {
		b.waitFor("shell", `String(document.readyState==='complete' && !!window.htmx)`, "true")
		b.evaluate(`htmx.ajax('GET','/dialog',{target:'#project-settings-container',swap:'innerHTML'});'ok'`)
		b.waitFor("dialog", `String(!!document.querySelector('dialog[open] form[hx-put]'))`, "true")
		b.evaluate(`window.projectForm=document.querySelector('dialog[open] form[hx-put]');
			window.attempts=[];
			const originalFetch=window.fetch;
			window.fetch=async (url,opts)=>{
				if(opts?.method!=='PUT') return originalFetch(url,opts);
				attempts.push([opts.body.get('max_workers'),opts.body.get('computer_setting_present'),opts.body.has('computer_enabled')]);
				return new Response(null,{status:204,headers:{'X-Project-Settings-Saved':'true'}});
			};
			projectForm.elements.computer_enabled.click();'ok'`)
		// Retry the busy toggle alone, then restore the original worker limit.
		for i, limit := range []int{2, 2, 5} {
			b.evaluate(fmt.Sprintf(`projectForm.elements.max_workers.value='%d';projectForm.requestSubmit();'ok'`, limit))
			b.waitFor("partial save", `String(attempts.length && !projectForm.elements.max_workers.disabled ? attempts.length : 0)`, fmt.Sprint(i+1))
		}
		if got := b.evaluate(`JSON.stringify(attempts)`); got != `[["2","1",false],[null,"1",false],["5","1",false]]` {
			t.Fatalf("unexpected retry fields: %s", got)
		}
	})
}
