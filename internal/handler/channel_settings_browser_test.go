package handler

import (
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

// Exercise the editor against the real preview and save handlers, including
// inherited values whose source changes even when their displayed mode does not.
func TestBrowserFunctional_ChannelPermissionsBrowserDraftsAcrossTabs(t *testing.T) {
	snapshot := runChannelPermissionsBrowser(t, `
  sourceFilter('List overridden','All');
  const search=value=>{ const input=q('[type=search]');input.value=value;input.dispatchEvent(new Event('input')); };
  const filter=(name,v)=>{q('[data-filters]').click();pick(name,v)};
  const field=(id,key)=>Array.from(root.querySelectorAll('[data-field-id]')).find(el=>el.dataset.fieldId===JSON.stringify(['discord',id,key]));
  const stage=async(id,key,value)=>{field(id,key).click();click(value);await wait(()=>!root.inert);assert(!q('[role=alert]').textContent,'preview failed')};
  const summary=()=>q('[role=status]').textContent;
  const checkCount=(accounts,providers)=>assert(summary().includes(accounts+' account')&&summary().includes(providers+' provider'),'incorrect draft counts '+summary());
  search('account2');pick('Sort','Name Z–A');filter('Provider','discord');filter('Field','inbound.sender');
  assert(q('[data-count]').textContent==='4 of 24'&&q('[role=rowheader] strong').textContent==='account23','combined filter and sort');
  q('.cp-check').click();click('Actions');
  assert(q('[data-bulk]').hidden&&q('[type=search]').value==='account2'&&q('[data-sort]').selectedIndex===1,'switch did not clear selection or retain search');
  q('[data-filters]').click();
  assert(q('[aria-label=Provider]').value==='discord'&&!q('[aria-label=Field]').value,'provider or tab-specific field');
  q('.cp-popup').hidePopover();
  await stage('account23','actions.send','Allow');
  click('Inbound');assert(q('.cp-fields').childElementCount===1,'lost field filter');
  await stage('account23','inbound.sender','Allow all');
  click('Outbound');await stage('account23','outbound.channel','Allow all');checkCount(1,0);
  click('Defaults');search('disc');assert(!q('.cp-check')&&q('.cp-tabs [aria-pressed=true]').textContent==='Outbound','defaults view');
  await stage('','outbound.channel','Allow all');click('Inbound');await stage('','inbound.sender','Access list');checkCount(1,1);
  assert(field('','inbound.sender').getAttribute('aria-description').includes('23 inherit mode, 23 inherit list'),'provider counts');
  click('Accounts');assert(q('[type=search]').value==='account2','account search lost');
  click('Defaults');assert(q('[type=search]').value==='disc','provider search lost');click('Accounts');
  const project=q('[data-project]'),original=project.value,other=Array.from(project.options).find(o=>o.value&&o.value!==original);
  assert(other,'missing alternate project');
  let warnings=0;window.openVibelyConfirm=async()=>{warnings++;return false};
  project.value=other.value;project.dispatchEvent(new Event('change'));await wait(()=>warnings===1&&project.value===original);checkCount(1,1);
  click('Cancel');assert(!summary()&&q('[data-save]').hidden,'Cancel left drafts');
  assert(field('account23','inbound.sender').getAttribute('aria-description').includes('Default mode, Default list'),'Cancel left an override');
  click('Actions');await stage('account23','actions.send','Allow');
  await stage('account23','actions.send','Use default (Off)');assert(q('[data-save]').hidden,'reverted override counted');
  click('Inbound');click('Defaults');await stage('','inbound.sender','Access list');click('Accounts');
  await stage('account23','inbound.sender','Off');checkCount(1,1);
  click('Save changes');await wait(()=>q('[data-save]').hidden);
`)
	require.Equal(t, "list", snapshot.Defaults["inbound.sender"].Mode)
	require.Equal(t, "list", snapshot.Defaults["outbound.channel"].Mode)
	for _, account := range snapshot.Accounts {
		require.True(t, account.Values["actions.send"].InheritsMode, account.ID)
		require.True(t, account.Values["outbound.channel"].InheritsMode, account.ID)
		v := account.Values["inbound.sender"]
		require.Equal(t, account.ID != "account23", v.InheritsMode, account.ID)
		if account.ID == "account23" {
			require.Equal(t, "off", v.Mode)
		} else {
			require.Equal(t, "list", v.Mode)
		}
	}
}

func TestBrowserFunctional_ChannelPermissionsBrowserBulkAcrossPages(t *testing.T) {
	snapshot := runChannelPermissionsBrowser(t, `
  sourceFilter('List overridden','All');
  const mark=id=>q('[aria-label="Select '+id+' ('+id+')"]').click();
  const stage=async mode=>{pick('Setting',mode);await wait(()=>!root.inert)};
  const list=async(op,id)=>{
    pick('Operation',op);click('Edit list');
    if(id){q('.cp-popup input').value=id;click('Add')}
    click('Done');await wait(()=>!root.inert&&!q('.cp-popup:popover-open'));
    assert(!q('[role=alert]').textContent,'failed '+op);
  };
  q('[data-filters]').click();pick('Field','inbound.sender');
  mark('account00');await stage('off');click('Clear');
  mark('account01');await stage('all');click('Clear');
  mark('account02');await stage('list');click('Clear');
  q('.cp-check').click();mark('account04');click('Next');mark('account20');
  assert(q('.cp-check').indeterminate&&q('[data-bulk]').textContent.includes('22 selected'),'cross-page exclusions');
  await list('add','100');await list('add','100');
  assert(q('[role=status]').textContent.includes('22 accounts'),'duplicate add or hidden rows');
  click('Previous');assert(!q('[aria-label="Select account04 (account04)"]').checked,'excluded account reselected');
  await list('remove','100');
  assert(q('[role=status]').textContent.includes('22 accounts'),'removed the explicit empty lists');
  await list('add','100');
  let question='';window.openVibelyConfirm=async text=>{question=text;return true};
  await list('replace','300');assert(question.includes('22 accounts'),'replacement confirmation scope '+question);
  click('Clear');sourceFilter('All','List overridden');
  assert(q('[data-count]').textContent==='23 of 24','inactive lists lost');
  mark('account01');pick('Operation','reset_list');await wait(()=>!root.inert);
  assert(q('[data-count]').textContent==='22 of 24'&&q('[data-bulk]').hidden,'list-only reset left a hidden selection');
  sourceFilter('List overridden','Mode overridden');mark('account02');pick('Operation','defaults');await wait(()=>!root.inert);
  assert(q('[data-count]').textContent==='2 of 24','reset both did not remove mode override');
  click('Save changes');await wait(()=>q('[data-save]').hidden);
`)
	for _, a := range snapshot.Accounts {
		v := a.Values["inbound.sender"]
		require.Equal(t, a.ID != "account00" && a.ID != "account01", v.InheritsMode, a.ID)
		if a.ID == "account01" {
			require.Equal(t, "all", v.Mode)
		} else {
			require.Equal(t, "off", v.Mode, a.ID)
		}
		switch a.ID {
		case "account01", "account02", "account20":
			require.True(t, v.InheritsList, a.ID)
			require.Empty(t, v.Members, a.ID)
		case "account04":
			require.ElementsMatch(t, []channel.Member{{ID: "200", RunAs: models.BootstrapUserID}, {ID: "300", RunAs: models.BootstrapUserID}}, v.Members, a.ID)
		default:
			require.False(t, v.InheritsList, a.ID)
			require.Equal(t, []channel.Member{{ID: "300", RunAs: models.BootstrapUserID}}, v.Members, a.ID)
		}
	}
}
