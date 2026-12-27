import { h, toast, fmtBytes, fmtRate, fmtPct, fmtUptime, fmtTime, meter, setMeter, statusChip, level, localizeShortcuts } from './util.js';
import { TimeChart } from './chart.js';
import { SeriesPanel } from './series-chart.js';
import { initLogs, openLogs, onLogsSnapshot } from './logs.js';
import { initTerminals } from './terminal.js';
import { initDock, setDockServer, closeDockServer, openTerminalFor, openTaskFor, pasteToTerminal, dockTerminalCount } from './dock.js';
import { servicesTab } from './services.js';
import { filesTab } from './files.js';
import { networkTab, forwardContainer, containerTunnels, watchTunnels } from './network.js';
import { securityTab } from './security.js';
import { openRunMany } from './runmany.js';
import { cloneView, TAB_TITLE as CLONE_TITLE } from './clone.js';
import { initCloneJobs, setBadgeListener, runningSummary as cloneRunning } from './clone-progress.js';
import { openSnippets, snippetMenu } from './snippets.js';
import { openActivity } from './activity.js';
import { initUpdates } from './updates.js';
import { createTabManager, hashFor, BACKUP, CLONE } from './tabs.js';
import { openServerForm } from './server-form.js';
import { openInspect } from './inspect.js';
import { openMenu } from './context-menu.js';
import { containersPanel, hasIssue } from './containers-table.js';
import { containerMetricsTab } from './container-metrics.js';
import { openAlertSettings, setAlertSettingsHandler } from './alert-settings.js';
import { topProcessesPanel, maintenancePanel, dockerDiskPanel, diskExplorerPanel } from './server-extras.js';
import { systemCleanupPanel, containerLogsPanel } from './cleanup.js';
import { backupView, initBackupButton, backupNewJob, backupServersChanged, runningSummary, TAB_TITLE as BACKUP_TITLE } from './databases.js';
import { call, on, confirmDialog } from './bridge.js';
import { icon, setLabel } from './icons.js';
import { initPrefs, getPref, setPref, getJSONPref, setJSONPref } from './prefs.js';

const state = {
  servers: new Map(), // config (no secrets)
  snaps: new Map(), // latest metrics
  history: new Map(), // [{t, cpu, mem, rx, tx}]
  settings: null, // { notifications, alerts: { cpu, memory, disk, iowait, sustainMinutes } }
  containerHistory: new Map(), // serverId -> { t: [], cpu|mem|netRx|netTx|blkRead|blkWrite: Map(name -> values) }
};
const HISTORY_MAX = 360;
const view = document.getElementById('view');
const notifyToggle = document.getElementById('notify-toggle');
let tabs = null; // tab manager, created once the first data has arrived

// ---------------------------------------------------------------- Events from the Go backend

// Same shape as the Go monitor.Point history entries.
function pointOf(snap) {
  const h = snap.host;
  const c = h.cpuSplit;
  return {
    t: snap.updatedAt, cpu: h.cpu, mem: h.mem.pct, rx: h.net.rx, tx: h.net.tx,
    user: c?.user ?? null, system: c?.system ?? null, iowait: c?.iowait ?? null, steal: c?.steal ?? null,
    load1: h.load[0], load5: h.load[1], load15: h.load[2],
    memUsed: h.mem.used, memCache: h.mem.cache ?? 0, ioRead: h.ioRead, ioWrite: h.ioWrite,
    swapUsed: h.swap.used, swapIn: h.swapIn ?? null, swapOut: h.swapOut ?? null,
    psiCpu: h.psi?.cpu ?? null, psiMem: h.psi?.mem ?? null, psiMemFull: h.psi?.memFull ?? null, psiIo: h.psi?.io ?? null, psiIoFull: h.psi?.ioFull ?? null,
    ioUtil: h.ioUtil ?? null, ioAwait: h.ioAwait ?? null, tcpInUse: h.tcp?.inUse ?? null, tcpTimeWait: h.tcp?.timeWait ?? null,
  };
}

function onSnapshot(snap) {
  state.snaps.set(snap.id, snap);
  if (snap.status === 'online' && snap.host?.cpu != null) {
    const hist = state.history.get(snap.id) || [];
    if (!hist.length || hist.at(-1).t < snap.updatedAt) {
      hist.push(pointOf(snap));
      if (hist.length > HISTORY_MAX) hist.splice(0, hist.length - HISTORY_MAX);
    }
    state.history.set(snap.id, hist);
  }
  pushContainerHistory(snap);
  onLogsSnapshot(snap);
  // Only the visible tab renders; hidden tabs catch up when shown.
  tabs?.notify(snap.id);
  document.dispatchEvent(new CustomEvent('server:snapshot', { detail: snap.id }));
}

// Per-container CPU/RAM over time; every series array stays aligned with `t` (null = no sample).
// Container metric -> snapshot field. Every series array stays aligned with `t` (null = no sample).
const CONTAINER_METRICS = [['cpu', 'cpu'], ['mem', 'memUsed'], ['netRx', 'netRx'], ['netTx', 'netTx'], ['blkRead', 'blkRead'], ['blkWrite', 'blkWrite'],
  ['memLimit', 'memLimitPct'], ['throttled', 'throttled']];
const emptyContainerHistory = () => ({ t: [], ...Object.fromEntries(CONTAINER_METRICS.map(([k]) => [k, new Map()])) });

// Docker reports container CPU in % of ONE core (a busy container on 16 cores reads up to 1600%).
// The app shows it as % of the whole server, on the same 0–100 scale as the server CPU.
const cpuOfServer = (pctOfCore, cores) => (pctOfCore == null || !cores ? pctOfCore : pctOfCore / cores);

function pushContainerHistory(snap) {
  if (snap.status !== 'online' || !snap.docker?.containers) return;
  let ch = state.containerHistory.get(snap.id);
  if (!ch) {
    ch = emptyContainerHistory();
    state.containerHistory.set(snap.id, ch);
  }
  if (ch.t.length && ch.t.at(-1) >= snap.updatedAt) return;
  const n = ch.t.length;
  ch.t.push(snap.updatedAt);
  for (const [k] of CONTAINER_METRICS) for (const arr of ch[k].values()) arr.push(null);
  for (const c of snap.docker.containers) {
    for (const [k, field] of CONTAINER_METRICS) {
      const v = k === 'cpu' ? cpuOfServer(c[field], snap.host?.cores) : c[field];
      if (v == null) continue;
      let arr = ch[k].get(c.name);
      if (!arr) {
        arr = new Array(n + 1).fill(null);
        ch[k].set(c.name, arr);
      }
      arr[n] = v;
    }
  }
  if (ch.t.length > HISTORY_MAX) {
    const drop = ch.t.length - HISTORY_MAX;
    ch.t.splice(0, drop);
    for (const [k] of CONTAINER_METRICS) {
      for (const [name, arr] of ch[k]) {
        arr.splice(0, drop);
        if (arr.every((v) => v == null)) ch[k].delete(name);
      }
    }
  }
}

const fmtMem = (v) => fmtBytes(v).replace('.0 ', ' ');

// Tells the backend which servers to connect: the ones with an open tab (calls may overtake each other, hence the number).
let openSeq = 0;
function setOpenServers(ids) {
  openSeq = Math.max(openSeq + 1, Date.now());
  call('SetOpenServers', openSeq, ids).catch((e) => toast(e.message, true));
}

async function boot() {
  const data = await call('Init');
  state.servers = new Map(data.servers.map((s) => [s.id, s]));
  state.snaps = new Map(data.snapshots.map((s) => [s.id, s]));
  state.history = new Map(Object.entries(data.history || {}));
  state.settings = data.settings;
  initPrefs(data.settings.ui);
  // The saved setting (settings.json) is the source of truth; the page's local copy only avoids a flash.
  // An old "system" setting is saved once as the theme Windows uses now, so the title bar matches it too.
  const savedTheme = data.settings.theme;
  if (savedTheme !== 'light' && savedTheme !== 'dark') applyTheme(explicitTheme(savedTheme), true);
  else if (savedTheme !== currentTheme()) applyTheme(savedTheme, false);
  notifyToggle.checked = data.settings.notifications;
  notifyToggle.parentElement.dataset.tip = notifyToggle.checked ? 'Desktop notifications: on' : 'Desktop notifications: off';
  initUpdates(state.settings, document.getElementById('version-btn'));

  tabs = createTabManager({
    strip: document.getElementById('tabs'),
    host: view,
    create: (key, root) => (key === 'overview' ? overviewView(root)
      : key === BACKUP ? backupView(root, { getServers: () => state.servers, getSnaps: () => state.snaps })
        : key === CLONE ? cloneView(root, cloneCtx())
        : detailView(key, root)),
    describe: describeTab,
    onActivate: (key) => setDockServer(key === BACKUP || key === CLONE ? 'overview' : key),
    onClose: (key) => closeDockServer(key),
    onServers: setOpenServers,
    busy: (key) => dockTerminalCount(key) > 0,
    confirmClose: async (key) => {
      const n = dockTerminalCount(key);
      if (!n) return true;
      return confirmDialog(`Close the tab of ${state.servers.get(key)?.name || 'this server'}?\n\n${n} open terminal${n > 1 ? 's' : ''} will be closed.`, 'Close tab');
    },
  });
  // Every start begins with the Overview only; server tabs from the last session are not restored.
  try { localStorage.removeItem('openTabs'); } catch {}
  if (location.hash !== '#/') history.replaceState(null, '', '#/');
  setOpenServers([]); // the page may have been reloaded with tabs open
  tabs.activate('overview');

  on('snapshot', onSnapshot);
  on('servers', (list) => {
    state.servers = new Map(list.map((s) => [s.id, s]));
    tabs.serversChanged((id) => state.servers.has(id));
    backupServersChanged();
  });
  on('removed', (id) => {
    state.snaps.delete(id);
    state.history.delete(id);
    state.containerHistory.delete(id);
    tabs.close(id);
  });
  on('container-events', (sid) => tabs.notifyEvents(sid));
  on('alert', (a) => toast(`${a.title}: ${a.body}`, a.level === 'critical'));
}

// ---------------------------------------------------------------- Routing: the hash selects the tab
function keyFromHash() {
  if (location.hash === '#/backup') return BACKUP;
  if (location.hash === '#/clone') return CLONE;
  const m =/^#\/server\/([\w-]+)/.exec(location.hash);
  return m && state.servers.has(m[1]) ? m[1] : 'overview';
}
window.addEventListener('hashchange', () => tabs?.activate(keyFromHash()));

// What the tab strip shows for a tab: status dot, name and a count of problems.
function describeTab(key) {
  if (key === 'overview') {
    const down = [...state.servers.keys()].filter((id) => state.snaps.get(id)?.status === 'offline').length;
    return { title: 'Overview', icon: 'home', badge: down ? `${down} offline` : '', badgeTitle: `${down} server${down > 1 ? 's' : ''} unreachable` };
  }
  if (key === CLONE) {
    const r = cloneRunning();
    return { title: 'Clone', icon: 'copy', dot: r ? 'good' : '', badge: r ? `${Math.floor(r.percent)}%` : '', badgeTone: 'info', badgeTitle: r ? `${r.count} clone${r.count > 1 ? 's' : ''} running` : '', tooltip: CLONE_TITLE };
  }
  if (key === BACKUP) {
    const r = runningSummary();
    return { title: 'Postgres Backup', icon: 'disk', dot: r ? 'good' : '', badge: r ? `${r.percent.toFixed(0)}%` : '', badgeTone: 'info', badgeTitle: r ? `${r.count} job${r.count > 1 ? 's' : ''} running` : '', tooltip: 'Back up, restore and copy PostgreSQL databases' };
  }
  const cfg = state.servers.get(key);
  const snap = state.snaps.get(key) || {};
  const issues = (snap.status === 'online' ? snap.alerts?.length || 0 : 0) + (snap.docker?.containers || []).filter(hasIssue).length;
  return {
    title: cfg?.name || key,
    dot: snap.status === 'online' ? 'good' : snap.status === 'offline' ? 'critical' : snap.status === 'rebooting' ? 'warning' : '',
    badge: issues ? `${issues} issue${issues > 1 ? 's' : ''}` : '',
    badgeTitle: `${issues} alert${issues > 1 ? 's' : ''} or container issue${issues > 1 ? 's' : ''}`,
    tooltip: [cfg?.name, snap.host?.hostname !== cfg?.name && snap.host?.hostname, `${cfg?.username}@${cfg?.host}`, snap.status === 'idle' ? 'not connected' : snap.status || 'connecting'].filter(Boolean).join(' · '),
  };
}

const groupsList = () => [...new Set([...state.servers.values()].map((s) => s.group).filter(Boolean))].sort();
const diskRoot = (host) => host?.disks?.find((d) => d.mount === '/') || host?.disks?.[0];

async function toggleAlwaysMonitor(id) {
  const s = state.servers.get(id);
  if (!s) return;
  try {
    await call('SetAlwaysMonitor', id, !s.alwaysMonitor);
    toast(s.alwaysMonitor ? `${s.name} now connects only when you open it` : `${s.name} is always monitored, with alerts`);
  } catch (e) {
    toast(e.message, true);
  }
}
const alwaysMonitorItem = (id) => (state.servers.get(id)?.alwaysMonitor
  ? { label: 'Stop always monitoring', icon: 'eye', title: 'Connect only when the server is opened', action: () => toggleAlwaysMonitor(id) }
  : { label: 'Always monitor', icon: 'eye', title: 'Connect when the app starts and send alerts even while the tab is closed', action: () => toggleAlwaysMonitor(id) });

async function removeServer(id) {
  const s = state.servers.get(id);
  if (!s || !(await confirmDialog(`Remove "${s.name}" from the dashboard?\n\nOnly the entry in this app is removed: the server itself, its containers and data are not touched.`, 'Remove server'))) return false;
  try {
    await call('DeleteServer', id);
    toast(`Removed ${s.name}`);
    return true;
  } catch (e) {
    toast(e.message, true);
    return false;
  }
}

// Reboots a server after confirmation. The monitor shows it as "Rebooting…" and notifies when it is back.
async function rebootServer(id) {
  const s = state.servers.get(id);
  const snap = state.snaps.get(id);
  if (!s) return;
  if (snap?.status === 'rebooting') {
    toast(`${s.name} is already rebooting`);
    return;
  }
  const running = (snap?.docker?.containers || []).filter((c) => c.state === 'running').length;
  const lines = [`Reboot "${s.name}" (${s.username}@${s.host})?`, 'Terminals and log streams on this server will disconnect.'];
  if (running) lines.push(`${running} running container${running > 1 ? 's' : ''} will stop; only those with a restart policy start again on their own.`);
  if (!(await confirmDialog(lines.join('\n\n'), 'Reboot server'))) return;
  try {
    await call('RebootServer', id);
    toast(`Rebooting ${s.name}… you will be notified when it is back`);
  } catch (e) {
    toast(`Could not reboot ${s.name}: ${e.message}`, true);
  }
}

// ---------------------------------------------------------------- Overview
// Three views of the same servers: compact cards, a dense sortable list, or a host map. All can be grouped, sorted
// (problems first by default) and filtered with the stat tiles. The choices are remembered.
const OV_KEY = 'overviewPrefs';
function loadOvPrefs() {
  const def = { view: 'cards', sort: 'issues', group: true, filter: 'all', fill: 'cpu' };
  return { ...def, ...getJSONPref(OV_KEY) };
}

// Everything that needs attention on a server, most serious first: { level, text, title }.
function serverIssues(snap) {
  const out = [];
  if (!snap) return out;
  if (snap.status === 'offline') out.push({ level: 'critical', text: 'Unreachable', title: snap.error || '', weight: 1000 }); // always first
  if (snap.status === 'rebooting') out.push({ level: 'warning', text: 'Rebooting…', title: '' });
  if (snap.status === 'online') {
    for (const a of snap.alerts || []) out.push({ level: 'critical', text: a.title, title: `${a.title} · ${a.detail}` });
  }
  const bad = (snap.docker?.containers || []).filter(hasIssue);
  if (bad.length) out.push({ level: 'critical', text: `${bad.length} container issue${bad.length > 1 ? 's' : ''}`, title: bad.map((c) => c.name).join('\n') });
  const m = snap.maintenance;
  if (m) {
    const daysOf = (c) => Math.floor((c.notAfter - Date.now()) / 86400e3);
    const expired = (m.certs || []).filter((c) => daysOf(c) < 0);
    const expiring = (m.certs || []).filter((c) => daysOf(c) >= 0 && daysOf(c) <= 14);
    const names = (list) => list.map((c) => `${c.subject || c.path} (${daysOf(c) < 0 ? 'expired' : `${daysOf(c)} d left`})`).join('\n');
    if (expired.length) out.push({ level: 'critical', text: expired.length > 1 ? `${expired.length} certificates expired` : 'Certificate expired', title: names(expired) });
    if (expiring.length) {
      const soonest = Math.min(...expiring.map(daysOf));
      out.push({ level: 'critical', text: expiring.length > 1 ? `${expiring.length} certificates expire soon` : `Certificate expires in ${soonest} d`, title: names(expiring) });
    }
    if (m.rebootRequired) out.push({ level: 'warning', text: 'Reboot required', title: m.rebootReason || '' });
    if (m.securityUpdates) out.push({ level: 'warning', text: `${m.securityUpdates} security update${m.securityUpdates > 1 ? 's' : ''}`, title: '' });
    else if (m.updates) out.push({ level: 'neutral', text: `${m.updates} update${m.updates > 1 ? 's' : ''}`, title: '' });
  }
  return out;
}
const ISSUE_WEIGHT = { critical: 100, warning: 10, neutral: 1 };
const issueScore = (snap) => serverIssues(snap).reduce((a, i) => a + (i.weight || ISSUE_WEIGHT[i.level]), 0);
const hasProblem = (snap) => serverIssues(snap).some((i) => i.level !== 'neutral');

// Up to `max` chips, then "+N" with the rest in its tooltip.
function issueChips(issues, max) {
  const shown = issues.slice(0, max).map((i) => h('span', { class: `chip ${i.level === 'neutral' ? '' : i.level}`, title: i.title }, i.text));
  if (issues.length > max) {
    const rest = issues.slice(max);
    shown.push(h('span', { class: 'chip more', title: rest.map((i) => i.text).join('\n') }, `+${rest.length}`));
  }
  return shown;
}

// The machine's own hostname, shown next to the name given in the app (unless they are the same).
function hostLabel(cfg, host) {
  const hn = host?.hostname;
  return hn && hn !== cfg.name && hn !== cfg.host ? h('span', { class: 'host-name' }, hn) : '';
}

// "deploy@10.0.0.5 · Ubuntu 22.04" — without repeating the address when the name already is the address.
function serverSub(cfg, host) {
  const who = cfg.name === cfg.host ? cfg.username : `${cfg.username}@${cfg.host}`;
  return [who, host?.os].filter(Boolean).join(' · ');
}

// Open / open in a new tab / context menu, shared by cards and list rows.
function wireServerOpen(el, id) {
  el.addEventListener('click', (e) => {
    if (e.target.closest('.no-open')) return;
    if (e.ctrlKey || e.metaKey || e.shiftKey) {
      e.preventDefault();
      tabs.open(id);
    } else if (el.tagName !== 'A') {
      location.hash = hashFor(id);
    }
  });
  el.addEventListener('keydown', (e) => { if (e.key === 'Enter' && el.tagName !== 'A') location.hash = hashFor(id); });
  el.addEventListener('mousedown', (e) => { if (e.button === 1) e.preventDefault(); });
  el.addEventListener('auxclick', (e) => {
    if (e.button === 1) {
      e.preventDefault();
      tabs.open(id);
    }
  });
  el.addEventListener('contextmenu', (e) => openMenu(e, el, serverMenu(id)));
}
const serverMenu = (id) => [
  ...(state.snaps.get(id)?.status === 'offline'
    ? [{ label: 'Reconnect now', icon: 'refresh', title: 'Connect again without waiting for the next retry', action: () => call('Reconnect', id) }, { sep: true }]
    : []),
  { label: 'Open', icon: 'arrowRight', action: () => { location.hash = hashFor(id); } },
  { label: 'Open in new tab', icon: 'forward', action: () => tabs.open(id) },
  alwaysMonitorItem(id),
  { label: 'Edit connection…', icon: 'edit', action: () => openServerForm(state.servers.get(id), groupsList(), [...state.servers.values()]) },
  { sep: true },
  { label: 'Reboot server…', icon: 'power', danger: true, disabled: state.snaps.get(id)?.status !== 'online', action: () => rebootServer(id) },
  { label: 'Remove from dashboard…', icon: 'trash', danger: true, action: () => removeServer(id) },
];

// No metrics yet: the first collection is still running. Shown as placeholder bars, not as dashes or "No issues".
const isLoading = (snap) => !snap.host && (!snap.status || snap.status === 'connecting');
// Not monitored now: the app connects when the server is opened.
const isIdle = (snap) => snap.status === 'idle';
const IDLE_TEXT = 'Open to connect';
const watchMark = (cfg) => (cfg.alwaysMonitor ? h('span', { class: 'watch-mark', title: 'Always monitored', 'aria-label': 'Always monitored' }, icon('eye')) : '');
const sk = (cls = '') => h('span', { class: `sk ${cls}`, 'aria-hidden': 'true' });

function serverCard(id) {
  const name = h('div', { class: 'card-title' });
  const sub = h('div', { class: 'card-sub' });
  const chipSlot = h('span', { class: 'chips' });
  const issuesRow = h('div', { class: 'card-chips one-line' });
  const cpuVal = h('span', { class: 'num' });
  const cpuLbl = h('span');
  const memVal = h('span', { class: 'num' });
  const diskVal = h('span', { class: 'num' });
  const diskLbl = h('span');
  const cpuM = meter(0);
  const memM = meter(0);
  const diskM = meter(0);
  const foot = h('div', { class: 'card-foot' });
  const el = h('a', { class: 'card compact', href: `#/server/${id}` },
    h('div', { class: 'card-head' }, h('div', { style: 'min-width:0' }, name, sub), chipSlot),
    issuesRow,
    h('div', {}, h('div', { class: 'meter-row' }, cpuLbl, cpuVal), cpuM),
    h('div', {}, h('div', { class: 'meter-row' }, h('span', {}, 'RAM'), memVal), memM),
    h('div', {}, h('div', { class: 'meter-row' }, diskLbl, diskVal), diskM),
    foot,
  );
  const update = () => {
    const cfg = state.servers.get(id);
    const snap = state.snaps.get(id) || { status: 'connecting' };
    const host = snap.host;
    const loading = isLoading(snap);
    el.classList.toggle('offline', snap.status === 'offline' || snap.status === 'rebooting');
    el.classList.toggle('is-loading', loading);
    el.classList.toggle('idle', isIdle(snap));
    name.replaceChildren(cfg.name, hostLabel(cfg, host), watchMark(cfg));
    name.title = host?.hostname && host.hostname !== cfg.name ? `${cfg.name} · ${host.hostname}` : cfg.name;
    sub.textContent = serverSub(cfg, host);
    sub.title = `${cfg.username}@${cfg.host}:${cfg.port}${host?.os ? ` · ${host.os}` : ''}`;
    chipSlot.replaceChildren(statusChip(snap.status));
    const issues = serverIssues(snap);
    issuesRow.replaceChildren(...(loading ? [sk('sk-wide')] : isIdle(snap) ? [h('span', { class: 'muted small' }, IDLE_TEXT)] : issues.length ? issueChips(issues, 2) : [h('span', { class: 'muted ok-line' }, '✓ No issues')]));
    cpuLbl.textContent = host ? `CPU · ${host.cores} cores` : 'CPU';
    cpuVal.textContent = fmtPct(host?.cpu);
    setMeter(cpuM, host?.cpu);
    memVal.textContent = host ? `${fmtBytes(host.mem.used)} / ${fmtBytes(host.mem.total)}` : '–';
    setMeter(memM, host?.mem.pct);
    const disk = fullestDisk(host);
    diskLbl.textContent = disk ? `Disk ${disk.mount}` : 'Disk';
    diskVal.textContent = disk ? `${fmtBytes(disk.used)} / ${fmtBytes(disk.size)}` : '–';
    setMeter(diskM, disk?.pct);
    const d = snap.docker;
    foot.replaceChildren(
      h('span', {}, 'Load ', h('b', { class: `num ${host && host.load[0] > host.cores ? 'warn-text' : ''}` }, host ? host.load.map((v) => v.toFixed(2)).join(' ') : '–')),
      h('span', {}, 'Up ', h('b', {}, fmtUptime(host?.uptime))),
      h('span', {}, 'Containers ', h('b', { class: 'num' }, d ? (d.available ? `${d.running}/${d.total}` : 'error') : '–')),
    );
  };
  wireServerOpen(el, id);
  return { el, update };
}

// The fullest disk is the one that matters (falls back to /).
const fullestDisk = (host) => host?.disks?.reduce((a, b) => (b.pct > a.pct ? b : a), host.disks[0]) || diskRoot(host);

function miniMeter(pct) {
  const m = meter(pct);
  m.classList.add('cell-meter');
  return m;
}

function serverRow(id) {
  const tr = h('tr', { class: 'srv-row', tabindex: '0' });
  const more = h('button', { type: 'button', class: 'btn sm act act-inspect no-open', title: 'Actions', 'aria-label': 'Server actions' }, icon('more'));
  more.addEventListener('click', (e) => { e.preventDefault(); openMenu(e, more, serverMenu(id)); });
  const update = () => {
    const cfg = state.servers.get(id);
    const snap = state.snaps.get(id) || { status: 'connecting' };
    const host = snap.host;
    const d = snap.docker;
    const disk = fullestDisk(host);
    const issues = serverIssues(snap);
    const loading = isLoading(snap);
    tr.classList.toggle('offline', snap.status === 'offline' || snap.status === 'rebooting');
    tr.classList.toggle('row-issue', issues.some((i) => i.level === 'critical'));
    tr.classList.toggle('is-loading', loading);
    tr.classList.toggle('idle', isIdle(snap));
    const pctCell = (pct, label, title) => (loading ? h('td', { class: 'num' }, sk(), sk('sk-sm'))
      : h('td', { class: 'num', title }, h('div', { class: 'cell-pct' }, h('span', {}, fmtPct(pct, 0)), miniMeter(pct)), label ? h('div', { class: 'muted small' }, label) : ''));
    const skCell = (td) => (loading ? h('td', { class: 'num' }, sk('sk-short')) : td);
    const badContainers = (d?.containers || []).filter(hasIssue).length;
    tr.replaceChildren(
      h('td', {}, statusChip(snap.status)),
      h('td', { class: 'srv-name' }, h('div', { class: 'srv-title', title: host?.hostname || '' }, cfg.name, hostLabel(cfg, host), watchMark(cfg)), h('div', { class: 'muted small srv-sub', title: `${cfg.username}@${cfg.host}:${cfg.port}` }, serverSub(cfg, host))),
      pctCell(host?.cpu, host ? `${host.cores} cores` : '', 'CPU'),
      pctCell(host?.mem.pct, host ? `${fmtBytes(host.mem.used, 0)} / ${fmtBytes(host.mem.total, 0)}` : '', 'RAM'),
      pctCell(disk?.pct, disk ? `${disk.mount} · ${fmtBytes(disk.size, 0)}` : '', 'Fullest disk'),
      skCell(h('td', { class: `num ${host && host.load[0] > host.cores ? 'warn-text' : ''}`, title: host ? `Load 1 / 5 / 15 min · ${host.cores} cores` : '' }, host ? host.load[0].toFixed(2) : '–')),
      skCell(h('td', { class: 'num' }, fmtUptime(host?.uptime))),
      skCell(h('td', { class: 'num' }, d ? (d.available ? `${d.running}/${d.total}` : h('span', { class: 'chip critical' }, 'error')) : '–',
        badContainers ? h('div', { class: 'small crit-text' }, `${badContainers} with issues`) : '')),
      h('td', { class: 'srv-issues' }, h('div', { class: 'card-chips one-line' }, ...(issues.length ? issueChips(issues, 3) : [h('span', { class: 'muted' }, '–')]))),
      h('td', {}, more),
    );
  };
  wireServerOpen(tr, id);
  return { el: tr, update };
}

// ---------------------------------------------------------------- Host map
// Datadog-style host map: one tile per server, filled by a metric from green (idle) to red (full).
// The value is written on the tile, so the colour is never the only cue; hover for details, click to open.
const MAP_FILLS = {
  cpu: { label: 'CPU', value: (host) => host?.cpu, text: (v) => `${Math.round(v)}%` },
  mem: { label: 'RAM', value: (host) => host?.mem.pct, text: (v) => `${Math.round(v)}%` },
  disk: { label: 'Fullest disk', value: (host) => fullestDisk(host)?.pct, text: (v) => `${Math.round(v)}%` },
  // Load per core: 1.0 (every core busy) is the red end of the scale.
  load: { label: 'Load per core', value: (host) => (host?.cores ? (host.load[0] / host.cores) * 100 : null), text: (v) => (v / 100).toFixed(2) },
};
// Scale stops: value (0–100) -> RGB, green -> lime -> yellow -> orange -> red.
const MAP_STOPS = [[0, [46, 179, 112]], [50, [150, 196, 62]], [70, [240, 191, 44]], [85, [240, 132, 36]], [100, [224, 57, 62]]];
function mapColor(v) {
  const x = Math.max(0, Math.min(100, v));
  let i = 1;
  while (i < MAP_STOPS.length - 1 && x > MAP_STOPS[i][0]) i++;
  const [a, ca] = MAP_STOPS[i - 1];
  const [b, cb] = MAP_STOPS[i];
  const t = (x - a) / (b - a);
  const c = ca.map((u, k) => Math.round(u + (cb[k] - u) * t));
  const light = (0.2126 * c[0] + 0.7152 * c[1] + 0.0722 * c[2]) / 255 > 0.5; // dark text on the light end of the scale
  return { bg: `rgb(${c.join(',')})`, ink: light ? '#1d1b2c' : '#ffffff' };
}
const MAP_GRADIENT = `linear-gradient(90deg, ${MAP_STOPS.map(([p, c]) => `rgb(${c.join(',')}) ${p}%`).join(', ')})`;

// One floating details card shared by the tiles of a map.
function mapTooltip() {
  const el = h('div', { class: 'tooltip hm-tip', hidden: true, role: 'tooltip' });
  document.body.append(el);
  const tip = {
    owner: null,
    show(tile, info, fillKey) {
      if (!info) return;
      tip.owner = tile;
      const { cfg, snap, issues } = info;
      const host = snap.host;
      const disk = fullestDisk(host);
      const d = snap.docker;
      const row = (key, label, value) => [h('dt', {}, label), h('dd', { class: key === fillKey ? 'on' : '' }, value)];
      el.replaceChildren(
        h('div', { class: 'hm-tip-head' }, statusChip(snap.status), h('span', { class: 'hm-tip-name' }, cfg.name)),
        h('div', { class: 'muted small hm-tip-sub' }, [host?.hostname, `${cfg.username}@${cfg.host}`].filter(Boolean).join(' · ')),
        host ? h('dl', { class: 'kv-grid' },
          ...row('cpu', 'CPU', `${fmtPct(host.cpu)} · ${host.cores} cores`),
          ...row('mem', 'RAM', `${fmtPct(host.mem.pct)} · ${fmtBytes(host.mem.used)} / ${fmtBytes(host.mem.total)}`),
          ...row('disk', `Disk ${disk?.mount || ''}`, disk ? `${fmtPct(disk.pct)} · ${fmtBytes(disk.used)} / ${fmtBytes(disk.size)}` : '–'),
          ...row('load', 'Load', `${host.load.map((v) => v.toFixed(2)).join(' ')}`),
          ...row('', 'Containers', d ? (d.available ? `${d.running} / ${d.total} running` : 'error') : '–'),
          ...row('', 'Up', fmtUptime(host.uptime))) : (snap.error ? h('div', { class: 'small crit-text hm-tip-err' }, snap.error) : ''),
        isLoading(snap) ? h('div', { class: 'muted small' }, 'Collecting the first metrics…')
          : isIdle(snap) ? h('div', { class: 'muted small' }, IDLE_TEXT)
          : issues.length ? h('div', { class: 'card-chips' }, ...issueChips(issues, 4)) : h('div', { class: 'ok-line hm-tip-ok' }, '✓ No issues'),
      );
      el.hidden = false;
      // Beside the tile, flipped to the other side or above when it would leave the window.
      const r = tile.getBoundingClientRect();
      const w = el.offsetWidth;
      const ht = el.offsetHeight;
      let x = r.right + 10;
      if (x + w > window.innerWidth - 8) x = r.left - w - 10;
      if (x < 8) x = Math.max(8, Math.min(r.left, window.innerWidth - w - 8));
      let y = Math.min(r.top, window.innerHeight - ht - 8);
      if (y < 8) y = 8;
      el.style.left = `${x}px`;
      el.style.top = `${y}px`;
    },
    hide(tile) {
      if (tile && tip.owner !== tile) return;
      tip.owner = null;
      el.hidden = true;
    },
    destroy() {
      window.removeEventListener('scroll', onScroll);
      el.remove();
    },
  };
  // The card is placed once: scrolling would leave it behind, so it goes away.
  const onScroll = () => tip.hide();
  window.addEventListener('scroll', onScroll, { passive: true });
  return tip;
}

function serverTile(id, getFill, tip) {
  const nameEl = h('span', { class: 'hm-name' });
  const valEl = h('span', { class: 'hm-val num' });
  const flag = h('i', { class: 'hm-flag', hidden: true });
  const el = h('div', { class: 'hm-tile', role: 'link', tabindex: '0' }, flag, nameEl, valEl);
  let info = null;
  const update = () => {
    const cfg = state.servers.get(id);
    const snap = state.snaps.get(id) || { status: 'connecting' };
    const fillKey = getFill();
    const fill = MAP_FILLS[fillKey] || MAP_FILLS.cpu;
    const v = snap.status === 'online' ? fill.value(snap.host) : null;
    const issues = serverIssues(snap);
    nameEl.textContent = cfg.name;
    valEl.textContent = v != null ? fill.text(v) : snap.status === 'online' ? '–' : snap.status === 'offline' ? 'Offline' : isIdle(snap) ? 'Not connected' : `${snap.status[0].toUpperCase()}${snap.status.slice(1)}…`;
    el.classList.toggle('nodata', v == null);
    el.classList.toggle('offline', snap.status === 'offline');
    el.classList.toggle('is-loading', isLoading(snap));
    if (v == null) {
      el.style.removeProperty('--hm-bg');
      el.style.removeProperty('--hm-ink');
    } else {
      const c = mapColor(v);
      el.style.setProperty('--hm-bg', c.bg);
      el.style.setProperty('--hm-ink', c.ink);
    }
    // A dot in the corner when something needs attention (offline tiles say so already).
    const worst = issues.some((i) => i.level === 'critical') ? 'critical' : issues.some((i) => i.level === 'warning') ? 'warning' : '';
    flag.hidden = !worst || snap.status === 'offline';
    flag.className = `hm-flag ${worst}`;
    el.setAttribute('aria-label', `${cfg.name}: ${fill.label} ${valEl.textContent}${issues.length ? `, ${issues.length} issue${issues.length > 1 ? 's' : ''}` : ''}`);
    info = { cfg, snap, issues };
    if (tip.owner === el) tip.show(el, info, fillKey);
  };
  const show = () => tip.show(el, info, getFill());
  el.addEventListener('mouseenter', show);
  el.addEventListener('focus', show);
  el.addEventListener('mouseleave', () => tip.hide(el));
  el.addEventListener('blur', () => tip.hide(el));
  el.addEventListener('click', () => tip.hide());
  wireServerOpen(el, id);
  return { el, update };
}

const ONBOARD_ART = `<svg viewBox="0 0 240 110" width="240" height="110">
  <rect class="bg" x="12" y="18" width="84" height="58" rx="6"/>
  <polyline class="a" points="24,62 38,52 50,56 62,40 74,46 86,32"/>
  <path d="M46 76v10M34 86h36"/>
  <path class="a dash" d="M104 47h32"/>
  <rect class="bg" x="144" y="12" width="84" height="24" rx="4"/><circle class="dot" cx="157" cy="24" r="3.5"/><path d="M170 24h44"/>
  <rect class="bg" x="144" y="42" width="84" height="24" rx="4"/><circle class="dot" cx="157" cy="54" r="3.5"/><path d="M170 54h32"/>
  <rect class="bg" x="144" y="72" width="84" height="24" rx="4"/><circle class="dot" cx="157" cy="84" r="3.5"/><path d="M170 84h38"/>
</svg>`;

const OV_SORTS = {
  issues: (a, b) => issueScore(state.snaps.get(b.id)) - issueScore(state.snaps.get(a.id)),
  name: () => 0,
  cpu: (a, b) => (state.snaps.get(b.id)?.host?.cpu ?? -1) - (state.snaps.get(a.id)?.host?.cpu ?? -1),
  mem: (a, b) => (state.snaps.get(b.id)?.host?.mem.pct ?? -1) - (state.snaps.get(a.id)?.host?.mem.pct ?? -1),
  disk: (a, b) => (fullestDisk(state.snaps.get(b.id)?.host)?.pct ?? -1) - (fullestDisk(state.snaps.get(a.id)?.host)?.pct ?? -1),
  load: (a, b) => {
    const r = (id) => { const h2 = state.snaps.get(id)?.host; return h2 ? h2.load[0] / h2.cores : -1; };
    return r(b.id) - r(a.id);
  },
};
const OV_FILTERS = {
  all: () => true,
  online: (s) => s?.status === 'online',
  offline: (s) => s?.status === 'offline',
  idle: (s) => s?.status === 'idle',
  issues: (s) => hasProblem(s),
  reboot: (s) => !!s?.maintenance?.rebootRequired,
};

function overviewView(root) {
  const prefs = loadOvPrefs();
  const save = () => setJSONPref(OV_KEY, prefs);
  const search = h('input', { type: 'search', placeholder: 'Search server, IP, group…', 'aria-label': 'Search servers' });
  const statsEl = h('div', { class: 'stats ov-stats' });
  const list = h('div');
  const cards = new Map();
  const rows = new Map();
  const tiles = new Map();
  const tip = mapTooltip();
  const views = () => (prefs.view === 'list' ? rows : prefs.view === 'map' ? tiles : cards);

  const viewBtns = [['cards', 'Cards', 'grid'], ['list', 'List', 'logs'], ['map', 'Host map', 'hexagon']].map(([k, label, ic]) => h('button', {
    type: 'button', class: 'tab', 'data-view': k, onclick: () => { prefs.view = k; save(); build(); },
  }, icon(ic), label));
  // Host map: the metric the tiles are filled by.
  const fillSel = h('select', { 'aria-label': 'Fill the host map by' },
    ...Object.entries(MAP_FILLS).map(([v, f]) => h('option', { value: v }, `Fill: ${f.label}`)));
  if (!MAP_FILLS[prefs.fill]) prefs.fill = 'cpu';
  fillSel.value = prefs.fill;
  fillSel.addEventListener('change', () => { prefs.fill = fillSel.value; save(); build(); });
  const sortSel = h('select', { 'aria-label': 'Sort servers' },
    ...[['issues', 'Problems first'], ['name', 'Name'], ['cpu', 'CPU'], ['mem', 'RAM'], ['disk', 'Disk'], ['load', 'Load']].map(([v, l]) => h('option', { value: v }, `Sort: ${l}`)));
  sortSel.value = prefs.sort;
  sortSel.addEventListener('change', () => { prefs.sort = sortSel.value; save(); build(); });
  const groupBox = h('input', { type: 'checkbox', checked: prefs.group });
  groupBox.addEventListener('change', () => { prefs.group = groupBox.checked; save(); build(); });
  const addBtn = h('button', { class: 'btn primary', onclick: () => openServerForm(null, groupsList(), [...state.servers.values()]) }, icon('plus'), 'Add server');
  const exportBtn = h('button', { class: 'btn act act-logs', title: 'Save the server list and snippets to a file (no passwords or keys)', onclick: exportServers }, icon('exportIcon'), 'Export');
  const importBtn = h('button', { class: 'btn act act-logs', title: 'Add servers from an export file', onclick: importServers }, icon('importIcon'), 'Import');
  const toolbar = h('div', { class: 'toolbar' }, search,
      h('div', { class: 'tabs', role: 'group', 'aria-label': 'View' }, viewBtns),
      fillSel,
      sortSel,
      h('label', { class: 'check' }, groupBox, 'Group by group'),
      h('span', { class: 'spacer' }), exportBtn, importBtn, addBtn);
  root.replaceChildren(statsEl, toolbar, list);

  // Stat tiles double as filters (click again to show all).
  function updateStats() {
    const snaps = [...state.servers.keys()].map((id) => state.snaps.get(id));
    const count = (k) => snaps.filter(OV_FILTERS[k]).length;
    const tile = (key, label, value, tone, ic, sub) => h('button', {
      type: 'button', class: `stat stat-filter ${tone && value ? `tone-${tone}` : ''} ${prefs.filter === key ? 'active' : ''}`,
      title: prefs.filter === key ? 'Show all servers' : `Show only: ${label.toLowerCase()}`,
      onclick: () => { prefs.filter = prefs.filter === key ? 'all' : key; save(); updateStats(); build(); },
    }, h('div', { class: 'stat-label' }, label), h('div', { class: 'stat-value' }, String(value)),
      h('div', { class: 'stat-sub' }, sub), h('span', { class: 'stat-ic', 'aria-hidden': 'true' }, icon(ic)));
    const total = state.servers.size;
    const online = count('online');
    const offline = count('offline');
    const idle = count('idle');
    const issues = count('issues');
    const reboot = count('reboot');
    const groups = groupsList().length;
    statsEl.replaceChildren(
      tile('all', 'All servers', total, 'accent', 'server', groups ? `in ${groups} group${groups > 1 ? 's' : ''}` : 'monitored over SSH'),
      tile('online', 'Online', online, 'good', 'check', idle ? `${idle} not connected` : total ? `${Math.round((online / total) * 100)}% of servers` : '–'),
      tile('offline', 'Unreachable', offline, 'critical', 'wifiOff', offline ? 'SSH is not answering' : idle ? 'of the connected servers' : 'all reachable'),
      tile('issues', 'Need attention', issues, 'warning', 'alert', issues ? 'alerts, containers or updates' : 'all clear'),
      tile('reboot', 'Reboot required', reboot, 'warning', 'restart', reboot ? 'after updates' : 'none pending'),
    );
  }

  let lastOrder = '';
  function build() {
    viewBtns.forEach((b) => b.classList.toggle('active', b.dataset.view === prefs.view));
    fillSel.hidden = prefs.view !== 'map';
    // No server yet: a welcome panel instead of empty tiles and a toolbar with nothing to act on.
    statsEl.hidden = toolbar.hidden = !state.servers.size;
    if (!state.servers.size) {
      if (lastOrder !== 'onboard') list.replaceChildren(onboardPanel());
      lastOrder = 'onboard';
      return;
    }
    const q = search.value.trim().toLowerCase();
    const keep = OV_FILTERS[prefs.filter] || OV_FILTERS.all;
    const cmp = OV_SORTS[prefs.sort] || OV_SORTS.name;
    const servers = [...state.servers.values()]
      .filter((s) => keep(state.snaps.get(s.id)))
      .filter((s) => !q || [s.name, s.host, s.group, state.snaps.get(s.id)?.host?.hostname].some((v) => v?.toLowerCase().includes(q)))
      .sort((a, b) => cmp(a, b) || a.name.localeCompare(b.name, undefined, { numeric: true }));
    const groups = new Map();
    for (const s of servers) {
      const g = prefs.group ? s.group || 'Ungrouped' : '';
      if (!groups.has(g)) groups.set(g, []);
      groups.get(g).push(s);
    }
    const ordered = [...groups.entries()].sort(([a], [b]) => (a === 'Ungrouped') - (b === 'Ungrouped') || a.localeCompare(b));
    const order = `${prefs.view}|${prefs.view === 'map' ? prefs.fill : ''}|${ordered.map(([g, items]) => `${g}:${items.map((s) => s.id).join(',')}`).join(';')}${servers.length ? '' : `|none:${prefs.filter}:${q}`}`;
    if (order !== lastOrder) {
      lastOrder = order;
      const showTitles = prefs.group && (ordered.length > 1 || ordered[0]?.[0] !== 'Ungrouped');
      tip.hide();
      if (prefs.view === 'map') {
        const fill = MAP_FILLS[prefs.fill];
        const ends = prefs.fill === 'load' ? ['0', '0.5', '1.0+'] : ['0%', '50%', '100%'];
        list.replaceChildren(h('div', { class: 'panel hm-panel' },
          h('div', { class: 'hm-head' },
            h('span', { class: 'hm-title' }, `Hosts filled by ${fill.label}`),
            h('span', { class: 'muted small' }, `${servers.length} server${servers.length === 1 ? '' : 's'}`),
            h('div', { class: 'hm-legend', 'aria-hidden': 'true' },
              h('span', { class: 'hm-scale-wrap' }, h('span', { class: 'hm-scale', style: `background: ${MAP_GRADIENT}` }),
                h('span', { class: 'hm-scale-labels' }, ...ends.map((t) => h('span', {}, t)))),
              h('span', { class: 'hm-key' }, h('i', { class: 'hm-nodata-key' }), 'No data / offline'),
              h('span', { class: 'hm-key' }, h('i', { class: 'hm-flag-key' }), 'Needs attention'))),
          ...ordered.map(([g, items]) => h('section', { class: 'hm-group' },
            showTitles ? h('div', { class: 'hm-group-title' }, g, h('span', { class: 'hm-group-count' }, String(items.length))) : null,
            h('div', { class: 'hm-tiles' }, items.map((s) => {
              if (!tiles.has(s.id)) tiles.set(s.id, serverTile(s.id, () => prefs.fill, tip));
              return tiles.get(s.id).el;
            }))))));
      } else if (prefs.view === 'list') {
        const tbody = h('tbody');
        for (const [g, items] of ordered) {
          if (showTitles) tbody.append(h('tr', { class: 'project-row' }, h('td', { colspan: 10 }, `${g} (${items.length})`)));
          for (const s of items) {
            if (!rows.has(s.id)) rows.set(s.id, serverRow(s.id));
            tbody.append(rows.get(s.id).el);
          }
        }
        list.replaceChildren(h('div', { class: 'panel servers-panel' }, h('div', { class: 'table-wrap' }, h('table', { class: 'servers-table' },
          h('thead', {}, h('tr', {}, ['Status', 'Server', 'CPU', 'RAM', 'Disk', 'Load', 'Uptime', 'Containers', 'Issues', ''].map((x, i) => h('th', { class: i >= 2 && i <= 7 ? 'num' : '' }, x)))),
          tbody))));
      } else {
        list.replaceChildren(...ordered.flatMap(([g, items]) => [
          showTitles ? h('h2', { class: 'group-title' }, `${g} (${items.length})`) : null,
          h('div', { class: 'cards' }, items.map((s) => {
            if (!cards.has(s.id)) cards.set(s.id, serverCard(s.id));
            return cards.get(s.id).el;
          })),
        ]).filter(Boolean));
      }
      if (!servers.length) list.append(noMatch(q));
    }
    const shown = views();
    for (const s of servers) shown.get(s.id)?.update();
  }

  // Re-sorting on every snapshot would make rows jump: values update live, the order at most every 5 s.
  let reorderTimer = null;
  const scheduleBuild = () => {
    if (reorderTimer) return;
    reorderTimer = setTimeout(() => { reorderTimer = null; build(); }, prefs.sort === 'name' ? 0 : 5000);
  };

  // Nothing to show for the search or the stat filter: say why and offer the way back.
  function noMatch(q) {
    const showAll = () => { prefs.filter = 'all'; save(); updateStats(); build(); };
    const clear = () => { search.value = ''; build(); search.focus(); };
    const filtered = prefs.filter !== 'all';
    return h('div', { class: 'panel empty empty-state' }, icon('search'),
      h('div', { class: 'empty-title' }, q ? `No servers match “${search.value.trim()}”` : 'No server in this state'),
      h('div', { class: 'muted small' }, q && filtered ? 'The search and the selected tile both filter the list.' : q ? 'The search looks at names, addresses, groups and host names.' : 'Click the tile again, or show every server.'),
      h('div', { class: 'empty-actions' },
        q ? h('button', { type: 'button', class: 'btn', onclick: clear }, 'Clear search') : null,
        filtered ? h('button', { type: 'button', class: 'btn', onclick: showAll }, 'Show all servers') : null));
  }

  function onboardPanel() {
    const step = (n, title, text) => h('li', {}, h('span', { class: 'n' }, String(n)), h('b', {}, title), h('p', {}, text));
    const art = h('div', { class: 'onboard-art', 'aria-hidden': 'true' });
    art.innerHTML = ONBOARD_ART;
    return h('div', { class: 'panel onboard' }, art,
      h('h2', {}, 'Add your first server'),
      h('p', { class: 'onboard-lead' }, 'Server Dashboard watches your Linux servers over SSH. Add one and you get live metrics, containers, services, logs and alerts in one place.'),
      h('ol', { class: 'onboard-steps' },
        step(1, 'Connect', 'Enter the host, the user and an SSH key or password.'),
        step(2, 'Watch', 'CPU, RAM, disks and containers refresh every 5 seconds.'),
        step(3, 'Act', 'Open a terminal, restart containers and get alerts when something breaks.')),
      h('div', { class: 'onboard-actions' },
        h('button', { type: 'button', class: 'btn primary', onclick: () => openServerForm(null, [], []) }, icon('plus'), 'Add server'),
        h('button', { type: 'button', class: 'btn', title: 'Add servers from an export file', onclick: importServers }, icon('importIcon'), 'Import from file')));
  }

  search.addEventListener('input', build);
  updateStats();
  build();
  return {
    update(id) {
      views().get(id)?.update();
      updateStats();
      scheduleBuild();
    },
    destroy() { clearTimeout(reorderTimer); tip.destroy(); },
    hide() { tip.hide(); },
  };
}

// ---------------------------------------------------------------- Detail
function statPanel(cls, title) {
  const body = h('div');
  const right = h('span', { class: 'right' });
  const el = h('section', { class: `panel ${cls}` }, h('h3', {}, title, right), body);
  return { el, body, right };
}

const fmtShare = (v) => `${+v.toFixed(v < 10 ? 2 : 1)}%`;
const fmtMs = (v) => `${+v.toFixed(v < 10 ? 2 : 0)} ms`;
const fmtCount = (v) => (v >= 10000 ? `${(v / 1000).toFixed(0)}k` : String(Math.round(v)));
function fmtDays(d) {
  if (d < 1) return `~${Math.max(1, Math.round(d * 24))} h`;
  if (d < 60) return `~${Math.round(d)} day${Math.round(d) === 1 ? '' : 's'}`;
  return 'more than 2 months';
}
// One line under a disk: where its trend leads (history.Forecast, or undefined before 6 h of data).
// Disk space barely moves: keep only the minutes that have a sample, so gaps (app closed) do not break the lines.
function diskSeries(times, disks) {
  const keep = times.map((_, i) => Object.values(disks || {}).some((v) => v[i] != null));
  return [times.filter((_, i) => keep[i]), new Map(Object.entries(disks || {}).map(([m, v]) => [m, v.filter((_, i) => keep[i])]))];
}
function forecastLine(f) {
  if (!f) return h('span', { class: 'disk-forecast muted' }, 'Trend: needs 6 h of history');
  if (f.daysLeft != null) {
    const tone = f.daysLeft < 7 ? 'critical' : f.daysLeft < 30 ? 'warning' : '';
    return h('span', { class: `disk-forecast ${tone}`, title: `Straight-line trend over the last ${Math.round(f.spanHours)} h` },
      `Full in ${fmtDays(f.daysLeft)} · growing ${fmtBytes(f.perDay)}/day`);
  }
  return h('span', { class: 'disk-forecast muted', title: `Trend over the last ${Math.round(f.spanHours)} h` },
    f.perDay < -(1 << 20) ? `Shrinking ${fmtBytes(-f.perDay)}/day` : 'Stable — not filling up');
}

const COMPOSE_LABEL = { update: 'pull & recreate', up: 'up', restart: 'restart', stop: 'stop', start: 'start', down: 'down' };
const COMPOSE_ASK = {
  update: 'Pull newer images and recreate the containers that changed?\n\nRecreated containers restart (a short interruption).',
  restart: 'Restart every container of the project?',
  stop: 'Stop every container of the project?',
  down: 'Stop and REMOVE the containers and networks of the project?\n\nVolumes are kept. Bring it back with "Up".',
};

// Compose project actions run in a terminal tab so the pull progress and errors are visible.
async function composeAction(serverId, project, action) {
  const server = state.servers.get(serverId)?.name || '';
  if (COMPOSE_ASK[action] && !(await confirmDialog(`${COMPOSE_ASK[action]}\n\nProject ${project} on ${server}.`, `Compose: ${COMPOSE_LABEL[action]}`))) return;
  openTaskFor(serverId, { kind: `compose:${action}`, arg: project, title: `${project}: ${COMPOSE_LABEL[action]}`, once: true });
}

async function upgradePackages(serverId) {
  const s = state.servers.get(serverId);
  const m = state.snaps.get(serverId)?.maintenance;
  const msg = `Upgrade the packages of ${s?.name}?\n\n${m?.updates ? `${m.updates} package${m.updates > 1 ? 's' : ''} to upgrade${m.securityUpdates ? ` (${m.securityUpdates} security)` : ''}. ` : ''}apt-get update and upgrade run in a terminal tab: read what apt plans and answer its questions there.`;
  if (!(await confirmDialog(msg, 'Upgrade packages'))) return;
  openTaskFor(serverId, { kind: 'upgrade', title: `apt upgrade`, once: true });
}

async function exportServers() {
  try {
    const file = await call('ExportServers');
    if (file) toast(`Exported to ${file} (no passwords or keys)`);
  } catch (err) {
    toast(err.message, true);
  }
}

async function importServers() {
  try {
    const r = await call('ImportServers');
    if (!r || (!r.added.length && !r.skipped.length && !r.snippets)) return;
    const parts = [`${r.added.length} server${r.added.length === 1 ? '' : 's'} added`];
    if (r.skipped.length) parts.push(`${r.skipped.length} already in the list`);
    if (r.snippets) parts.push(`${r.snippets} snippet${r.snippets > 1 ? 's' : ''}`);
    toast(parts.join(' · '));
    if (r.needsSecrets.length) toast(`Enter the password or key again (Edit) for: ${r.needsSecrets.join(', ')}`, true);
  } catch (err) {
    toast(err.message, true);
  }
}

async function removeContainer(serverId, c) {
  const running = c.state === 'running';
  const question = running
    ? `Container "${c.name}" is running. Stop it and remove it?\n\nIts image and volumes are kept.`
    : `Remove container "${c.name}"?\n\nIts image and volumes are kept.`;
  if (!(await confirmDialog(question, 'Remove container'))) return;
  try {
    await call('RemoveContainer', serverId, c.name, running);
    toast(`Removed ${c.name}`);
  } catch (err) {
    toast(`Could not remove ${c.name}: ${err.message}`, true);
  }
}

async function doAction(serverId, c, action, buttons) {
  const done = { start: 'Started', stop: 'Stopped', restart: 'Restarted' };
  if (action !== 'start' && !(await confirmDialog(`${action[0].toUpperCase()}${action.slice(1)} container "${c.name}"?${action === 'stop' ? '\n\nIt stays stopped until you start it again (unless its restart policy starts it).' : '\n\nIt is stopped and started again: a short interruption.'}`, `${action[0].toUpperCase()}${action.slice(1)} container`))) return;
  buttons.forEach((b) => { b.disabled = true; });
  try {
    await call('ContainerAction', serverId, c.name, action);
    toast(`${done[action]} ${c.name}`);
  } catch (err) {
    toast(`Could not ${action} ${c.name}: ${err.message}`, true);
  } finally {
    buttons.forEach((b) => { b.disabled = false; });
  }
}

const inlineKV = (pairs) => pairs.map(([k, v]) => h('span', {}, `${k} `, h('b', { class: 'num' }, v)));

// Sections of a server page. Opening a server always starts on "server"; an open tab keeps its section while it stays open.
const TABS = ['server', 'containers', 'metrics', 'services', 'files', 'network', 'security'];
const RANGE_KEY = 'detailRange';
// 'live' = the in-memory 5-second data of this session; others come from the on-disk history.
const RANGES = [['live', 'Live 30m', 0], ['1h', '1h', 60], ['6h', '6h', 360], ['24h', '24h', 1440], ['7d', '7d', 10080]];
// How the time picker shows each range, Datadog style: a short code and "Past …".
const RANGE_TEXT = { live: ['30m', 'Past 30 minutes'], '1h': ['1h', 'Past 1 hour'], '6h': ['6h', 'Past 6 hours'], '24h': ['1d', 'Past 1 day'], '7d': ['7d', 'Past 7 days'] };
function loadRange() {
  try {
    const r = getPref(RANGE_KEY);
    return RANGES.some(([k]) => k === r) ? r : 'live';
  } catch {
    return 'live';
  }
}

// Always-visible summary tile; clicking it opens the matching tab.
function summaryTile(label, onclick) {
  const lbl = h('div', { class: 'stat-label' }, label);
  const value = h('div', { class: 'stat-value num' }, '–');
  const bar = meter(0);
  const sub = h('div', { class: 'stat-sub' });
  const el = h('button', { type: 'button', class: 'stat stat-btn', onclick }, lbl, value, bar, sub);
  return { el, lbl, value, bar, sub };
}

function detailView(id, root) {
  const cfg = () => state.servers.get(id);

  const title = h('h1');
  const chipSlot = h('span');
  const meta = h('div', { class: 'meta' });
  const errText = h('span', { class: 'card-error-text' });
  // Unreachable: connect again now instead of waiting for the next automatic retry.
  const reconnectBtn = h('button', { type: 'button', class: 'btn sm', title: 'Connect to the server again now', onclick: () => refreshBtn.click() }, icon('refresh'), 'Reconnect');
  const errBox = h('div', { class: 'panel card-error conn-error', hidden: true }, errText, reconnectBtn);
  const alertBox = h('div', { class: 'alert-box', role: 'status', hidden: true });
  const resetBtn = h('button', { class: 'btn ghost', hidden: true, onclick: async () => {
    if (!(await confirmDialog('Trust the new host key of this server?\n\n⚠ Only do this if you know the server was reinstalled or its SSH key was changed. Otherwise someone may be intercepting the connection.', 'Reset host key'))) return;
    await call('ResetHostKey', id).catch((e) => toast(e.message, true));
  } }, 'Reset host key');
  // Refresh: spins until a new snapshot of this server arrives, then confirms briefly.
  let refreshing = null; // { since, timer, reconnect, failures }
  const refreshBtn = h('button', { class: 'btn act act-restart refresh-btn', title: 'Collect fresh metrics now' }, icon('refresh'), 'Refresh');
  function finishRefresh(ok, message) {
    if (!refreshing) return;
    // A nearby server answers in a few ms: keep "Refreshing…" up long enough to be seen.
    const wait = refreshing.since + 600 - Date.now();
    if (wait > 0) {
      clearTimeout(refreshing.timer);
      refreshing.timer = setTimeout(() => finishRefresh(ok, message), wait);
      return;
    }
    clearTimeout(refreshing.timer);
    refreshing = null;
    refreshBtn.disabled = reconnectBtn.disabled = false;
    refreshBtn.classList.remove('busy');
    reconnectBtn.classList.remove('busy');
    setLabel(reconnectBtn, 'refresh', 'Reconnect');
    if (ok) setLabel(refreshBtn, 'check', 'Updated');
    else setLabel(refreshBtn, 'refresh', 'Refresh');
    if (ok) {
      meta.classList.remove('flash');
      void meta.offsetWidth; // restart the highlight animation
      meta.classList.add('flash');
      setTimeout(() => { if (!refreshing) setLabel(refreshBtn, 'refresh', 'Refresh'); }, 1500);
    } else {
      toast(message, true);
    }
  }
  refreshBtn.addEventListener('click', () => {
    if (refreshing) return;
    // An unreachable server is connected again at once (skipping the retry delay and any dead connection).
    const reconnect = state.snaps.get(id)?.status === 'offline';
    refreshing = { since: Date.now(), reconnect, failures: 0,
      timer: setTimeout(() => finishRefresh(false, `${reconnect ? 'Reconnect' : 'Refresh'} timed out — the server did not answer within 30 s`), 30000) };
    refreshBtn.disabled = reconnectBtn.disabled = true;
    refreshBtn.classList.add('busy');
    setLabel(refreshBtn, 'refresh', reconnect ? 'Reconnecting…' : 'Refreshing…');
    if (reconnect) {
      reconnectBtn.classList.add('busy');
      setLabel(reconnectBtn, 'refresh', 'Reconnecting…');
    }
    call(reconnect ? 'Reconnect' : 'Refresh', id);
    if (range !== 'live') loadStored();
    loadEvents();
  });
  // Rare and risky actions wait behind "more", away from the everyday buttons.
  const moreBtn = h('button', { class: 'btn icon-btn more-btn', 'data-tip': 'More actions', 'aria-label': 'More actions', 'aria-haspopup': 'menu' }, icon('more'));
  moreBtn.addEventListener('click', (e) => {
    const status = (state.snaps.get(id) || {}).status;
    openMenu(e, moreBtn, [
      { label: 'Edit connection…', icon: 'edit', action: () => openServerForm(cfg(), groupsList(), [...state.servers.values()]) },
      { label: 'Open in new tab', icon: 'forward', action: () => tabs.open(id) },
      alwaysMonitorItem(id),
      { sep: true },
      { label: status === 'rebooting' ? 'Rebooting…' : 'Reboot server…', icon: 'power', danger: true, disabled: status !== 'online',
        title: status === 'online' ? 'Restart the server (asks first)' : 'Only an online server can be rebooted', action: () => rebootServer(id) },
      { label: 'Remove from dashboard…', icon: 'trash', danger: true, title: 'The server itself is not affected',
        action: async () => { if (await removeServer(id)) location.hash = '#/'; } },
    ], { below: true });
  });
  const head = h('div', { class: 'detail-head' },
    title, chipSlot,
    h('div', { class: 'actions' },
      resetBtn,
      refreshBtn,
      h('button', { class: 'btn primary', title: 'Open a shell on this server', onclick: () => openTerminalFor(id) }, icon('terminal'), 'Terminal'),
      moreBtn),
    meta,
  );

  // ---- Summary strip (visible on both tabs)
  const tiles = {
    cpu: summaryTile('CPU', () => setTab('server')),
    mem: summaryTile('RAM', () => setTab('server')),
    disk: summaryTile('Disk', () => setTab('server')),
    docker: summaryTile('Containers', () => setTab('containers')),
  };
  const summary = h('div', { class: 'stats summary' }, Object.values(tiles).map((t) => t.el));

  // ---- Tabs
  const dockerBadge = h('span');
  const tabBtns = {
    server: h('button', { type: 'button', class: 'page-tab', role: 'tab', id: 'tab-server', 'aria-controls': 'pane-server' }, 'Server'),
    containers: h('button', { type: 'button', class: 'page-tab', role: 'tab', id: 'tab-containers', 'aria-controls': 'pane-containers' }, 'Containers', dockerBadge),
    metrics: h('button', { type: 'button', class: 'page-tab', role: 'tab', id: 'tab-metrics', 'aria-controls': 'pane-metrics' }, 'Container metrics'),
    services: h('button', { type: 'button', class: 'page-tab', role: 'tab', id: 'tab-services', 'aria-controls': 'pane-services' }, 'Services'),
    files: h('button', { type: 'button', class: 'page-tab', role: 'tab', id: 'tab-files', 'aria-controls': 'pane-files' }, 'Files'),
    network: h('button', { type: 'button', class: 'page-tab', role: 'tab', id: 'tab-network', 'aria-controls': 'pane-network' }, 'Network'),
    security: h('button', { type: 'button', class: 'page-tab', role: 'tab', id: 'tab-security', 'aria-controls': 'pane-security' }, 'Security'),
  };
  // An icon in front of each section name, to find the tab at a glance.
  const TAB_ICONS = { server: 'server', containers: 'box', metrics: 'chart', services: 'cog', files: 'folder', network: 'globe', security: 'shield' };
  for (const k of TABS) tabBtns[k].prepend(icon(TAB_ICONS[k]));
  const tabList = h('div', { class: 'page-tabs', role: 'tablist', 'aria-label': 'Server sections' }, TABS.map((k) => tabBtns[k]));

  // ---- Time range (applies to every chart on both tabs)
  let range = loadRange();
  let stored = null; // history.Result for the selected range
  let storedTimer = null;
  // Time picker: a button with the range ("30m  Past 30 minutes  LIVE"), its menu lists the others.
  const rangeShort = h('span', { class: 'tp-short' });
  const rangeLabel = h('span', { class: 'tp-label' });
  const rangeLive = h('span', { class: 'tp-live', title: 'Updates every 5 seconds' }, 'Live');
  const rangePicker = h('button', { type: 'button', class: 'btn time-picker range-picker', 'aria-haspopup': 'menu' }, rangeShort, rangeLabel, rangeLive, icon('chevronDown'));
  rangePicker.addEventListener('click', (e) => openMenu(e, rangePicker, RANGES.map(([key]) => ({
    label: `${RANGE_TEXT[key][1]}${key === 'live' ? ' · live' : ''}`,
    icon: key === range ? 'check' : 'blank',
    action: () => setRange(key),
  })), { below: true }));
  const rangeNote = h('span', { class: 'range-note muted' });
  async function loadStored() {
    const minutes = RANGES.find(([k]) => k === range)[2];
    if (!minutes) return;
    const want = range;
    try {
      const res = await call('History', id, minutes);
      if (want !== range) return;
      stored = res;
      rangeNote.textContent = `${Math.round(res.step / 60000)}-min averages · kept 7 days`;
    } catch (e) {
      rangeNote.textContent = e.message;
    }
    update();
  }
  let eventsTimer = null;
  let eventsSeq = 0;
  async function loadEvents() {
    const seq = ++eventsSeq;
    const minutes = RANGES.find(([k]) => k === range)[2] || 30;
    try {
      const events = await call('Events', id, minutes);
      if (seq !== eventsSeq) return;
      for (const chart of hostCharts) chart.setEvents(events);
      metrics.setEvents(events);
    } catch (e) {
      toast(`Could not load container events: ${e.message}`, true);
    }
  }
  function setRange(next) {
    range = next;
    setPref(RANGE_KEY, next);
    rangeShort.textContent = RANGE_TEXT[next][0];
    rangeLabel.textContent = RANGE_TEXT[next][1];
    rangeLive.hidden = next !== 'live';
    rangePicker.setAttribute('aria-label', `Time range: ${RANGE_TEXT[next][1]}`);
    clearInterval(storedTimer);
    stored = null;
    rangeNote.textContent = next === 'live' ? '5-second samples since the app started' : 'Loading…';
    if (next !== 'live') {
      loadStored();
      storedTimer = setInterval(loadStored, 60000);
    } else {
      loadSpaceLive();
      storedTimer = setInterval(loadSpaceLive, 60000);
    }
    clearInterval(eventsTimer);
    loadEvents();
    eventsTimer = setInterval(loadEvents, 60000);
    update();
  }

  // ---- Server tab
  const cpuP = statPanel('span-6', 'CPU usage');
  const loadP = statPanel('span-6', 'Load average');
  const memP = statPanel('span-6', 'Memory');
  const ioP = statPanel('span-6', 'Disk I/O');
  const netP = statPanel('span-6', 'Network (excluding docker/veth)');
  const diskP = statPanel('span-6', 'Disks');
  const coresP = statPanel('span-6', 'CPU per core');
  const swapP = statPanel('span-6', 'Swap activity');
  const psiP = statPanel('span-6', 'Pressure stall (PSI)');
  const latP = statPanel('span-6', 'Disk latency');
  const utilP = statPanel('span-6', 'Disk utilization');
  const tcpP = statPanel('span-6', 'TCP connections');
  const spaceP = statPanel('span-6', 'Disk space over time');
  const maintP = maintenancePanel(id, { onReboot: () => rebootServer(id), onUpgrade: () => upgradePackages(id) });
  const duP = diskExplorerPanel(id, { mounts: () => state.snaps.get(id)?.host?.disks });
  const topP = topProcessesPanel(id, (cid) => state.snaps.get(id)?.docker?.containers?.find((c) => c.id === cid)?.name);
  const dfP = dockerDiskPanel(id);
  const logsP = containerLogsPanel(id);
  const cleanP = systemCleanupPanel(id, { onAutoremove: () => openTaskFor(id, { kind: 'autoremove', title: 'apt autoremove', once: true }) });
  let lastHost = null; // read by the dynamic axis max / reference line below
  // CPU axis: Auto fits the data (0–5% on a quiet server, up to 0–100%); 0–100% shows the share of the whole CPU.
  let cpuFull = getPref('cpuScale') === 'full';
  const scaleBtns = [['auto', 'Auto'], ['full', '0–100%']].map(([k, label]) => h('button', {
    type: 'button', class: 'tab', 'data-scale': k, title: k === 'auto' ? 'Fit the axis to the data' : 'Always show the whole 0–100% range',
    onclick: () => { cpuFull = k === 'full'; setPref('cpuScale', k); syncScale(); cpuChart.draw(); },
  }, label));
  const syncScale = () => scaleBtns.forEach((b) => b.classList.toggle('active', (b.dataset.scale === 'full') === cpuFull));
  cpuP.right.append(h('div', { class: 'tabs scale-tabs', role: 'group', 'aria-label': 'CPU axis' }, scaleBtns));
  syncScale();
  const cpuChart = new TimeChart(cpuP.body, {
    series: [
      { key: 'user', label: 'User', color: '--cat-1' },
      { key: 'system', label: 'System', color: '--cat-2' },
      { key: 'iowait', label: 'I/O wait', color: '--cat-3' },
      { key: 'steal', label: 'Steal', color: '--cat-4' },
    ],
    yMax: () => (cpuFull ? 100 : null),
    minMax: 5,
    maxCap: 100,
    format: (v) => (v < 10 && v % 1 ? `${v.toFixed(v * 10 % 1 ? 2 : 1)}%` : `${Math.round(v)}%`),
  });
  const loadChart = new TimeChart(loadP.body, {
    series: [
      { key: 'load1', label: '1 min', color: '--cat-1' },
      { key: 'load5', label: '5 min', color: '--cat-2' },
      { key: 'load15', label: '15 min', color: '--cat-3' },
    ],
    format: (v) => v.toFixed(2),
    // Load above the core count means processes are queueing for CPU.
    ref: { value: () => lastHost?.cores ?? null, label: () => `${lastHost?.cores} cores` },
  });
  const memChart = new TimeChart(memP.body, {
    series: [
      { key: 'memUsed', label: 'Used', color: '--cat-1' },
      { key: 'memCache', label: 'Cache', color: '--cat-3' },
    ],
    yMax: () => lastHost?.mem.total || null,
    format: fmtMem,
    bytes: true,
  });
  const memInfo = h('div', { class: 'panel-foot' });
  memP.body.append(memInfo);
  const ioChart = new TimeChart(ioP.body, {
    series: [{ key: 'ioRead', label: 'Read', color: '--series-1' }, { key: 'ioWrite', label: 'Write', color: '--series-3' }],
    format: (v) => fmtRate(v),
    bytes: true,
  });
  const ioDevices = h('div', { class: 'panel-foot' });
  ioP.body.append(ioDevices);
  const netChart = new TimeChart(netP.body, {
    series: [{ key: 'rx', label: 'Received (RX)', color: '--series-1' }, { key: 'tx', label: 'Sent (TX)', color: '--series-3' }],
    format: (v) => fmtRate(v),
    bytes: true,
  });
  const swapChart = new TimeChart(swapP.body, {
    series: [{ key: 'swapIn', label: 'Swap in (read back)', color: '--series-1' }, { key: 'swapOut', label: 'Swap out (written)', color: '--series-3' }],
    minMax: 256 * 1024, // no swap traffic: a readable 0–256 KiB/s axis instead of repeated "1 B/s"
    format: (v) => fmtRate(v),
    bytes: true,
  });
  const swapNote = h('div', { class: 'panel-foot' });
  swapP.body.append(swapNote);
  // PSI "some": share of time at least one task waited for the resource.
  const psiChart = new TimeChart(psiP.body, {
    series: [
      { key: 'psiCpu', label: 'CPU', color: '--cat-1' },
      { key: 'psiMem', label: 'Memory', color: '--cat-2' },
      { key: 'psiIo', label: 'I/O', color: '--cat-3' },
    ],
    minMax: 5,
    maxCap: 100,
    format: fmtShare,
  });
  const psiNote = h('div', { class: 'panel-foot' });
  psiP.body.append(psiNote);
  psiP.right.textContent = '% of time tasks were waiting';
  const latChart = new TimeChart(latP.body, {
    series: [{ key: 'ioAwait', label: 'Average wait per request', color: '--cat-1' }],
    minMax: 2,
    format: fmtMs,
  });
  latP.right.textContent = 'all disks · SSD usually < 5 ms';
  const utilChart = new TimeChart(utilP.body, {
    series: [{ key: 'ioUtil', label: 'Busiest disk', color: '--cat-1' }],
    minMax: 10,
    maxCap: 100,
    format: fmtShare,
  });
  utilP.right.textContent = '% of time busy · 100% = saturated';
  const tcpChart = new TimeChart(tcpP.body, {
    series: [{ key: 'tcpInUse', label: 'Open', color: '--cat-1' }, { key: 'tcpTimeWait', label: 'TIME_WAIT', color: '--cat-2' }],
    minMax: 10,
    format: fmtCount,
  });
  tcpP.right.textContent = 'sockets, IPv4 + IPv6';
  const spaceChart = new SeriesPanel(spaceP.body, {
    format: (v) => `${+v.toFixed(1)}%`, maxCap: 100, label: 'Used space per mount over time',
    emptyText: 'No disk history yet — it is recorded every minute while the app runs',
  });
  const hostCharts = [cpuChart, loadChart, memChart, ioChart, netChart, swapChart, psiChart, latChart, utilChart, tcpChart];

  // Disk space changes slowly: Live shows the stored last 24 h; the trend says when a disk fills up.
  let spaceLive = null;
  let forecasts = new Map(); // mount -> history.Forecast
  async function loadSpaceLive() {
    try {
      const res = await call('History', id, 1440);
      spaceLive = { t: res.times, disks: res.disks };
      update();
    } catch { /* the history database is optional */ }
  }
  async function loadForecast() {
    try {
      forecasts = new Map((await call('DiskForecast', id)).map((f) => [f.mount, f]));
      update();
    } catch { /* idem */ }
  }
  loadForecast();
  const forecastTimer = setInterval(loadForecast, 10 * 60000);

  // ---- Containers tab
  const containers = containersPanel({
    onLogs: (c) => openLogs(state.snaps.get(id), c),
    onInspect: (c) => openInspect(state.snaps.get(id), c),
    onExec: (c) => openTerminalFor(id, c.name),
    onForward: (e, anchor, c) => forwardContainer(e, anchor, id, c, serverName),
    onDatabase: (c) => openBackupTab({ serverId: id, container: c.name }),
    forwardsOf: (c) => containerTunnels(id, c.name),
    onRemove: (c) => removeContainer(id, c),
    onAction: (c, action, buttons) => doAction(id, c, action, buttons),
    onCompose: (project, action) => composeAction(id, project, action),
    onClone: () => openCloneFor(id),
    onComposeOpen: async (project, mode) => {
      try {
        const info = await call('ComposeInfo', id, project);
        setTab('files');
        await files.openPath(mode === 'file' && info.files[0] ? info.files[0] : info.dir, mode === 'file' && !!info.files[0]);
      } catch (err) {
        toast(err.message, true);
      }
    },
    history: () => state.containerHistory.get(id),
    hostMemTotal: () => state.snaps.get(id)?.host?.mem.total,
    hostCores: () => state.snaps.get(id)?.host?.cores,
  });
  const unwatchTunnels = watchTunnels(() => containers.refresh()); // the Forward button shows active forwards

  // ---- Container metrics tab
  const metrics = containerMetricsTab({
    projectOf: (name) => state.snaps.get(id)?.docker?.containers?.find((c) => c.name === name)?.project || '',
  });

  // ---- Services, Files, Network tabs (load when first shown)
  const serverName = () => cfg()?.name || 'the server';
  const services = servicesTab(id, { serverName, openJournal: (name) => openTaskFor(id, { kind: 'journal', arg: name, title: `journal ${name.replace(/\.service$/, '')}` }) });
  const files = filesTab(id, { serverName, openShellAt: (path) => openTaskFor(id, { kind: 'shell', arg: path, title: `${serverName()}:${path}` }) });
  const network = networkTab(id, { serverName, containers: () => state.snaps.get(id)?.docker?.containers || [] });
  const security = securityTab(id, { serverName, openTask: (task) => openTaskFor(id, task) });

  const panes = {
    server: h('div', { class: 'panels', role: 'tabpanel', id: 'pane-server', 'aria-labelledby': 'tab-server' },
      cpuP.el, loadP.el, memP.el, swapP.el, psiP.el, netP.el, ioP.el, latP.el, utilP.el, tcpP.el, diskP.el, spaceP.el,
      maintP.el, coresP.el, topP.el, duP.el, cleanP.el),
    services: h('div', { class: 'panels', role: 'tabpanel', id: 'pane-services', 'aria-labelledby': 'tab-services' }, services.el),
    files: h('div', { class: 'panels', role: 'tabpanel', id: 'pane-files', 'aria-labelledby': 'tab-files' }, files.el),
    network: h('div', { class: 'panels', role: 'tabpanel', id: 'pane-network', 'aria-labelledby': 'tab-network' }, ...network.panels),
    security: h('div', { class: 'panels', role: 'tabpanel', id: 'pane-security', 'aria-labelledby': 'tab-security' }, ...security.panels),
    containers: h('div', { class: 'panels', role: 'tabpanel', id: 'pane-containers', 'aria-labelledby': 'tab-containers' }, containers.el),
    metrics: h('div', { class: 'panels', role: 'tabpanel', id: 'pane-metrics', 'aria-labelledby': 'tab-metrics' }, ...metrics.panels, dfP.el, logsP.el),
  };

  let tab = 'server';
  function setTab(next) {
    tab = next;
    for (const key of TABS) {
      const active = key === next;
      tabBtns[key].classList.toggle('active', active);
      tabBtns[key].setAttribute('aria-selected', String(active));
      tabBtns[key].tabIndex = active ? 0 : -1;
      panes[key].hidden = !active;
    }
    topP.setActive(next === 'server');
    services.setActive(next === 'services');
    files.setActive(next === 'files');
    network.setActive(next === 'network');
    security.setActive(next === 'security');
    // The time range only applies to the charts (Server and Container metrics tabs).
    rangePicker.hidden = rangeNote.hidden = next !== 'server' && next !== 'metrics';
  }
  for (const key of TABS) tabBtns[key].addEventListener('click', () => setTab(key));
  tabList.addEventListener('keydown', (e) => {
    if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
    const next = TABS[(TABS.indexOf(tab) + (e.key === 'ArrowRight' ? 1 : TABS.length - 1)) % TABS.length];
    setTab(next);
    tabBtns[next].focus();
  });
  setTab(tab);

  root.replaceChildren(head, errBox, alertBox, summary, h('div', { class: 'tabs-row' }, tabList, rangeNote, rangePicker), ...TABS.map((k) => panes[k]));

  const updateSummary = (snap) => {
    const host = snap.host;
    summary.classList.toggle('is-loading', isLoading(snap));
    const { cpu, mem, disk, docker } = tiles;
    cpu.value.textContent = fmtPct(host?.cpu);
    setMeter(cpu.bar, host?.cpu);
    const split = host?.cpuSplit;
    const notable = split ? [split.iowait >= 5 && `iowait ${Math.round(split.iowait)}%`, split.steal >= 5 && `steal ${Math.round(split.steal)}%`] : [];
    // The core count sits next to the label: load and container CPU only make sense against it.
    cpu.lbl.replaceChildren('CPU', ...(host?.cores ? [h('span', { class: 'stat-badge', title: 'Logical CPUs (threads) of the server' }, `${host.cores} cores`)] : []));
    cpu.sub.textContent = host ? [`load ${host.load.map((v) => v.toFixed(2)).join(' ')}`, ...notable].filter(Boolean).join(' · ') : '';
    mem.value.textContent = fmtPct(host?.mem.pct);
    setMeter(mem.bar, host?.mem.pct);
    mem.sub.textContent = host
      ? `${fmtBytes(host.mem.used)} / ${fmtBytes(host.mem.total)} · swap ${host.swap.total ? fmtBytes(host.swap.used) : 'none'}`
      : '';
    // The fullest disk is the one that matters.
    const worst = host?.disks?.reduce((a, b) => (b.pct > a.pct ? b : a), host.disks[0]);
    disk.lbl.textContent = worst ? `Disk ${worst.mount}` : 'Disk';
    disk.value.textContent = fmtPct(worst?.pct);
    setMeter(disk.bar, worst?.pct);
    disk.sub.textContent = worst
      ? `${fmtBytes(worst.used)} / ${fmtBytes(worst.size)}${host.disks.length > 1 ? ` · ${host.disks.length - 1} more` : ''}`
      : '';

    const d = snap.docker;
    const stopped = d ? d.total - d.running : 0;
    const issues = (d?.containers || []).filter(hasIssue).length;
    docker.value.textContent = d?.available ? `${d.running} / ${d.total}` : d ? 'error' : '–';
    docker.bar.hidden = true;
    docker.sub.replaceChildren(...(
      !d ? [] : !d.available ? [statusChip('offline')] : [
        issues ? h('span', { class: 'chip critical' }, `${issues} with issues`) : null,
        stopped ? h('span', { class: 'chip warning' }, `${stopped} stopped`) : null,
        !issues && !stopped ? 'all running' : null,
      ].filter(Boolean)));
    dockerBadge.replaceChildren(...(
      !d ? [] : !d.available ? [h('span', { class: 'chip critical' }, 'error')] : [
        h('span', { class: `chip ${stopped ? 'warning' : ''}` }, `${d.running}/${d.total}`),
        issues ? h('span', { class: 'chip critical' }, `${issues} issue${issues > 1 ? 's' : ''}`) : null,
      ].filter(Boolean)));
  };

  const update = () => {
    const c = cfg();
    if (!c) return;
    const snap = state.snaps.get(id) || { status: 'connecting' };
    const host = snap.host;
    title.replaceChildren(c.name, hostLabel(c, host));
    chipSlot.replaceChildren(statusChip(snap.status));
    const rebooting = snap.status === 'rebooting';
    if (rebooting) chipSlot.firstChild.title = `Reboot requested at ${fmtTime(snap.rebootingSince)} — waiting for the server to come back`;
    // Facts about the server as small icon items; the details stay in each tooltip.
    const facts = [
      ['link', `${c.username}@${c.host}:${c.port}`, 'SSH connection'],
      host?.os && ['monitor', host.os, `Operating system${host.kernel ? ` · kernel ${host.kernel}` : ''}`],
      host?.cpuModel && ['zap', `${host.cores} cores`, host.cpuModel],
      host && ['clock', `Up ${fmtUptime(host.uptime)}`, 'Uptime'],
      snap.updatedAt && ['refresh', `Updated ${fmtTime(snap.updatedAt)}`, 'Last metrics received'],
    ].filter(Boolean);
    const sig = JSON.stringify(facts);
    if (meta.dataset.sig !== sig) {
      meta.dataset.sig = sig;
      meta.replaceChildren(...facts.map(([ic, text, tip]) => h('span', { class: 'meta-item', title: tip }, icon(ic), text)));
    }
    if (refreshing && snap.status !== 'connecting' && snap.updatedAt > refreshing.since && snap.updatedAt !== refreshing.seen) {
      refreshing.seen = snap.updatedAt;
      if (snap.status === 'online' || snap.status === 'rebooting') finishRefresh(true);
      // A reconnect may first end a collection that was stuck on the dead connection; the fresh attempt follows it.
      else if (!refreshing.reconnect || ++refreshing.failures >= 2) {
        finishRefresh(false, `${refreshing.reconnect ? 'Still unreachable' : 'Refresh failed'}: ${snap.error || 'server unreachable'}`);
      }
    }
    errBox.hidden = !snap.error || rebooting; // expected while it restarts
    errText.textContent = snap.error ? `Connection error: ${snap.error}` : '';
    reconnectBtn.hidden = snap.status !== 'offline';
    resetBtn.hidden = !/host key/i.test(snap.error || '');
    updateSummary(snap);
    maintP.update(snap.maintenance);
    duP.update();

    const alerts = snap.status === 'online' ? snap.alerts || [] : [];
    const filling = [...forecasts.values()].filter((f) => f.daysLeft != null && f.daysLeft < 7);
    alertBox.hidden = !alerts.length && !filling.length;
    alertBox.replaceChildren(
      ...alerts.map((a) => h('span', { class: 'chip critical' }, `${a.title} · ${a.detail} · since ${fmtTime(a.since)}`)),
      ...filling.map((f) => h('span', { class: `chip ${f.daysLeft < 2 ? 'critical' : 'warning'}` },
        `Disk ${f.mount} full in ${fmtDays(f.daysLeft)} · +${fmtBytes(f.perDay)}/day`)),
      h('button', { type: 'button', class: 'btn sm ghost', onclick: openAlertSettings }, 'Thresholds…'),
    );

    if (host) {
      lastHost = host;
      diskP.right.textContent = `${host.disks.length} mounted`;
      diskP.body.replaceChildren(...host.disks.map((d) => h('div', { class: 'disk-row' },
        h('div', { class: 'meter-row' }, h('span', {}, `${d.mount} `, h('span', { class: 'muted' }, d.fs)),
          h('span', { class: 'num' }, `${fmtBytes(d.used)} / ${fmtBytes(d.size)} · ${fmtPct(d.pct, 0)}`)),
        meter(d.pct),
        h('div', { class: 'disk-sub' },
          h('span', { class: `disk-inodes ${level(d.inodePct)}` }, d.inodePct == null ? 'inodes: n/a (no fixed inode table)' : `inodes ${fmtPct(d.inodePct, 0)} used`),
          forecastLine(forecasts.get(d.mount))))));
      swapP.right.textContent = host.swap.total ? `${fmtBytes(host.swap.used)} / ${fmtBytes(host.swap.total)} used` : 'no swap';
      swapNote.textContent = host.swap.total
        ? 'Steady swap-in means the server is short of RAM and waits for the disk.'
        : 'This server has no swap: when RAM runs out, the kernel kills a process (OOM) instead of slowing down.';
      const psi = host.psi;
      psiNote.textContent = !psi
        ? 'Not reported by this kernel (needs Linux 4.20+; some distributions need psi=1 on the kernel command line).'
        : `Memory full ${fmtShare(psi.memFull ?? 0)} · I/O full ${fmtShare(psi.ioFull ?? 0)} (every task stalled at once). Above ~10% the server feels slow.`;
      memP.right.textContent = `${fmtBytes(host.mem.total)} total`;
      memInfo.replaceChildren(...inlineKV([
        ['Available', fmtBytes(host.mem.available)],
        ['Swap', host.swap.total ? `${fmtBytes(host.swap.used)} / ${fmtBytes(host.swap.total)}` : 'none'],
        ['Swap in / out', `${fmtRate(host.swapIn)} / ${fmtRate(host.swapOut)}`],
        ['OOM kills since boot', String(host.oomKills ?? 0)],
      ]));
      ioP.right.textContent = `${host.diskIO?.length || 0} disks`;
      ioDevices.replaceChildren(host.diskIO?.length
        ? h('table', { class: 'mini-table' },
          h('thead', {}, h('tr', {}, ['Device', 'Read', 'Write', 'IOPS', 'Latency', 'Utilization'].map((x, i) => h('th', { class: i ? 'num' : '' }, x)))),
          h('tbody', {}, host.diskIO.map((d) => {
            const util = meter(d.util);
            util.classList.add('mini-meter');
            return h('tr', {}, h('td', {}, d.name), h('td', { class: 'num' }, fmtRate(d.readBps)), h('td', { class: 'num' }, fmtRate(d.writeBps)),
              h('td', { class: 'num' }, d.iops.toFixed(0)), h('td', { class: 'num' }, d.await == null ? '–' : fmtMs(d.await)),
              h('td', { class: 'num' }, fmtPct(d.util, 0), util));
          })))
        : h('div', { class: 'muted' }, 'Collecting…'));
      coresP.right.textContent = `${host.cores} cores`;
      coresP.body.replaceChildren(h('div', { class: 'cores' }, host.perCore.map((p, i) => {
        const fill = h('span', { class: 'fill' });
        fill.style.width = `${p ?? 0}%`;
        return h('div', { class: `core ${level(p)}`, title: `Core ${i}: ${fmtPct(p)}` },
          h('span', { class: 'lbl' }, `#${i}`), h('span', { class: 'val num' }, p == null ? '–' : `${Math.round(p)}%`), fill);
      })));
    }
    // Both tabs keep receiving data, so switching tabs shows full charts immediately.
    if (range === 'live') {
      const hist = state.history.get(id) || [];
      for (const chart of hostCharts) chart.setData(hist);
      if (spaceLive) spaceChart.setData(...diskSeries(spaceLive.t, spaceLive.disks));
      spaceP.right.textContent = 'used % per mount · last 24 h';
      metrics.setData(state.containerHistory.get(id) || emptyContainerHistory());
    } else if (stored) {
      for (const chart of hostCharts) chart.setData(stored.host);
      spaceChart.setData(...diskSeries(stored.times, stored.disks));
      spaceP.right.textContent = 'used % per mount';
      // Stored container CPU is in Docker's % of one core: rescale it like the live values.
      const cores = snap.host?.cores;
      metrics.setData({ t: stored.times, ...Object.fromEntries(CONTAINER_METRICS.map(([k]) => [k, new Map(Object.entries(stored[k] || {})
        .map(([name, vals]) => [name, k === 'cpu' ? vals.map((v) => cpuOfServer(v, cores)) : vals]))])) });
    }
    containers.update(snap);
  };

  setRange(range);
  return {
    update: (sid) => { if (sid === id) update(); },
    onEvents: (sid) => { if (sid === id) loadEvents(); },
    // The app tab is hidden or shown: on-demand polling (top processes) follows it.
    hide: () => topP.setActive(false),
    show: () => topP.setActive(tab === 'server'),
    destroy: () => {
      clearInterval(storedTimer);
      clearInterval(forecastTimer);
      topP.destroy();
      clearInterval(eventsTimer);
      metrics.destroy();
      services.destroy();
      files.destroy();
      network.destroy();
      security.destroy();
      unwatchTunnels();
      [...hostCharts, spaceChart].forEach((c) => c.destroy());
    },
  };
}

// ---------------------------------------------------------------- Boot
// Theme: System (follows Windows) -> Light -> Dark. The page applies it instantly (theme.js);
// the Go side matches the native title bar and remembers it for the next start.
// Light or dark only; an old "system" setting becomes what Windows uses now.
const THEME_ORDER = ['light', 'dark'];
const osTheme = () => (window.matchMedia?.('(prefers-color-scheme: dark)').matches ? 'dark' : 'light');
const explicitTheme = (t) => (t === 'light' || t === 'dark' ? t : osTheme());
const THEME_ICON = { light: 'sun', dark: 'moon' };
const THEME_HINT = { light: 'Light theme · click for dark', dark: 'Dark theme · click for light' };
const themeBtn = document.getElementById('theme-toggle');
function currentTheme() {
  try {
    return explicitTheme(localStorage.getItem('theme'));
  } catch {
    return osTheme();
  }
}
function applyTheme(mode, persist) {
  const root = document.documentElement;
  mode = explicitTheme(mode);
  root.dataset.theme = mode;
  themeBtn.replaceChildren(icon(THEME_ICON[mode]), h('span', { class: 'nav-label' }, mode === 'dark' ? 'Dark theme' : 'Light theme'));
  themeBtn.dataset.tip = THEME_HINT[mode];
  themeBtn.setAttribute('aria-label', `Theme: ${mode}`);
  try { localStorage.setItem('theme', mode); } catch {}
  if (state.settings) state.settings = { ...state.settings, theme: mode };
  if (persist) call('SetTheme', mode).catch((e) => toast(e.message, true));
}
themeBtn.addEventListener('click', () => applyTheme(THEME_ORDER[(THEME_ORDER.indexOf(currentTheme()) + 1) % THEME_ORDER.length], true));
applyTheme(currentTheme(), false);
notifyToggle.addEventListener('change', () => {
  state.settings = { ...state.settings, notifications: notifyToggle.checked };
  call('SetSettings', state.settings).catch((e) => toast(e.message, true));
});
// Minimized window -> backend polls less often and the UI stops rendering.
document.addEventListener('visibilitychange', () => {
  call('SetVisible', !document.hidden);
  if (!document.hidden) tabs?.flushActive();
});
// This computer lost or regained its network: say so, and reconnect the monitored servers as soon as it is back
// (instead of each one waiting for its next retry on a connection that died meanwhile).
window.addEventListener('offline', () => toast('This computer is offline — servers reconnect automatically when the network is back', true));
window.addEventListener('online', () => {
  call('NetworkBack');
  toast('Network is back — reconnecting to servers');
});

document.getElementById('alerts-btn').addEventListener('click', openAlertSettings);
// Left menu: an icon in front of each item.
for (const [btnId, name] of [['nav-overview', 'grid'], ['run-btn', 'zap'], ['clone-btn', 'copy'], ['snippets-btn', 'bookmark'], ['db-btn', 'disk'], ['activity-btn', 'clock'], ['alerts-btn', 'sliders'], ['nav-collapse', 'sidebar']]) document.getElementById(btnId)?.prepend(icon(name));
// Notifications: a bell, crossed out when they are off.
notifyToggle.parentElement.append(icon('bell'), icon('bellOff'));
notifyToggle.parentElement.lastChild.classList.add('off');
// The menu shows icons only by default (names as tooltips); the button expands or collapses it, remembered on this computer.
document.getElementById('nav-collapse').addEventListener('click', () => {
  const root = document.documentElement;
  const collapsed = root.dataset.nav !== 'collapsed';
  if (collapsed) root.dataset.nav = 'collapsed';
  else delete root.dataset.nav;
  try { localStorage.setItem('nav', collapsed ? 'collapsed' : 'expanded'); } catch {}
});
// The menu item of the section on screen is highlighted (a server's page belongs to Overview).
const syncNav = () => {
  const k = keyFromHash();
  const id = k === BACKUP ? 'db-btn' : k === CLONE ? 'clone-btn' : 'nav-overview';
  for (const el of document.querySelectorAll('.sidenav .nav-item')) el.classList.toggle('active', el.id === id);
};
window.addEventListener('hashchange', syncNav);
syncNav();
const syncNotifyTip = () => { notifyToggle.parentElement.dataset.tip = notifyToggle.checked ? 'Desktop notifications: on' : 'Desktop notifications: off'; };
notifyToggle.addEventListener('change', syncNotifyTip);
const currentServer = () => { const k = keyFromHash(); return k === 'overview' || k === BACKUP || k === CLONE ? '' : k; };
document.getElementById('run-btn').addEventListener('click', () => openRunMany(state.servers, state.snaps, currentServer() ? [currentServer()] : []));
document.getElementById('clone-btn').addEventListener('click', () => openCloneFor(currentServer()));
// Clone containers: the copy runs in a terminal on the target server's tab.
function cloneCtx() {
  const showServer = (serverId) => {
    location.hash = hashFor(serverId);
    tabs.activate(serverId);
  };
  return {
    servers: state.servers, snaps: state.snaps,
    runTask: (serverId, task) => {
      showServer(serverId);
      openTaskFor(serverId, task);
    },
    openServer: showServer,
    // A container just created may not be in the last snapshot yet: the log only needs its name.
    openLogs: (serverId, name) => {
      showServer(serverId);
      const snap = state.snaps.get(serverId);
      if (snap) openLogs(snap, snap.docker?.containers?.find((c) => c.name === name) || { name, state: 'running' });
    },
  };
}
// Opens (or switches to) the Clone tab; preset starts a clone from that server.
function openCloneFor(preset) {
  location.hash = hashFor(CLONE);
  tabs.activate(CLONE);
  if (preset) tabs.viewOf(CLONE)?.preset(preset);
}
setBadgeListener(() => tabs?.renderStrip());
initCloneJobs(document.getElementById('clone-btn'));
document.getElementById('snippets-btn').addEventListener('click', () => openSnippets(state.servers, currentServer()));
document.getElementById('activity-btn').addEventListener('click', () => openActivity(state.servers, currentServer()));
initBackupButton(document.getElementById('db-btn'), () => openBackupTab(), () => tabs?.renderStrip());
// Opens (or switches to) the Backup & Restore tab; preset fills the new-job form.
function openBackupTab(preset) {
  location.hash = hashFor(BACKUP);
  tabs.activate(BACKUP);
  if (preset) backupNewJob(preset);
}
const termSnippets = document.getElementById('term-snippets');
termSnippets.addEventListener('click', (e) => snippetMenu(e, termSnippets, currentServer(), state.servers, (s) => {
  if (!pasteToTerminal(s.command)) toast('Open a terminal first', true);
}));
// After a task: refresh what it changed.
document.addEventListener('task:exit', (e) => {
  const { key, task } = e.detail;
  if (task.kind.startsWith('compose:')) call('Refresh', key);
  if (task.kind === 'upgrade') call('CheckMaintenance', key).catch(() => {});
});
setAlertSettingsHandler(() => state.settings, (next) => { state.settings = next; });

initLogs();
localizeShortcuts(); // ⌘ instead of Ctrl in the tooltips of index.html on a Mac
initTerminals();
initDock({ snapshot: (id) => state.snaps.get(id) });
// Sticky offsets: the tab strip sits under the top bar, a server header under both (heights measured, not guessed).
{
  const topbar = document.querySelector('.topbar');
  const tabbar = document.getElementById('tabs');
  let stickTop = 0;
  const measure = () => {
    stickTop = topbar.offsetHeight + (topbar.contains(tabbar) ? 0 : tabbar.offsetHeight); // the tabs sit in the top bar
    document.documentElement.style.setProperty('--topbar-h', `${topbar.offsetHeight}px`);
    document.documentElement.style.setProperty('--stick-top', `${stickTop}px`);
    markStuck();
  };
  // A line under the server header only while it is pinned (content scrolls beneath it).
  const markStuck = () => {
    for (const el of document.querySelectorAll('.detail-head')) {
      el.classList.toggle('stuck', window.scrollY > 0 && el.offsetParent !== null && el.getBoundingClientRect().top <= stickTop + 1);
    }
  };
  const ro = new ResizeObserver(measure);
  ro.observe(topbar);
  ro.observe(tabbar);
  window.addEventListener('scroll', markStuck, { passive: true });
  window.addEventListener('hashchange', () => requestAnimationFrame(markStuck));
}

boot().catch((err) => toast(`Failed to start: ${err.message}`, true));
