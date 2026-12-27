'use strict';

const namespacesEl = document.getElementById('namespaces');
const totalEl = document.getElementById('total-bytes');
const namespaceCountEl = document.getElementById('namespace-count');
const cleanupPolicyEl = document.getElementById('cleanup-policy');
const cleanupStateEl = document.getElementById('cleanup-state');
const statusEl = document.getElementById('status');

const confirmDialog = document.getElementById('confirm-dialog');
const confirmForm = document.getElementById('confirm-form');
const confirmTitle = document.getElementById('confirm-title');
const confirmMessage = document.getElementById('confirm-message');
const confirmNameWrap = document.getElementById('confirm-name-wrap');
const confirmNameTarget = document.getElementById('confirm-name-target');
const confirmNameInput = document.getElementById('confirm-name');
const confirmError = document.getElementById('confirm-error');
const confirmButton = document.getElementById('confirm-button');

const nsState = new Map();
let busy = false;
let pendingConfirm = null;
let cleanupFormSeq = 0;

const DEFAULT_CLEANUP_DAYS = 30;
const DEFAULT_CLEANUP_KEEP = 10;
const MAX_CLEANUP_DAYS = 36500;
const MAX_CLEANUP_KEEP = 100000;
const dateTimeFormatter = new Intl.DateTimeFormat(undefined, {
  dateStyle: 'medium',
  timeStyle: 'medium',
});

function el(tag, props = {}, ...children) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(props)) {
    if (value === undefined || value === null || value === false) continue;
    if (key === 'className') {
      node.className = value;
    } else if (key === 'text') {
      node.textContent = value;
    } else if (key === 'dataset') {
      Object.assign(node.dataset, value);
    } else {
      node.setAttribute(key, value === true ? '' : String(value));
    }
  }
  for (const child of children) {
    if (child === undefined || child === null) continue;
    node.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return node;
}

function actionButton(label, action, dataset = {}, className = 'btn') {
  return el('button', {
    type: 'button',
    className,
    text: label,
    dataset: { action, ...dataset },
  });
}

function numberInput(name, value, min, max, id) {
  return el('input', {
    id,
    type: 'number',
    name,
    value,
    min,
    max,
    step: 1,
    inputmode: 'numeric',
    required: true,
    autocomplete: 'off',
  });
}

function cleanupForm(ns, repo) {
  const idPrefix = `cleanup-${++cleanupFormSeq}`;
  return el(
    'form',
    {
      className: 'cleanup-form',
      action: '/api/tags/cleanup',
      method: 'post',
      dataset: { ns, repo },
      'aria-label': `清理 ${repo} 的旧标签`,
    },
    el(
      'label',
      { className: 'cleanup-label', for: `${idPrefix}-days` },
      '清理 ',
      numberInput('days', DEFAULT_CLEANUP_DAYS, 1, MAX_CLEANUP_DAYS, `${idPrefix}-days`),
      ' 天前未被拉取的标签，',
    ),
    el(
      'label',
      { className: 'cleanup-label', for: `${idPrefix}-keep` },
      '至少保留最新 ',
      numberInput('keep', DEFAULT_CLEANUP_KEEP, 0, MAX_CLEANUP_KEEP, `${idPrefix}-keep`),
      ' 个',
    ),
    el('button', { type: 'submit', className: 'btn small' }, '清理旧标签'),
  );
}

function formatBytes(bytes) {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let value = bytes;
  let index = 0;
  while (value >= 1024 && index < units.length - 1) {
    value /= 1024;
    index += 1;
  }
  return `${index === 0 ? value : value.toFixed(1)} ${units[index]}`;
}

function setStatus(message, kind = 'info') {
  statusEl.className = `status${kind === 'info' ? '' : ` ${kind}`}`;
  statusEl.textContent = message;
  statusEl.hidden = message === '';
}

function showError(err) {
  setStatus(err && err.message ? err.message : String(err), 'error');
}

async function api(path, options = {}) {
  const response = await fetch(path, options);
  let data = null;
  try {
    data = await response.json();
  } catch {
    data = null;
  }
  if (!response.ok) {
    const message = data && data.error && data.error.message
      ? data.error.message
      : `请求失败（HTTP ${response.status}）`;
    throw new Error(message);
  }
  return data;
}

function postJSON(path, body) {
  return api(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
}

async function runBusy(fn) {
  if (busy) {
    setStatus('已有操作进行中，请稍候…', 'warn');
    return undefined;
  }
  busy = true;
  try {
    return await fn();
  } catch (err) {
    showError(err);
    return undefined;
  } finally {
    busy = false;
  }
}

function askConfirm({ title, message, requireName = null, confirmLabel = '删除', onConfirm }) {
  if (busy) {
    setStatus('已有操作进行中，请稍候…', 'warn');
    return;
  }
  pendingConfirm = { requireName, onConfirm };
  confirmTitle.textContent = title;
  confirmMessage.textContent = message;
  confirmNameWrap.hidden = requireName === null;
  confirmNameTarget.textContent = requireName || '';
  confirmNameInput.value = '';
  confirmError.hidden = true;
  confirmError.textContent = '';
  confirmButton.textContent = confirmLabel;
  confirmDialog.returnValue = '';
  confirmDialog.showModal();
}

confirmForm.addEventListener('submit', (event) => {
  if (event.submitter && event.submitter.value === 'cancel') {
    return;
  }
  event.preventDefault();
  if (!pendingConfirm) return;
  if (pendingConfirm.requireName !== null && confirmNameInput.value.trim() !== pendingConfirm.requireName) {
    confirmError.textContent = '输入的名称不匹配，请重新输入。';
    confirmError.hidden = false;
    confirmNameInput.focus();
    return;
  }
  confirmDialog.close('confirm');
});

confirmDialog.addEventListener('close', async () => {
  const pending = pendingConfirm;
  pendingConfirm = null;
  const value = confirmDialog.returnValue;
  confirmDialog.returnValue = '';
  if (value !== 'confirm' || !pending) return;
  await runBusy(async () => {
    await pending.onConfirm();
  });
});

function captureOpenState() {
  const out = [];
  for (const details of namespacesEl.querySelectorAll('details.namespace[open]')) {
    const openRepos = [];
    for (const repo of details.querySelectorAll('details.repo[open]')) {
      openRepos.push(repo.dataset.repo);
    }
    out.push({ ns: details.dataset.ns, openRepos });
  }
  return out;
}

function renderNamespaceCard(info) {
  const metrics = el('span', { className: 'ns-metrics' });
  const badge = el('span', {
    className: 'badge',
    text: info.mode === 'proxy' ? 'proxy 缓存' : 'local 私仓',
  });
  const summary = el(
    'summary',
    {},
    el(
      'span',
      { className: 'summary-title' },
      el('span', { className: 'mono ns-name', text: info.name }),
      badge,
    ),
    metrics,
  );
  const reposEl = el('div', { className: 'repo-list' });
  const toolbar = el(
    'div',
    { className: 'toolbar' },
    actionButton('GC 预览', 'gc-preview', { ns: info.name }),
    actionButton('GC 清理', 'gc-run', { ns: info.name }),
    actionButton('清空此 namespace', 'delete-namespace', { ns: info.name, mode: info.mode }, 'btn danger'),
  );
  const body = el('div', { className: 'ns-body' }, toolbar, reposEl);
  const details = el('details', { className: 'namespace' }, summary, body);
  details.dataset.ns = info.name;
  details.dataset.mode = info.mode;

  const card = { details, reposEl, metrics, loaded: false, loading: false };
  nsState.set(info.name, card);
  card.metrics.textContent = `${info.repositories} 个仓库 · ${formatBytes(info.bytes)}`;

  details.addEventListener('toggle', () => {
    if (details.open && !card.loaded && !card.loading) {
      loadRepositoriesSafe(info.name, card);
    }
  });

  namespacesEl.append(details);
}

async function loadRepositories(ns, card, { openRepos = [] } = {}) {
  if (card.loading) return;
  card.loading = true;
  try {
    const data = await api(`/api/repositories?namespace=${encodeURIComponent(ns)}`);
    card.loaded = true;
    card.reposEl.replaceChildren();
    const repos = data.repositories || [];
    if (repos.length === 0) {
      card.reposEl.append(el('p', { className: 'empty-state', text: '该 namespace 当前没有存储的仓库。' }));
      return;
    }
    const openSet = new Set(openRepos);
    for (const repo of repos) {
      card.reposEl.append(renderRepo(ns, repo, openSet.has(repo)));
    }
  } finally {
    card.loading = false;
  }
}

function loadRepositoriesSafe(ns, card, opts) {
  return loadRepositories(ns, card, opts).catch((err) => {
    card.loaded = false;
    card.reposEl.replaceChildren(el('p', { className: 'empty-state', text: `加载仓库失败：${err.message}` }));
  });
}

function renderRepo(ns, repo, initiallyOpen) {
  const details = el('details', { className: 'repo' });
  details.dataset.repo = repo;
  const tagsEl = el('div', { className: 'tags' });
  const toolbar = el(
    'div',
    { className: 'toolbar' },
    cleanupForm(ns, repo),
    actionButton('删除仓库', 'delete-repo', { ns, repo }, 'btn small danger'),
  );
  const body = el('div', { className: 'repo-body' }, toolbar, tagsEl);
  details.append(el('summary', {}, el('span', { className: 'mono', text: repo })), body);

  let loaded = false;
  let loading = false;
  const load = () => {
    if (loaded || loading) return;
    loading = true;
    api(`/api/tags?namespace=${encodeURIComponent(ns)}&repo=${encodeURIComponent(repo)}`)
      .then((data) => {
        loaded = true;
        renderTags(tagsEl, ns, repo, data);
      })
      .catch((err) => {
        tagsEl.replaceChildren(el('p', { className: 'empty-state', text: `加载标签失败：${err.message}` }));
      })
      .finally(() => {
        loading = false;
      });
  };

  details.addEventListener('toggle', () => {
    if (details.open) load();
  });
  if (initiallyOpen) {
    details.open = true;
    load();
  }
  return details;
}

function formatTime(iso) {
  if (!iso) return null;
  const date = new Date(iso);
  return Number.isNaN(date.getTime()) ? null : dateTimeFormatter.format(date);
}

function timeCell(iso, emptyLabel, label) {
  const formatted = formatTime(iso);
  if (formatted === null) {
    return el('td', { className: 'muted time-cell', dataset: { label }, text: emptyLabel });
  }
  return el(
    'td',
    { className: 'time-cell', dataset: { label } },
    el('time', { datetime: iso, title: iso, text: formatted }),
  );
}

function renderTags(container, ns, repo, data) {
  container.replaceChildren();
  const tags = data.tags || [];
  const details = data.tag_details || [];
  const detailByTag = new Map(details.map((detail) => [detail.tag, detail]));
  if (tags.length === 0) {
    container.append(el('p', { className: 'empty-state', text: '该仓库没有标签（可能存在未打标签的 manifest）。' }));
    return;
  }
  const tbody = el('tbody');
  for (const tag of tags) {
    const detail = detailByTag.get(tag) || { tag };
    const button = actionButton('删除', 'delete-tag', { ns, repo, tag }, 'btn small danger');
    button.setAttribute('aria-label', `删除标签 ${tag}`);
    tbody.append(el(
      'tr',
      {},
      el('th', { scope: 'row', className: 'mono', text: tag }),
      timeCell(detail.pushed_at, '—', '推送时间'),
      timeCell(detail.last_pulled_at, '从未拉取', '最后拉取时间'),
      el('td', { className: 'actions-cell', dataset: { label: '操作' } }, button),
    ));
  }
  const table = el(
    'table',
    {},
    el('caption', { className: 'visually-hidden', text: `${repo} 的标签` }),
    el(
      'thead',
      {},
      el(
        'tr',
        {},
        el('th', { scope: 'col', text: '标签' }),
        el('th', {
          scope: 'col',
          text: '推送时间',
          title: 'local 为推送时间；proxy 缓存中为缓存写入/更新时间',
        }),
        el('th', { scope: 'col', text: '最后拉取时间' }),
        el('th', { scope: 'col', text: '操作' }),
      ),
    ),
    tbody,
  );
  const wrapper = el(
    'div',
    {
      className: 'table-wrapper',
      tabindex: '0',
      role: 'region',
      'aria-label': `${repo} 的标签列表`,
    },
    table,
  );
  container.append(wrapper);
}

async function loadOverview({ preserve = false } = {}) {
  const openState = preserve ? captureOpenState() : [];
  const data = await api('/api/overview');
  totalEl.textContent = formatBytes(data.total_bytes);
  namespacesEl.replaceChildren();
  nsState.clear();

  const namespaces = data.namespaces || [];
  namespaceCountEl.textContent = String(namespaces.length);
  if (namespaces.length === 0) {
    namespacesEl.append(el('p', { className: 'empty-state', text: '没有配置任何 namespace。' }));
    return;
  }
  for (const info of namespaces) {
    renderNamespaceCard(info);
  }
  for (const { ns, openRepos } of openState) {
    const card = nsState.get(ns);
    if (!card) continue;
    card.details.open = true;
    await loadRepositoriesSafe(ns, card, { openRepos });
  }
}

function formatCleanupStatus(status) {
  if (!status) return '策略信息不可用。';
  if (!status.enabled) return '定时清理已关闭，仍可在仓库工具栏手动清理旧标签。';
  const interval = formatInterval(status.interval);
  let message = `每 ${interval}执行一次。proxy 清理 ${status.proxy.days} 天未被拉取的标签；`
    + `local 清理 ${status.local.days} 天未被拉取的标签，且每仓库保留最新 ${status.local.keep} 个标签。`;
  const run = status.last_run;
  if (run) {
    if (run.canceled && run.skipped_reason) {
      message += `\n上次运行已取消：${run.skipped_reason}。`;
    } else if (run.skipped_reason) {
      message += `\n上次运行已跳过：${run.skipped_reason}。`;
    } else {
      const finished = formatTime(run.finished_at) || '未知时间';
      message += `\n上次运行（${finished}）：清理 ${run.deleted} 个标签，失败 ${run.failed} 个，释放 ${formatBytes(run.freed_bytes)}`;
      if (run.canceled) message += '（运行被取消）';
      message += '。';
      const issues = (run.namespaces || []).filter((item) => item.error || item.gc_error);
      if (issues.length > 0) {
        const detail = issues.map((item) => {
          const parts = [item.namespace];
          if (item.gc_error) parts.push(`GC 失败：${item.gc_error}`);
          if (item.error) parts.push(`错误：${item.error}`);
          return parts.join('，');
        }).join('；');
        message += `\n注意：${detail}。`;
      }
    }
  } else {
    message += '\n尚未运行。';
  }
  return message;
}

function formatInterval(raw) {
  if (!raw) return '未知间隔';
  const units = { h: ' 小时', m: ' 分钟', s: ' 秒', ms: ' 毫秒' };
  const pattern = /(\d+(?:\.\d+)?)(ms|h|m|s)/g;
  const parts = [];
  let match;
  while ((match = pattern.exec(raw)) !== null) {
    if (Number(match[1]) === 0) continue;
    parts.push(`${match[1]}${units[match[2]] || match[2]}`);
  }
  return parts.join(' ') || raw;
}

async function loadCleanupStatus() {
  try {
    const status = await api('/api/cleanup/status');
    cleanupStateEl.textContent = status.enabled ? '已启用' : '已关闭';
    cleanupStateEl.dataset.state = status.enabled ? 'on' : 'off';
    cleanupPolicyEl.textContent = formatCleanupStatus(status);
  } catch (err) {
    cleanupStateEl.textContent = '不可用';
    cleanupStateEl.dataset.state = 'error';
    cleanupPolicyEl.textContent = `读取清理策略失败：${err.message}`;
  }
}

async function refreshAll() {
  await Promise.all([loadOverview({ preserve: true }), loadCleanupStatus()]);
}

function deletionStatus(response, label) {
  let message = `${label}，释放 ${formatBytes(response.freed_bytes)}。`;
  let kind = 'info';
  if (response.gc && response.gc.error) {
    message += `\n删除已完成，但垃圾回收失败：${response.gc.error}`;
    kind = 'warn';
  }
  return { message, kind };
}

async function doDelete(payload, label) {
  const response = await postJSON('/api/delete', payload);
  await refreshAll();
  const { message, kind } = deletionStatus(response, label);
  setStatus(message, kind);
}

function formatGCResponse(data) {
  const lines = [];
  for (const result of data.results || []) {
    if (result.error) {
      lines.push(`${result.namespace}：GC 失败 — ${result.error}`);
    } else if (result.dry_run) {
      lines.push(`${result.namespace}：预览完成，当前占用 ${formatBytes(result.before_bytes)}（未删除任何内容）`);
    } else {
      lines.push(`${result.namespace}：释放 ${formatBytes(result.freed_bytes)}（${formatBytes(result.before_bytes)} → ${formatBytes(result.after_bytes)}）`);
    }
  }
  return lines.join('\n') || '没有可处理的 namespace。';
}

async function doGC(ns, dryRun) {
  const response = await postJSON('/api/gc', { namespace: ns || '', dry_run: dryRun });
  await refreshAll();
  const hasErrors = (response.results || []).some((result) => result.error);
  setStatus(formatGCResponse(response), hasErrors ? 'warn' : 'info');
}

function cleanupStatus(response) {
  const deleted = response.deleted || [];
  const failed = response.failed || [];
  let message = `已清理 ${deleted.length} 个标签，释放 ${formatBytes(response.freed_bytes || 0)}。`;
  let kind = 'info';
  if (failed.length > 0) {
    message += `\n${failed.length} 个标签删除失败：${failed.map((f) => `${f.tag}（${f.error}）`).join('；')}`;
    kind = 'warn';
  }
  if (response.gc && response.gc.error) {
    message += `\n删除已完成，但垃圾回收失败：${response.gc.error}`;
    kind = 'warn';
  }
  return { message, kind };
}

async function startCleanup(ns, repo, days, keep) {
  const preview = await runBusy(() => postJSON('/api/tags/cleanup', {
    namespace: ns,
    repository: repo,
    days,
    keep,
    dry_run: true,
  }));
  if (!preview) return;

  const candidates = preview.candidates || [];
  if (candidates.length === 0) {
    setStatus(`没有超过 ${days} 天未被拉取、且不在最新 ${keep} 个之内的标签。`);
    return;
  }
  const names = candidates.map((candidate) => candidate.tag);
  const listed = names.slice(0, 10).join('、') + (names.length > 10 ? ` 等 ${names.length} 个` : '');
  askConfirm({
    title: '清理旧标签？',
    message: `将删除 ${ns} / ${repo} 中 ${names.length} 个超过 ${days} 天未被拉取的标签（至少保留最新 ${keep} 个）：\n${listed}\n随后会执行一次垃圾回收，删除不再被引用的 blob。`,
    confirmLabel: `删除 ${names.length} 个标签`,
    onConfirm: async () => {
      const response = await postJSON('/api/tags/cleanup', {
        namespace: ns,
        repository: repo,
        days,
        keep,
        dry_run: false,
        confirm: true,
      });
      await refreshAll();
      const { message, kind } = cleanupStatus(response);
      setStatus(message, kind);
    },
  });
}

function confirmDeleteTag(ns, repo, tag) {
  askConfirm({
    title: '删除标签？',
    message: `确定删除标签 ${tag}（namespace：${ns}，仓库：${repo}）吗？随后会执行垃圾回收以释放不再被引用的 blob。`,
    confirmLabel: '删除标签',
    onConfirm: async () => {
      await doDelete(
        { scope: 'tag', namespace: ns, repository: repo, tag, confirm: true },
        `已删除标签 ${repo}:${tag}`,
      );
    },
  });
}

function confirmDeleteRepo(ns, repo) {
  askConfirm({
    title: '删除仓库？',
    message: `确定删除仓库 ${repo}（namespace：${ns}）及其全部标签与 manifest 吗？随后会执行垃圾回收以释放不再被引用的 blob。`,
    confirmLabel: '删除仓库',
    onConfirm: async () => {
      await doDelete(
        { scope: 'repository', namespace: ns, repository: repo, confirm: true },
        `已删除仓库 ${ns} / ${repo}`,
      );
    },
  });
}

function confirmClearNamespace(ns, mode) {
  const consequence = mode === 'proxy'
    ? `将清空 ${ns} 的全部缓存内容（仓库与 blob）；后续拉取会重新回源。此操作不可恢复。`
    : `将永久删除 ${ns} 中的全部私有仓库与 blob，且无法恢复。`;
  askConfirm({
    title: '清空 namespace？',
    message: consequence,
    requireName: ns,
    confirmLabel: '清空',
    onConfirm: async () => {
      await doDelete(
        { scope: 'namespace', namespace: ns, confirm: true, confirm_namespace: ns },
        `已清空 namespace ${ns}`,
      );
    },
  });
}

function confirmGC(ns) {
  const scope = ns ? `namespace ${ns}` : '所有 namespace';
  askConfirm({
    title: '执行垃圾回收？',
    message: `将扫描 ${scope}，删除未被任何标签引用的 manifest 与 blob。清理期间请避免并发推送或拉取，失败请求可重试。`,
    confirmLabel: '执行 GC',
    onConfirm: async () => {
      await doGC(ns, false);
    },
  });
}

namespacesEl.addEventListener('submit', (event) => {
  const form = event.target.closest('form.cleanup-form');
  if (!form) return;
  event.preventDefault();

  const { ns, repo } = form.dataset;
  const daysInput = form.elements.namedItem('days');
  const keepInput = form.elements.namedItem('keep');
  const days = Number(daysInput.value);
  const keep = Number(keepInput.value);
  if (!Number.isInteger(days) || days < 1 || days > MAX_CLEANUP_DAYS) {
    setStatus(`清理天数必须是 1–${MAX_CLEANUP_DAYS} 的整数。`, 'error');
    daysInput.focus();
    return;
  }
  if (!Number.isInteger(keep) || keep < 0 || keep > MAX_CLEANUP_KEEP) {
    setStatus(`保留数量必须是 0–${MAX_CLEANUP_KEEP} 的整数。`, 'error');
    keepInput.focus();
    return;
  }
  startCleanup(ns, repo, days, keep);
});

document.addEventListener('click', (event) => {
  const button = event.target.closest('button[data-action]');
  if (!button) return;
  const { action, ns, repo, tag, mode } = button.dataset;

  switch (action) {
    case 'refresh':
      runBusy(async () => {
        await refreshAll();
        setStatus('已刷新。');
      });
      break;
    case 'gc-all-preview':
      runBusy(() => doGC('', true));
      break;
    case 'gc-all-run':
      confirmGC('');
      break;
    case 'gc-preview':
      if (ns) runBusy(() => doGC(ns, true));
      break;
    case 'gc-run':
      if (ns) confirmGC(ns);
      break;
    case 'delete-tag':
      if (ns && repo && tag) confirmDeleteTag(ns, repo, tag);
      break;
    case 'delete-repo':
      if (ns && repo) confirmDeleteRepo(ns, repo);
      break;
    case 'delete-namespace':
      if (ns) confirmClearNamespace(ns, mode);
      break;
    default:
      break;
  }
});

async function init() {
  try {
    await Promise.all([loadOverview(), loadCleanupStatus()]);
  } catch (err) {
    namespacesEl.replaceChildren(el('p', { className: 'empty-state', text: `加载失败：${err.message}` }));
    showError(err);
  }
}

init();
