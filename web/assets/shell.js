import { api } from './api.js';
import { logout } from './auth.js';
import { loadNotifications, toggleNotifications } from './notifications.js';
import { closePalette, openPalette } from './palette.js';
import { state, storeGet, storeSet } from './state.js';
import { closeTab, loadTabs, renderTabs } from './tabs.js';
import { agentGlyph, app, badge, closeModal, copyText, modal, modalRoot, toast } from './ui.js';
import { connectWS } from './ws.js';
import { applyDiffMode } from './components/transcript.js';
import { t } from './i18n.js';
import { svgIcon } from './icons.js';
import { countLabel, cwdKey, esc, groupProjects, versionLabel } from './ui-format.js';

export const navItems = [
  ['#/', 'Home', 'home', 'overview'],
  ['#/projects', 'Projects', 'projects', 'projects'],
  ['#/sessions', 'Sessions', 'sessions', 'sessions'],
  ['#/tasks', 'Tasks', 'task', 'tasks'],
  ['#/usage', 'Usage', 'usage', 'usage'],
  ['#/fanout', 'Fan-out', 'branch', 'fanout'],
  ['#/runs', 'Active', 'runs', 'runs'],
  ['#/workspace', 'Workspace', 'panelRight', 'workspace'],
  ['#/hosts', 'Hosts', 'hosts', 'hosts'],
  ['#/settings', 'Settings', 'settings', 'settings'],
];

const mobilePrimary = new Set(['overview', 'projects', 'sessions', 'runs', 'hosts']);

// renderShell runs again on some pages that re-render themselves from a
// WebSocket event. Keep one shell handler so those re-renders do not multiply
// the sidebar/notification reloads.
let shellWsHandler = null;
let sidebarTimer = null;
// Sessions that are being written change on every discovery tick. Rendering
// identical markup again makes the sidebar flicker, so keep the last result.
let lastSidebarHtml = '';

function mobileMoreDialog() {
  const secondary = navItems.filter(([, , , key]) => !mobilePrimary.has(key));
  modal(`<h2>${t('More')}</h2>
    <nav class="mobile-more-list" aria-label="${t('More navigation')}">
      ${secondary.map(([href, label, icon]) => `<a class="mobile-more-row" href="${href}">${svgIcon(icon)}<span>${t(label)}</span></a>`).join('')}
    </nav>
    <div class="modal-actions"><button class="btn ghost" type="button" data-close>${t('Close')}</button></div>`);
  modalRoot.querySelectorAll('.mobile-more-row').forEach((link) => link.addEventListener('click', closeModal));
}

export function renderShell(active = 'overview') {
  const initials = (state.me?.username || '?').slice(0, 1).toUpperCase();
  const role = state.me?.role || 'member';
  const collapsed = storeGet('nexus-sidebar-collapsed', false);
  lastSidebarHtml = '';
  app.className = '';
  app.innerHTML = `
    <div class="layout ${collapsed ? 'sidebar-collapsed' : ''} ${state.embed ? 'embed' : ''}" id="layout">
      <aside class="sidebar" id="sidebar">
        <div class="sidebar-top">
          <a class="brand" href="#/" title="AgentNexus home">
            <span class="brand-mark" aria-hidden="true"><img src="/icon.svg" alt=""></span>
            <span class="brand-text"><strong>AgentNexus</strong>${state.hubName && state.hubName !== 'AgentNexus' ? `<small>${esc(state.hubName)}</small>` : ''}</span>
          </a>
          <button class="icon-btn sidebar-toggle" id="sidebar-toggle" type="button" title="${collapsed ? t('Expand sidebar') : t('Collapse sidebar')}" aria-label="${collapsed ? t('Expand sidebar') : t('Collapse sidebar')}">${svgIcon('panelLeft')}</button>
        </div>
        <nav class="nav" aria-label="${t('Main navigation')}">
          ${navItems.map(([href, label, icon, key]) => `
            <a href="${href}" class="${key === active ? 'active' : ''} ${mobilePrimary.has(key) ? 'nav-primary' : 'nav-secondary'}" title="${t(label)}">
              <span class="icon" aria-hidden="true">${svgIcon(icon)}</span><span class="nav-label">${t(label)}</span>
            </a>`).join('')}
          <button class="nav-more" id="mobile-more" type="button" aria-label="${t('More navigation')}" aria-haspopup="dialog">
            <span class="icon" aria-hidden="true">${svgIcon('menu')}</span><span class="nav-label">${t('More')}</span>
          </button>
        </nav>
        <div class="sidebar-extra" id="sidebar-extra"><div class="side-loading"><span class="spinner"></span></div></div>
        <div class="sidebar-foot">
          <div class="user-chip" title="${esc(state.me.username)}">
            <span class="avatar">${esc(initials)}</span>
            <span class="user-meta nav-label"><strong>${esc(state.me.username)}</strong><small>${esc(t(role))}</small></span>
            <button class="icon-btn user-logout" id="logout" type="button" title="${t('Sign out')}" aria-label="${t('Sign out')}">${svgIcon('external')}</button>
          </div>
          <div class="sidebar-meta">
            <span title="${t('Version')}">AgentNexus ${esc(versionLabel(state.version) || t('unknown'))}</span>
            <a href="https://github.com/AlexanderWagnerDev/agent-nexus" target="_blank" rel="noopener noreferrer" title="${t('Source code on GitHub')}">GitHub${svgIcon('external', 11)}</a>
          </div>
        </div>
      </aside>
      <main class="main">
        <header class="topbar">
          <div class="topbar-title">
            <button class="icon-btn mobile-nav" id="mobile-nav" type="button" aria-label="${t('Open navigation')}">${svgIcon('menu')}</button>
            <div><h1 id="page-title">${t('Home')}</h1><div class="sub" id="page-sub"></div></div>
          </div>
          <div class="topbar-actions" id="page-actions"></div>
          <div class="topbar-tools">
            <button class="command-trigger" id="command-trigger" type="button" aria-label="${t('Search or jump to')}">
              ${svgIcon('search')}<span>${t('Search or jump to…')}</span><kbd>Ctrl K</kbd>
            </button>
            <button class="icon-btn" id="theme-toggle" type="button" title="${t('Switch theme')}" aria-label="${t('Switch theme')}">${themeIcon()}</button>
            <button class="icon-btn notification-button" id="notif-toggle" type="button" title="${t('Notifications')}" aria-label="${t('Notifications')}">
              ${svgIcon('bell')}<span class="notification-badge" id="notif-badge"></span>
            </button>
          </div>
        </header>
        <div class="tabs-bar" id="tabs-bar"></div>
        <div class="view" id="view"></div>
        <div class="notif-popover" id="notif-panel" tabindex="-1" hidden></div>
      </main>
    </div>`;
  document.getElementById('logout').addEventListener('click', logout);
  document.getElementById('mobile-nav')?.addEventListener('click', () => document.getElementById('layout').classList.toggle('mobile-sidebar-open'));
  document.getElementById('sidebar-toggle')?.addEventListener('click', toggleSidebar);
  document.getElementById('command-trigger')?.addEventListener('click', openPalette);
  document.getElementById('notif-toggle')?.addEventListener('click', toggleNotifications);
  document.getElementById('mobile-more')?.addEventListener('click', mobileMoreDialog);
  document.getElementById('theme-toggle')?.addEventListener('click', async () => {
    const order = ['system', 'dark', 'light'];
    const current = state.settings.theme || 'system';
    const next = order[(order.indexOf(current) + 1) % order.length];
    try {
      await saveTheme(next);
      toast(t('Theme: {name}', { name: t(next.charAt(0).toUpperCase() + next.slice(1)) }));
    } catch (err) {
      toast(err.message, true);
    }
  });
  if (!state.embed) {
    loadSidebar().catch(() => {});
    loadNotifications().catch(() => {});
  }
  if (shellWsHandler) state.wsHandlers.delete(shellWsHandler);
  shellWsHandler = (msg) => {
    if (msg.type === 'host.updated' || msg.type === 'sessions.changed' || msg.type === 'run.state' || msg.type === 'run.exit') {
      if (sidebarTimer) return;
      sidebarTimer = setTimeout(() => { sidebarTimer = null; loadSidebar().catch(() => {}); }, 1200);
    }
    if (msg.type === 'run.exit' || msg.type === 'run.error' || (msg.type === 'run.event' && msg.event?.type === 'approval.requested')) {
      setTimeout(() => loadNotifications().catch(() => {}), 500);
    }
  };
  state.wsHandlers.add(shellWsHandler);
  renderTabs();
  if (state.notifTimer) clearInterval(state.notifTimer);
  if (!state.embed) state.notifTimer = setInterval(() => { if (state.me) loadNotifications().catch(() => {}); }, 30000);
  connectWS();
}

export function themeIcon() {
  const mode = state.settings.theme || 'system';
  return svgIcon(mode === 'dark' ? 'moon' : mode === 'light' ? 'sun' : 'monitor');
}

export function toggleSidebar() {
  const layout = document.getElementById('layout');
  if (!layout) return;
  const collapsed = layout.classList.toggle('sidebar-collapsed');
  storeSet('nexus-sidebar-collapsed', collapsed);
  const button = document.getElementById('sidebar-toggle');
  if (button) {
    const label = collapsed ? 'Expand sidebar' : 'Collapse sidebar';
    button.title = label;
    button.setAttribute('aria-label', label);
  }
}

export function sidebarSession(s) {
  const title = s.title || t('Untitled session');
  return `<a class="side-row side-session" href="#/sessions/${esc(s.id)}?chat=1" title="${esc(title)}">
    <span class="side-state ${s.state === 'running' ? 'running' : s.state === 'waiting_for_input' ? 'waiting' : ''}"></span>
    ${agentGlyph(s.agent, 'small')}
    <span class="truncate">${esc(title)}</span>
  </a>`;
}

export async function loadSidebar() {
  const box = document.getElementById('sidebar-extra');
  if (!box) return;
  try {
    const [{ hosts }, { sessions, has_more }, { projects }, favorites] = await Promise.all([
      api('/hosts'),
      api('/sessions?limit=200'),
      api('/projects?limit=40'),
      api('/favorites'),
    ]);
    state.favorites = new Set(Object.keys(favorites.ids || {}));
    const active = sessions.filter((s) => s.state === 'running' || s.state === 'waiting_for_input').slice(0, 5);
    const recent = sessions.slice(0, 6);
    const pinned = favorites.sessions || [];
    const projectGroups = groupProjects(projects).slice(0, 6).map((group) => {
      const first = group.projects[0];
      const items = sessions.filter((s) => group.projects.some((p) => s.host_id === p.host_id && cwdKey(s.cwd) === cwdKey(p.cwd))).slice(0, 3);
      const href = group.url
        ? `#/sessions?repo=${encodeURIComponent(group.url)}`
        : `#/sessions?project=${encodeURIComponent(first.cwd)}&host=${encodeURIComponent(first.host_id)}`;
      const meta = group.hosts.length > 1
        ? `${group.hosts.length} ${t('hosts')}`
        : esc(group.hosts[0]?.name || group.host_id);
      return `<details class="side-project" ${group.active ? 'open' : ''}>
        <summary title="${esc(first.cwd)}">
          <span class="side-project-name">${svgIcon('folder')}<span class="truncate">${esc(group.name)}</span></span>
          ${group.active ? `<span class="count active">${group.active}</span>` : `<span class="count">${group.sessions}</span>`}
          ${svgIcon('chevronRight')}
        </summary>
        <div class="side-project-meta">${meta}${group.branches[0] ? ` · ${esc(group.branches[0])}` : ''}</div>
        ${items.map(sidebarSession).join('')}
        <a class="side-more" href="${href}">${t('All')} ${countLabel(group.sessions, 'session', 'sessions')}</a>
      </details>`;
    }).join('');
    const hostRows = [...hosts].sort((a, b) => Number(Boolean(b.favorite)) - Number(Boolean(a.favorite)) || a.name.localeCompare(b.name)).slice(0, 5).map((h) => `<a class="side-row" href="#/hosts/${encodeURIComponent(h.id)}" title="${esc(h.name)}"><span class="side-state ${h.status === 'online' ? 'online' : ''}"></span><span class="truncate">${h.favorite ? '★ ' : ''}${esc(h.name)}</span><span class="side-meta">${(h.agents || []).length}</span></a>`).join('');
    const html = `
      ${active.length ? `<div class="side-section"><div class="side-head"><span>${t('Active now')}</span><span class="side-count">${active.length}</span></div>${active.map(sidebarSession).join('')}</div>` : ''}
      ${pinned.length ? `<div class="side-section"><div class="side-head"><span>${t('Pinned')}</span></div>${pinned.slice(0, 5).map(sidebarSession).join('')}</div>` : ''}
      <div class="side-section"><div class="side-head"><span>${t('Projects')}</span><a href="#/projects">${t('All')}</a></div>${projectGroups || `<div class="side-empty">${t('No projects discovered yet')}</div>`}</div>
      <div class="side-section"><div class="side-head"><span>${t('Recent')}</span>${has_more ? `<span class="side-count">${t('Latest')}</span>` : ''}</div>${recent.map(sidebarSession).join('') || `<div class="side-empty">${t('No sessions yet')}</div>`}</div>
      <div class="side-section"><div class="side-head"><span>${t('Hosts')}</span><a href="#/hosts">${t('Manage')}</a></div>${hostRows || `<div class="side-empty">${t('No hosts paired')}</div>`}</div>`;
    if (html !== lastSidebarHtml) {
      // A shell re-render can detach this box while the request is in flight.
      // Do not let the stale completion seed the new sidebar's cache.
      if (!box.isConnected) return;
      lastSidebarHtml = html;
      box.innerHTML = html;
    }
  } catch {
    if (box.isConnected && lastSidebarHtml !== 'error') {
      lastSidebarHtml = 'error';
      box.innerHTML = `<div class="side-empty">${t('Could not load workspace.')}</div>`;
    }
  }
}

export async function saveTheme(theme) {
  const saved = await api('/me/settings', { method: 'PUT', body: { theme } });
  state.settings = { ...state.settings, theme: saved.theme };
  window.NexusTheme?.apply(saved.theme);
  const button = document.getElementById('theme-toggle');
  if (button) {
    button.innerHTML = themeIcon();
    button.title = t('Theme: {name}', { name: t(saved.theme.charAt(0).toUpperCase() + saved.theme.slice(1)) });
  }
}

/** Load the user's hub-scoped preferences (theme, transcript detail, push). */
export async function loadUserTheme() {
  try {
    state.settings = await api('/me/settings');
    window.NexusTheme?.apply(state.settings.theme || 'system');
  } catch { /* keep the previous values */ }
}

export function setPage(title, sub = '', actions = '') {
  // Tabs and bookmarks must be distinguishable; WCAG 2.4.2 also expects the
  // document title to follow the route.
  document.title = title ? `${title} · ${state.hubName || 'AgentNexus'}` : (state.hubName || 'AgentNexus');
  document.getElementById('page-title').textContent = title;
  document.getElementById('page-sub').textContent = sub;
  document.getElementById('page-actions').innerHTML = actions;
  return document.getElementById('view');
}

let goPending = false;
let goTimer = null;

function openShortcutHelp() {
  const rows = [
    [t('Command palette'), 'Ctrl / ⌘ + K'],
    [t('This help'), '?'],
    [t('Go home'), 'g h'],
    [t('Go to projects'), 'g p'],
    [t('Go to sessions'), 'g s'],
    [t('Go to active runs'), 'g a'],
    [t('Go to usage'), 'g u'],
    [t('Go to fan-out'), 'g f'],
    [t('Go to hosts'), 'g o'],
    [t('Go to settings'), 'g ,'],
    [t('Switch tab'), 'Alt + 1…9'],
    [t('Close active tab'), 'Alt + W'],
    [t('Toggle details panel'), 'Ctrl / ⌘ + I'],
    [t('Send prompt'), 'Enter'],
    [t('New line in prompt'), 'Shift + Enter'],
    [t('Send without newline'), 'Ctrl / ⌘ + Enter'],
    [t('Allow approval'), 'a'],
    [t('Deny approval'), 'd'],
    [t('Interrupt current turn'), 'x'],
    [t('Close dialog or panel'), 'Escape'],
    [t('Resize split workspace'), t('Arrow keys on the divider')],
  ];
  modal(`<div class="split"><h2>${t('Keyboard shortcuts')}</h2><span class="muted small">${t('Press ? anywhere outside an input')}</span></div>
    <div class="shortcut-list">${rows.map(([label, key]) => `<div class="shortcut-row"><span>${esc(label)}</span><kbd>${esc(key)}</kbd></div>`).join('')}</div>
    <div class="modal-actions"><button class="btn ghost" type="button" data-close>${t('Close')}</button></div>`);
}

export function installGlobalUi() {
  if (state.uiInstalled) return;
  state.uiInstalled = true;
  loadTabs();
  // The split workspace embeds this client in iframes. Tabs live in
  // localStorage, so react to writes from another frame instead of leaving a
  // stale tab bar behind.
  window.addEventListener('storage', (event) => {
    if (event.key !== 'nexus-tabs') return;
    loadTabs();
    renderTabs();
  });
  document.addEventListener('keydown', (event) => {
    if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'k') {
      event.preventDefault();
      if (state.palette) closePalette(); else openPalette();
    }
    const target = event.target;
    const typing = target instanceof HTMLElement && (target.closest('input, textarea, select, [contenteditable="true"]'));
    if (event.key === 'Escape') {
      if (state.palette) closePalette();
      if (modalRoot.firstElementChild) { closeModal(); return; }
      const panel = document.getElementById('notif-panel');
      if (panel && !panel.hidden) {
        panel.hidden = true;
        document.getElementById('notif-toggle')?.focus();
      }
      document.getElementById('layout')?.classList.remove('mobile-sidebar-open');
      const chatPage = document.getElementById('chat-page');
      if (chatPage?.classList.contains('context-open')) {
        chatPage.classList.remove('context-open');
        storeSet('nexus-context-open', false);
      }
    }
    if (!typing && !event.ctrlKey && !event.metaKey && !event.altKey && event.key === '?') {
      event.preventDefault();
      openShortcutHelp();
    }
    if (!typing && (event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'i') {
      const chatPage = document.getElementById('chat-page');
      if (chatPage) {
        event.preventDefault();
        chatPage.classList.toggle('context-open');
        storeSet('nexus-context-open', chatPage.classList.contains('context-open'));
      }
    }
    if (!typing && event.altKey && /^[1-9]$/.test(event.key)) {
      const tab = state.openTabs[Number(event.key) - 1];
      if (tab) {
        event.preventDefault();
        location.hash = tab.href || (tab.kind === 'session' ? `#/sessions/${tab.id}` : `#/runs/${tab.id}`);
      }
    }
    if (!typing && event.altKey && event.key.toLowerCase() === 'w') {
      const active = state.openTabs.find((tab) => (tab.href || (tab.kind === 'session' ? `#/sessions/${tab.id}` : `#/runs/${tab.id}`)) === location.hash);
      if (active) {
        event.preventDefault();
        closeTab(active.key || active.id);
      }
    }
    if (!typing && !event.ctrlKey && !event.metaKey && !event.altKey) {
      if (event.key.toLowerCase() === 'g') {
        goPending = true;
        clearTimeout(goTimer);
        goTimer = setTimeout(() => { goPending = false; }, 1200);
        return;
      }
      if (goPending) {
        const routes = {
          h: '#/', p: '#/projects', s: '#/sessions', a: '#/runs', u: '#/usage',
          f: '#/fanout', o: '#/hosts', ',': '#/settings',
        };
        const href = routes[event.key.toLowerCase()];
        goPending = false;
        clearTimeout(goTimer);
        if (href) {
          event.preventDefault();
          location.hash = href;
        }
      }
    }
  });
  document.addEventListener('click', (event) => {
    const panel = document.getElementById('notif-panel');
    const toggle = document.getElementById('notif-toggle');
    if (panel && !panel.hidden && !panel.contains(event.target) && !toggle?.contains(event.target)) panel.hidden = true;
    document.querySelectorAll('details.action-menu[open]').forEach((menu) => {
      if (!menu.contains(event.target)) menu.removeAttribute('open');
    });
  });
  document.addEventListener('click', (event) => {
    const button = event.target.closest('.md-copy');
    if (!button) return;
    const code = button.closest('.md-code')?.querySelector('code');
    if (!code) return;
    copyText(code.textContent || '');
    button.textContent = t('Copied');
    setTimeout(() => { button.textContent = t('Copy'); }, 1400);
  });
  document.addEventListener('click', (event) => {
    const button = event.target.closest('[data-copy]');
    if (!button) return;
    copyText(button.dataset.copy || '');
  });
  document.addEventListener('click', (event) => {
    const modeButton = event.target.closest('[data-diff-mode]');
    if (modeButton) {
      applyDiffMode(modeButton.closest('.diff-panel'), modeButton.dataset.diffMode);
      return;
    }
    const jump = event.target.closest('[data-diff-jump]');
    if (!jump) return;
    const panel = jump.closest('.diff-panel');
    if (!panel) return;
    const target = [...panel.querySelectorAll('[data-diff-file]')].find((node) => node.dataset.diffFile === jump.dataset.diffJump);
    target?.scrollIntoView({ block: 'nearest', behavior: 'smooth' });
  });
  window.addEventListener('hashchange', renderTabs);
}
