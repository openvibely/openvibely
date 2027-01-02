package pages

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_KanbanSelectionFiltersAndBatchResults(t *testing.T) {
	runPage := isolatedFixturePages(t, chatNavigationChromePath(t), "kanban-batch")
	for _, width := range []int{1280, 778, 390} {
		t.Run(fmt.Sprint(width), func(t *testing.T) { testKanbanSelectionFiltersAndBatchResults(t, width, runPage) })
	}
}

func testKanbanSelectionFiltersAndBatchResults(t *testing.T, width int, runPage func(*testing.T, string, func(*composerFocusCDP))) {
	project := models.Project{ID: "batch-project", Name: "Batch"}
	tasks := []models.Task{
		{ID: "one", Title: "One", Tag: "Channels", ProjectID: project.ID, Category: models.CategoryCompleted, Status: models.StatusCompleted, WorktreeBranch: "one", Priority: 4, GoalMet: true},
		{ID: "two", Title: "Two", Tag: models.TagBug, ProjectID: project.ID, Category: models.CategoryCompleted, Status: models.StatusFailed, WorktreeBranch: "two", Priority: 2},
		{ID: "merged", Title: "Merged", Tag: "channels", ProjectID: project.ID, Category: models.CategoryCompleted, Status: models.StatusCompleted, WorktreeBranch: "merged", MergeStatus: models.MergeStatusMerged, GoalMet: true},
		{ID: "no-branch", Title: "No branch", ProjectID: project.ID, Category: models.CategoryCompleted, Status: models.StatusCompleted},
		{ID: "backlog", Title: "Backlog", ProjectID: project.ID, Category: models.CategoryBacklog, Status: models.StatusPending},
		{ID: "active", Title: "Active", ProjectID: project.ID, Category: models.CategoryActive, Status: models.StatusRunning},
	}
	var mu sync.Mutex
	var mutations []string
	result := make(chan string, 4)
	runner := `<script>
window.addEventListener('DOMContentLoaded', async function() {
 function check(value, message) { if (!value) throw new Error(message); }
 const col = name => document.querySelector('[data-kanban-category="'+name+'"]');
 const filter = (name, value) => col('completed').querySelector('[data-kanban-filter="'+name+'"][data-value="'+value+'"]');
 const action = name => col('completed').querySelector('[data-kanban-action="'+name+'"]');
 const select = name => col(name).querySelector('[data-kanban-select]');
 const visible = () => Array.from(col('completed').querySelectorAll('.card[data-task-id]')).filter(c => !c.hidden);
 const log = () => fetch('/mutations').then(r => r.text());
 const wait = async predicate => { for(let i=0;i<200;i++) { if(predicate()) return; await new Promise(r=>setTimeout(r,10)); } throw new Error('wait timed out'); };
 try {
  for (const name of ['backlog', 'completed']) {
    const headerClear = col(name).querySelector('[data-kanban-clear]');
    check(headerClear && headerClear.classList.contains('hidden'), 'Clear filters hidden initially');
    check(headerClear.nextElementSibling.matches('[data-kanban-menu-key]'), 'Clear filters sits beside kebab');
  }
  check(!document.querySelector('[data-kanban-summary], [data-kanban-scope]'), 'no redundant subheader or action scope');
  const deleteRow = col('completed').querySelector('[data-kanban-action="delete"]').parentElement;
  check(!deleteRow.previousElementSibling.matches('[role="separator"]'), 'Delete shares bulk action group');
  const menu = col('completed').querySelector('[data-kanban-menu-key="column-completed"]');
  menu.querySelector('[data-kanban-menu-trigger]').click();
  await wait(() => menu.getAttribute('data-kanban-menu-positioning') !== 'true');
  if (window.innerWidth >= 640) {
    document.body.click(); // Dismiss Completed before opening Backlog.
    for (const name of ['backlog', 'completed']) {
      const dropdown = col(name).querySelector('[data-kanban-menu-key]');
      if (dropdown.getAttribute('data-kanban-menu-open') !== 'true') dropdown.querySelector('[data-kanban-menu-trigger]').click();
      await wait(() => dropdown.getAttribute('data-kanban-menu-positioning') !== 'true');
      const rows = Array.from(dropdown.querySelector('[data-kanban-menu-content]').children);
      const submenuRows = rows.filter(row => row.querySelector(':scope > [data-menu-submenu-panel]'));
      for (const submenu of submenuRows) {
        for (const ordinary of [select(name).parentElement, dropdown.querySelector('[data-kanban-action="delete"]').parentElement]) {
          submenu.dispatchEvent(new MouseEvent('mouseenter'));
          check(document.querySelector('[data-menu-submenu-portaled="true"]'), name + ' submenu opens before ordinary row hover');
          ordinary.dispatchEvent(new MouseEvent('mouseenter'));
          ordinary.dispatchEvent(new MouseEvent('mouseleave'));
          check(!document.querySelector('[data-menu-submenu-portaled="true"]'), name + ' ordinary row hover closes submenu');
          check(dropdown.getAttribute('data-kanban-menu-open') === 'true', name + ' ordinary row hover keeps main menu open');
        }
      }
      submenuRows[0].dispatchEvent(new MouseEvent('mouseenter'));
      const filterPanel = document.querySelector('[data-menu-submenu-portaled="true"]');
      filterPanel.querySelector('li').dispatchEvent(new MouseEvent('mouseenter'));
      check(document.querySelectorAll('[data-menu-submenu-portaled="true"]').length === 2, name + ' nested filter opens');
      const nestedRows = Array.from(filterPanel.children).filter(row => !row.hidden && row.querySelector(':scope > [data-menu-submenu-panel]'));
      const filterRect = filterPanel.getBoundingClientRect();
      for (const row of nestedRows.slice(1)) {
        const rect = row.getBoundingClientRect();
        row.dispatchEvent(new MouseEvent('mouseenter', {clientX:filterRect.right-12,clientY:rect.top+12}));
        const source = row.querySelector(':scope > [data-menu-submenu-panel]');
        const opened = Array.from(document.querySelectorAll('[data-menu-submenu-portaled="true"]')).find(panel => panel.__openVibelySubmenuSourcePanel === source);
        check(opened && filterPanel.isConnected, name + ' nested sibling opens immediately');
        const rootRect = dropdown.querySelector('[data-kanban-menu-content]').getBoundingClientRect();
        const childRect = opened.getBoundingClientRect();
        check(!opened.querySelector('[data-submenu-back]'), name + ' all panels fit');
        check(childRect.left >= 0 && childRect.right <= innerWidth, name + ' child within viewport');
        check((rootRect.right <= filterRect.left+1 && filterRect.right <= childRect.left+1) ||
              (rootRect.left >= filterRect.right-1 && filterRect.left >= childRect.right-1), name + ' cascade preserves direction');
        row.dispatchEvent(new MouseEvent('mouseleave'));
        opened.dispatchEvent(new MouseEvent('mouseenter'));
        check(opened.isConnected, name + ' row exit into expanded panel preserves selection');
      }
      filterPanel.querySelector('li').dispatchEvent(new MouseEvent('mouseenter'));
      const restoredChoices = Array.from(document.querySelectorAll('[data-menu-submenu-portaled="true"]')).find(panel => panel !== filterPanel);
      restoredChoices.querySelector('li').dispatchEvent(new MouseEvent('mouseenter'));
      check(restoredChoices.isConnected && filterPanel.isConnected, name + ' hovering a choice preserves its menu and ancestors');
      const dynamicRow = document.createElement('li');
      dynamicRow.innerHTML = '<button type="button">Dynamic action</button>';
      filterPanel.appendChild(dynamicRow);
      dynamicRow.dispatchEvent(new MouseEvent('mouseenter'));
      check(filterPanel.isConnected && !restoredChoices.isConnected, name + ' unannotated nested row closes only deeper menus');
      filterPanel.querySelector('li').dispatchEvent(new MouseEvent('mouseenter'));
      dynamicRow.querySelector('button').focus();
      check(filterPanel.isConnected && document.querySelectorAll('[data-menu-submenu-portaled="true"]').length === 1, name + ' nested row focus preserves parent menu');
      const mainRow = document.createElement('li');
      mainRow.innerHTML = '<button type="button">Dynamic main action</button>';
      dropdown.querySelector('[data-kanban-menu-content]').appendChild(mainRow);
      mainRow.dispatchEvent(new MouseEvent('mouseenter'));
      check(!document.querySelector('[data-menu-submenu-portaled="true"]'), name + ' unannotated main row closes submenus');
      mainRow.remove();
      submenuRows[0].dispatchEvent(new MouseEvent('mouseenter'));
      select(name).parentElement.dispatchEvent(new MouseEvent('mouseenter'));
      check(!document.querySelector('[data-menu-submenu-portaled="true"]'), name + ' ordinary row closes nested filters');
      window.closeKanbanMenu(null, false);
    }
    menu.querySelector('[data-kanban-menu-trigger]').click();
    await wait(() => menu.getAttribute('data-kanban-menu-positioning') !== 'true');
  }
  const sort = Array.from(menu.querySelectorAll('button')).find(b => b.textContent.includes('Sort by'));
  sort.click();
  const panel = document.querySelector('[data-menu-submenu-portaled="true"]');
  check(panel, 'Sort submenu opens');
  check(Array.from(panel.querySelectorAll('button[hx-post]')).every(b => b.querySelector('[data-filter-check]') && !b.classList.contains('active')), 'sort uses checkmarks without persistent highlights');
  check(panel.querySelector('button[aria-pressed="true"] [data-filter-check]').textContent.trim() === '✓', 'current sort shows a checkmark');
  let sortSettled = false;
  document.body.addEventListener('htmx:afterSettle', event => { if ((event.detail.requestConfig && event.detail.requestConfig.path || '').includes('/completed/sort')) sortSettled = true; });
  panel.querySelector('button[hx-post]').click();
  await wait(() => sortSettled);
  check(!document.querySelector('[data-kanban-menu-open="true"], [data-menu-submenu-portaled="true"]'), 'sort closes menu after refresh');
  col('completed').querySelector('[data-kanban-menu-trigger]').click();
  select('completed').click();
  check(!document.querySelector('[data-kanban-menu-open="true"]'), 'Select all closes menu');
  check(window.kanbanSelection.size === 4, 'select all Completed');
  check(col('completed').querySelectorAll('[data-kanban-checkbox]:not(.hidden)').length === 4, 'show checkboxes');
  const checkbox = document.querySelector('#task-two input[type=checkbox]'); checkbox.click();
  check(window.kanbanSelection.size === 3 && !window.kanbanSelection.has('two'), 'deselect a card');
  select('backlog').click(); check(window.kanbanSelection.size === 1 && window.kanbanSelection.has('backlog'), 'selection stays in one column');
  select('active').click(); check(window.kanbanSelection.size === 1 && window.kanbanSelection.has('active'), 'select Active');
  check(!col('active').querySelector('[data-kanban-filter]'), 'Active has no filters');
  check(!col('active').querySelector('[hx-post*="/sort"]'), 'Active has no sort');
  const currentMenu = col('completed').querySelector('[data-kanban-menu-key="column-completed"]');
  currentMenu.querySelector('[data-kanban-menu-trigger]').click();
  await wait(() => currentMenu.getAttribute('data-kanban-menu-positioning') !== 'true');
  const filterTrigger = Array.from(currentMenu.querySelectorAll('button')).find(b => b.textContent.trim().startsWith('Filter'));
  filterTrigger.focus();
  filterTrigger.dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowRight', bubbles:true}));
  const filterPanel = document.querySelector('[data-menu-submenu-portaled="true"]');
  check(!filterPanel.querySelector('details'), 'filters must not use accordions');
  if (window.innerWidth < 640) {
    await new Promise(resolve => requestAnimationFrame(resolve));
    check(filterPanel.contains(document.activeElement), 'replacement Filter panel retains keyboard focus');
    check(getComputedStyle(document.activeElement).visibility === 'visible', 'Filter focus is visible');
  }
  const outcome = Array.from(filterPanel.querySelectorAll('button')).find(b => b.textContent.trim() === 'Outcome');
  outcome.focus();
  outcome.dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowRight', bubbles:true}));
  const choices = Array.from(document.querySelectorAll('[data-menu-submenu-portaled="true"]')).find(p => p !== filterPanel);
  check(choices && choices.getClientRects().length, 'Outcome opens a nested submenu');
  if (window.innerWidth >= 640) {
    const parentRect = filterPanel.getBoundingClientRect(), choicesRect = choices.getBoundingClientRect();
    check(Math.min(parentRect.right, choicesRect.right) - Math.max(parentRect.left, choicesRect.left) <= 5, 'desktop choices open beside Filter');
    const mergeTrigger = Array.from(filterPanel.querySelectorAll('button')).find(b => b.textContent.trim() === 'Merge status');
    mergeTrigger.focus();
    mergeTrigger.dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowRight', bubbles:true}));
    check(!choices.isConnected, 'switching filters closes sibling choices');
    const mergePanel = Array.from(document.querySelectorAll('[data-menu-submenu-portaled="true"]')).find(p => p !== filterPanel);
    const firstChoice = mergePanel.querySelector('button'); firstChoice.focus();
    firstChoice.dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowLeft', bubbles:true}));
    check(!mergePanel.isConnected && document.activeElement === mergeTrigger, 'ArrowLeft returns to parent');
    outcome.focus();
    outcome.dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowRight', bubbles:true}));
  }
  if (window.innerWidth < 640) {
    await new Promise(resolve => requestAnimationFrame(resolve));
    check(choices.contains(document.activeElement), 'replacement Outcome panel retains keyboard focus');
    check(getComputedStyle(document.activeElement).visibility === 'visible', 'Outcome focus is visible');
    check(getComputedStyle(filterPanel).visibility === 'hidden', 'mobile choices replace Filter panel');
    check(choices.getBoundingClientRect().width >= 200, 'mobile choices keep readable width');
    choices.querySelector('[data-submenu-back] button').click();
    check(getComputedStyle(filterPanel).visibility !== 'hidden', 'Back restores Filter');
    outcome.focus();
    outcome.dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowRight', bubbles:true}));
  }
  const currentChoices = Array.from(document.querySelectorAll('[data-menu-submenu-portaled="true"]')).find(p => p !== filterPanel);
  currentChoices.querySelector('[data-kanban-filter="status"][data-value="completed"]').click();
  await new Promise(resolve => setTimeout(resolve, 20));
  check(currentChoices.isConnected && filter('status','completed').getAttribute('aria-pressed') === 'true', 'choice stays open and selected');
  currentChoices.querySelector('[data-value="failed"]').click();
  check(visible().length === 4, 'multiple outcomes match either value');
  currentChoices.querySelector('[data-kanban-filter]:not([data-value])').click();
  check(!currentChoices.querySelector('[aria-pressed="true"]'), 'Clear all resets this group');
  if (currentChoices.querySelector('[data-submenu-back]')) currentChoices.querySelector('[data-submenu-back] button').click();
  const tagTrigger = filterPanel.querySelector('[data-filter-count="tag"]').closest('button');
  check(currentMenu.getAttribute('data-kanban-menu-open') === 'true', 'menu still open before switching');
  tagTrigger.focus();
  tagTrigger.dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowRight', bubbles:true}));
  const tags = document.querySelector('[data-menu-submenu-portaled][data-filter-panel="tag"]');
  const search = tags.querySelector('[data-filter-search]');
  const press = key => document.activeElement.dispatchEvent(new KeyboardEvent('keydown', {key, bubbles:true, cancelable:true}));
  const tagOptions = tags.querySelector('[data-filter-options]');
  check(document.activeElement === search, 'keyboard opens search field');
  search.value = 'CHAn'; search.dispatchEvent(new Event('input'));
  press('ArrowDown');
  await wait(() => tags.querySelector('[data-value=other]'));
  check(tags.getBoundingClientRect().bottom <= innerHeight - 7, 'loaded tag list stays inside viewport');
  check(document.activeElement === tags.querySelector('[data-value="channels"]') && search.value === 'CHAn', 'new tags preserve focus and search');
  check(tagOptions.querySelectorAll('[data-value]:not([hidden])').length === 1, 'case-insensitive tag search and deduplication');
  press('Enter');
  check(visible().length === 2, 'case-insensitive custom tag match');
  search.focus(); search.value = '.*'; search.dispatchEvent(new Event('input'));
  press('Enter');
  check(!tags.querySelector('[data-filter-empty]').hidden && visible().length === 2, 'no literal match leaves No tag and Clear all untouched');
  search.value = ''; search.dispatchEvent(new Event('input'));
  press('ArrowUp');
  check(document.activeElement === tagOptions.lastElementChild && tagOptions.scrollTop > 0, 'up from search reveals last tag');
  press('ArrowDown');
  check(document.activeElement === tagOptions.firstElementChild, 'tag navigation wraps within results');
  search.focus(); search.value = 'bug'; search.dispatchEvent(new Event('input'));
  press('Enter');
  check(visible().length === 3 && tagTrigger.textContent.includes('2'), 'tag selection survives search');
  filter('priority','2').click(); filter('priority','4').click();
  check(visible().length === 2, 'multiple priorities intersect selected tags');
  filter('priority','2').click(); filter('priority','4').click();
  tags.querySelector('[data-kanban-filter]:not([data-value])').click();
  check(search.value === '' && visible().length === 4, 'clear tag choices and search');
  const noTag = tags.querySelector('[data-value=""]');
  const custom = tags.querySelector('[data-filter-options] [data-value="no tag"]');
  check(custom && noTag.textContent === 'No tag' && !noTag.closest('[data-filter-options]'), 'No tag is separate from custom tags');
  custom.click();
  check(visible().length === 0, 'custom No tag does not match untagged tasks');
  custom.click();
  search.value = 'bug'; search.dispatchEvent(new Event('input'));
  check(!noTag.hidden, 'No tag stays available during search');
  noTag.click();
  check(visible().length === 1 && visible()[0].dataset.taskId === 'no-branch', 'No tag alone');
  tags.querySelector('[data-value="bug"]').click();
  check(visible().length === 2 && visible().some(c => c.dataset.taskId === 'two') && visible().some(c => c.dataset.taskId === 'no-branch'), 'Bug or No tag');
  tags.querySelector('[data-kanban-filter]:not([data-value])').click();
  check(noTag.getAttribute('aria-pressed') === 'false' && visible().length === 4, 'Clear all resets No tag too');
  tags.querySelector('[data-submenu-back] button')?.click();
  const serverCount = filterPanel.querySelector('[data-filter-count="server"]');
  check(serverCount.closest('li').hidden, 'Server hidden with only Local');
  const icons = document.getElementById('live-machine-icons').content;
  const remote = icons.querySelector('[data-server="local"]').cloneNode(true);
  const id = '1234567890abcdef', repo = '__repo_0123456789abcdef';
  const owner = 'r-' + id + '-remote';
  Object.assign(remote.dataset, {server:id, serverName:'Mac Mini'});
  const unrelated = remote.cloneNode(true);
  Object.assign(unrelated.dataset, {server:'abcdef0123456789', serverName:'Other'});
  const updateCatalog = () => window.dispatchEvent(new Event('openvibely-project-catalog-updated'));
  icons.append(remote, unrelated);
  const two = document.getElementById('task-two');
  check(two.dataset.taskOwnerProject === 'batch-project', 'rendered card carries its owner');
  two.dataset.taskOwnerProject = owner;
  const completed = col('completed');
  completed.dataset.projectId = repo;
  window.openVibelySharedProjects[repo] = ['batch-project', owner];
  updateCatalog();
  check(!serverCount.closest('li').hidden, 'Server available on a shared project');
  const serverTrigger = serverCount.closest('button');
  serverTrigger.focus();
  serverTrigger.dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowRight', bubbles:true}));
  const openServerPanel = () => document.querySelector('[data-menu-submenu-portaled][data-filter-panel="server"]');
  let servers = openServerPanel();
  const option = value => servers.querySelector('[data-value="'+value+'"]');
  const serverSearch = servers.querySelector('input');
  check(servers.querySelectorAll('[data-value] svg').length === 2 && !option(unrelated.dataset.server), 'only relevant server icons');
  completed.dataset.projectId = '__all_projects__'; updateCatalog();
  check(option(unrelated.dataset.server), 'All Projects includes other connected servers');
  option(unrelated.dataset.server).focus();
  completed.dataset.projectId = repo; updateCatalog();
  check(document.activeElement === serverSearch, 'missing server returns focus to search');
  serverSearch.value = 'MiNI'; serverSearch.dispatchEvent(new Event('input'));
  check(option('local').hidden && !option(id).hidden, 'server name search');
  press('ArrowUp');
  updateCatalog();
  check(serverSearch.value === 'MiNI' && option('local').hidden && document.activeElement === option(id), 'catalog refresh retains filtered row focus and query');
  press('Enter');
  check(visible().length === 1 && visible()[0] === two, 'filter by server');
  two.dataset.taskOwnerProject = 'batch-project'; window.kanbanRefresh();
  check(!visible().length, 'transferred card rechecked on refresh');
  two.dataset.taskOwnerProject = owner; window.kanbanRefresh();
  serverSearch.value = ''; serverSearch.dispatchEvent(new Event('input'));
  option(id).focus(); option(id).click();
  check(visible().length === 4 && document.activeElement === option(id), 'last deselection preserves server focus');
  option(id).click();
  filter('tag','').click();
  check(visible().length === 0, 'server and No tag intersect');
  filter('tag','').click();
  option('local').click();
  check(visible().length === 4 && serverCount.textContent === '2', 'servers match either selection');
  check(serverCount.getBoundingClientRect().right <= serverCount.nextElementSibling.getBoundingClientRect().left, 'server count clears chevron');
  filter('priority','4').click();
  check(visible().length === 1 && !col('backlog').querySelector('.card').hidden, 'server and priority intersect independently per column');
  filter('priority','4').click();
  option(id).focus();
  remote.dataset.serverName = 'Renamed'; updateCatalog();
  check(document.activeElement === option(id), 'catalog refresh restores focus by server ID');
  check(option(id).textContent.includes('Renamed') && option(id).getAttribute('aria-pressed') === 'true', 'rename preserves selection');
  const thirdOwner = 'r-' + unrelated.dataset.server + '-third';
  window.openVibelySharedProjects[repo].push(thirdOwner); updateCatalog();
  const count = completed.querySelector('[data-filter-count="server"]');
  const reopenColumn = async dropdown => {
    dropdown.querySelector('[data-kanban-menu-trigger]').click();
    await wait(() => dropdown.getAttribute('data-kanban-menu-positioning') !== 'true');
  };
  const reopenServers = async () => {
    await reopenColumn(currentMenu);
    filterTrigger.click();
    document.querySelector('[data-menu-submenu-portaled] > li > button:has([data-filter-count="server"])').click();
    servers = openServerPanel();
  };
  remote.remove(); updateCatalog();
  check(!servers.isConnected && !currentMenu.hasAttribute('data-kanban-menu-open'), 'disconnect dismisses the entire affected column menu');
  check(count.textContent === '1' && visible().length === 3, 'disconnect keeps only the selected local server');
  icons.append(remote); updateCatalog();
  await reopenServers();
  check(option(id).getAttribute('aria-pressed') === 'false', 'reconnected server returns unselected');
  option('local').click(); option(id).click();
  filter('priority','4').click();
  window.closeKanbanMenu(null, false);
  await reopenColumn(currentMenu);
  window.openVibelySharedProjects[repo] = ['batch-project', thirdOwner]; updateCatalog();
  check(!currentMenu.hasAttribute('data-kanban-menu-open'), 'losing the last selected server dismisses bulk actions even with Filter closed');
  check(!count.textContent && visible().length === 1, 'lost project clears the last server selection and keeps priority');
  filter('priority','4').click();
  check(visible().length === 4 && completed.querySelector('[data-kanban-clear]').classList.contains('hidden'), 'no stale selection');
  await reopenServers();
  option('local').click();
  window.closeKanbanMenu(null, false);
  const backlogMenu = col('backlog').querySelector('[data-kanban-menu-key="column-backlog"]');
  await reopenColumn(backlogMenu);
  unrelated.remove(); completed.dataset.projectId = 'batch-project';
  window.openVibelySharedProjects[repo] = ['batch-project']; updateCatalog();
  check(count.closest('li').hidden && !count.textContent, 'one remaining server clears and hides the filter');
  check(backlogMenu.getAttribute('data-kanban-menu-open') === 'true', 'Completed selection change leaves Backlog menu open');
  completed.dataset.projectId = repo;
  window.openVibelySharedProjects[repo].push(owner); updateCatalog();
  check(!count.closest('li').hidden && !count.textContent && visible().length === 4, 'no hidden filter after reconnect');
  window.closeKanbanMenu(null, false);
  await reopenServers();
  option(id).click();
  window.closeKanbanMenu(null, false);
  filter('priority','4').click();
  document.dispatchEvent(new CustomEvent('htmx:historyRestore', {detail:{}}));
  check(count.textContent === '1' && visible().length === 0, 'history keeps an applicable server filter');
  // A single-copy snapshot can share its filter key with the current multi-server tab.
  completed.dataset.projectId = 'batch-project';
  document.dispatchEvent(new CustomEvent('htmx:historyRestore', {detail:{}}));
  check(count.closest('li').hidden && !count.textContent, 'history clears the hidden server filter');
  check(visible().length === 1 && visible()[0].dataset.taskId === 'one', 'history restores local results and keeps priority');
  filter('priority','4').click();
  remote.remove();
  delete window.openVibelySharedProjects[repo]; two.dataset.taskOwnerProject = 'batch-project';
  window.closeKanbanMenu(null, false);
  filter('status','goal-met').click();
  check(visible().length === 2 && visible().every(c => c.dataset.taskGoalMet === 'true'), 'Goal met includes achieved goals even when merged');
  filter('status','goal-met').click();
  filter('status','completed').click();
  check(visible().length === 3, 'Succeeded still includes completed tasks without achieved goals');
  const mergedCard = document.getElementById('task-merged');
  const branch = mergedCard.dataset.taskBranch;
  mergedCard.dataset.taskBranch = '';
  filter('merge','merged').click();
  check(visible().length === 1 && visible()[0] === mergedCard, 'Merged still matches after branch cleanup');
  filter('merge','none').click();
  check(visible().length === 2, 'Merged and No branch include the cleaned task once');
  filter('merge','merged').click();
  check(visible().length === 2 && visible().includes(mergedCard), 'No branch also matches cleaned tasks');
  filter('merge','none').click();
  mergedCard.dataset.taskBranch = branch;
  filter('merge','unmerged').click();
  filter('merge','none').click();
  check(visible().length === 2, 'unmerged or no branch intersects succeeded outcome');
  filter('merge','none').click();
  check(window.kanbanSelection.size === 0, 'filter clears selection');
  check(visible().length === 1 && visible()[0].dataset.taskId === 'one', 'combined filters');
  check(col('completed').querySelector('[data-kanban-count]').textContent === '1', 'badge counts visible tasks');
  check(!col('completed').querySelector('[data-kanban-clear]').classList.contains('hidden'), 'header Clear filters visible');
  check(document.getElementById('task-two').getClientRects().length === 0, 'hidden cards must not occupy space');
  filter('priority','1').click();
  check(visible().length === 0 && select('completed').disabled, 'Select all disabled when filters hide every task');
  select('completed').click();
  check(window.kanbanSelection.size === 0, 'empty selection does nothing');
  filter('priority','1').click();
  check(!select('completed').disabled, 'Select all reenabled when tasks become visible');
  await window.kanbanBatch(action('pr'));
  check((await log()) === 'one:pr', 'filtered batch scope');
  await wait(() => !document.querySelector('#kanban-board.htmx-request'));
  await new Promise(r=>setTimeout(r,50));
  check(visible().length === 1, 'filter survives refresh');
  col('completed').querySelector('[data-kanban-filter="clear"]').click();
  check(col('completed').querySelector('[data-kanban-clear]').classList.contains('hidden'), 'clearing hides header button');
  check(col('completed').querySelector('[data-kanban-count]').textContent === '4', 'clearing restores count');
  await window.kanbanBatch(action('pr'));
  check((await log()) === 'one:pr,one:pr,merged:pr', 'skip existing closed PR and ineligible branch');
  await new Promise(r=>setTimeout(r,100));
  check(col('completed').querySelector('[data-kanban-progress]').textContent.includes('2 skipped'), 'PR skipped results');
  await window.kanbanBatch(action('ff'));
  check((await log()).endsWith('one:ff,two:ff'), 'FF skips merged and no branch');
  await new Promise(r=>setTimeout(r,100));
  check(col('completed').querySelector('[data-kanban-progress]').textContent.includes('1 failed'), 'HTTP 200 failure toast is a failure');
  check(col('completed').querySelector('[data-kanban-progress]').textContent.includes('2 skipped'), 'merge skips');
  select('completed').click();
  for(const id of ['two','merged','no-branch']) document.querySelector('#task-'+id+' input[type=checkbox]').click();
  check(window.kanbanSelection.size===1, 'subset selected');
  await window.kanbanBatch(action('ff'));
  check((await log()).endsWith('two:ff,one:ff'), 'selected batch scope');
  await new Promise(r=>setTimeout(r,100));
  const beforeStop = await log();
  const pending = window.kanbanBatch(action('ff'));
  col('completed').querySelector('[data-kanban-progress] button').click();
  await pending;
  check((await log()) === beforeStop + ',one:ff', 'Stop finishes current operation and leaves remaining tasks untouched');
  check(col('completed').querySelector('[data-kanban-progress]').textContent.includes('Stopped'), 'stopped progress');
  await new Promise(r=>setTimeout(r,100));
  // Hold each mutation so navigation and progress interactions happen between results.
  const originalFetch = window.fetch, originalAjax = window.htmx.ajax;
  const releases = [];
  const finalRefreshes = [];
  window.fetch = (url, options) => String(url).includes('/worktree/')
    ? new Promise(resolve => releases.push(() => resolve(new Response('<div>done</div>', {status:200}))))
    : originalFetch(url, options);
  window.htmx.ajax = (method, url, options) => {
    const request = originalAjax(method, url, options);
    if (method === 'GET' && url === '/tasks?project_id=batch-project') finalRefreshes.push(request);
    return request;
  };
  const lifecycle = window.kanbanBatch(action('ff'), [
    {id:'one', title:'First'}, {id:'one', title:'Second'}, {id:'one', title:'Third'}
  ]);
  await wait(() => releases.length === 1);
  releases.shift()();
  await wait(() => releases.length === 1);
  const host = col('completed').querySelector('[data-kanban-progress]');
  const stop = host.querySelector('button');
  check(host.firstElementChild === stop, 'batch control precedes status');
  check(!host.querySelector('details, summary'), 'batch status has no Details accordion');
  stop.focus();
  releases.shift()();
  await wait(() => releases.length === 1);
  check(host.querySelector('button') === stop, 'progress preserves Stop control');
  check(document.activeElement === stop, 'progress preserves keyboard focus');
  check(host.textContent.includes('2/3'), 'progress updates counts');
  const oldBoard = document.getElementById('kanban-board');
  const returnedBoard = oldBoard.cloneNode(true);
  returnedBoard.querySelectorAll('[data-kanban-progress]').forEach(el => el.replaceChildren());
  const away = document.createElement('div');
  oldBoard.replaceWith(away);
  document.dispatchEvent(new Event('htmx:afterSwap'));
  // A different project's board must not receive this batch's results.
  const foreignBoard = returnedBoard.cloneNode(true);
  foreignBoard.querySelectorAll('[data-kanban-category]').forEach(el => el.dataset.projectId = 'foreign');
  away.replaceWith(foreignBoard);
  document.dispatchEvent(new Event('htmx:afterSwap'));
  check(!foreignBoard.querySelector('[data-kanban-progress]').textContent, 'results stay project scoped');
  foreignBoard.replaceWith(returnedBoard);
  document.dispatchEvent(new Event('htmx:afterSwap'));
  check(col('completed').querySelector('[data-kanban-progress]').textContent.includes('2/3'), 'return restores current progress');
  releases.shift()();
  await lifecycle;
  check(col('completed').querySelector('[data-kanban-progress]').textContent.includes('3/3'), 'returned board receives final progress');
  check(finalRefreshes.length === 1, 'returned board receives authoritative completion refresh');
  // The batch resolves before its board refresh. Let it finish before mocking Bulk Run.
  await finalRefreshes[0];
  const completedHost = col('completed').querySelector('[data-kanban-progress]');
  const dismiss = completedHost.querySelector('button');
  check(completedHost.firstElementChild === dismiss && dismiss.textContent === '×', 'dismiss x precedes completed status');
  check(!completedHost.querySelector('details, summary'), 'completed status has no accordion');
  dismiss.click();
  check(!completedHost.textContent, 'dismiss clears completed status');
  window.fetch = originalFetch; window.htmx.ajax = originalAjax;
  const originalToast=window.showToast;const deniedToasts=[];
  window.showToast=message=>deniedToasts.push(message);
  window.fetch=async()=>new Response(JSON.stringify({message:'Editor access required'}),{status:403,headers:{'X-OpenVibely-Permission-Denied':'true'}});
  window.htmx.ajax=()=>Promise.resolve();
  try {
  await window.kanbanBatch(action('ff'), [{id:'one',title:'One',status:'completed',merge:''}]);
  check(deniedToasts.length===1&&deniedToasts[0]==='Editor access required','bulk denial emits one permission toast');
  const deniedProgress=col('completed').querySelector('[data-kanban-progress]').textContent;
  check(deniedProgress.includes('1 failed')&&!deniedProgress.includes('Editor access required'),'bulk failure count without inline permission error');
  } finally {window.fetch=originalFetch;window.htmx.ajax=originalAjax;window.showToast=originalToast;}
  const run = col('backlog').querySelector('[data-kanban-action="run"]');
  const targets = ['first','second'].map(id => ({id, title:id, status:'pending'}));
  const liveTasks = window.openVibelyTasks;
  const board = document.getElementById('kanban-board');
  let live = true, downloads = 0, status = 204;
  const runs = [];
  window.openVibelyTasks = {scope:'batch-project', isLiveView: element => live && element === board};
  window.htmx.ajax = () => { downloads++; return Promise.resolve(); };
  window.fetch = async (url, options) => {
    runs.push([url, options.headers]);
    return new Response(null, {status});
  };
  try {
    await window.kanbanBatch(run, targets);
    check(downloads === 0, 'acknowledged live runs must not download the board');
    check(runs.length === 2 && runs.every(([url, headers], i) => url === '/tasks/'+targets[i].id+'/run?project_id=batch-project' &&
      headers['HX-Target'] === 'kanban-board' && headers['X-OpenVibely-Live-Board'] === '1'), 'both runs use the live board');
    status = 200;
    await window.kanbanBatch(run, targets);
    check(downloads === 1, 'unexpected run responses require reconciliation');
    status = 204; live = false;
    await window.kanbanBatch(run, targets);
    check(downloads === 2, 'disconnected boards still refresh after running tasks');
  } finally { window.openVibelyTasks = liveTasks; window.fetch = originalFetch; window.htmx.ajax = originalAjax; }
  await fetch('/result?status=pass', {method:'POST'});
 } catch(error) { await fetch('/result?status='+encodeURIComponent(error.stack), {method:'POST'}); }
});
</script>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html")
		switch {
		case r.URL.Path == "/api/tasks/tags":
			fmt.Fprint(w, `["Channels","Other","Docs","Frontend","Backend","Performance","Design","Testing","Build","Release","No tag"]`)
		case r.URL.Path == "/result":
			result <- r.URL.Query().Get("status")
		case r.URL.Path == "/mutations":
			mu.Lock()
			fmt.Fprint(w, strings.Join(mutations, ","))
			mu.Unlock()
		case r.URL.Path == "/tasks" || r.URL.Path == "/tasks/completed/sort":
			var out bytes.Buffer
			if r.Header.Get("HX-Request") == "true" {
				_ = components.KanbanBoard(tasks, project.ID, "created_desc", "completed_desc", nil, nil).Render(context.Background(), &out)
			} else {
				_ = Tasks([]models.Project{project}, &project, tasks, nil, nil, "created_desc", "completed_desc").Render(context.Background(), &out)
			}
			fmt.Fprint(w, strings.Replace(out.String(), "</head>", runner+"</head>", 1))
		case strings.HasSuffix(r.URL.Path, "/card/merge-options"):
			id := strings.Split(r.URL.Path, "/")[2]
			for _, task := range tasks {
				if task.ID == id {
					state := components.TaskCardMergeMenuState{LocalEligible: task.WorktreeBranch != "", FastForwardEligible: task.WorktreeBranch != "", PullEligible: task.WorktreeBranch != ""}
					if id == "two" {
						state.PullRequest = &models.TaskPullRequest{PRURL: "https://example.com/pr/1", PRState: "closed"}
					}
					_ = components.TaskCardMergeSubmenus(&task, project.ID, state).Render(context.Background(), w)
				}
			}
		case strings.Contains(r.URL.Path, "/worktree/"):
			_ = r.ParseForm()
			if r.FormValue("project_id") != project.ID || r.FormValue("merge_source") != "task_card" {
				http.Error(w, "bad scope", 400)
				return
			}
			id := strings.Split(r.URL.Path, "/")[2]
			action := r.FormValue("merge_type")
			mu.Lock()
			mutations = append(mutations, id+":"+action)
			mu.Unlock()
			if id == "two" {
				w.Header().Set("HX-Trigger", `{"openvibelyToast":{"status":"failed","message":"Cannot fast-forward"}}`)
			}
			fmt.Fprint(w, "<div>refreshed</div>")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	// Set the viewport before DOMContentLoaded chooses the interaction mode.
	runPage(t, "about:blank", func(b *composerFocusCDP) {
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.call("Page.navigate", map[string]any{"url": server.URL + "/tasks?project_id=" + project.ID}, nil)
		select {
		case outcome := <-result:
			if outcome != "pass" {
				t.Fatal(outcome)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("browser timed out")
		}
	})
}
