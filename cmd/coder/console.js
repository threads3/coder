'use strict';

const state = {
  token: sessionStorage.getItem('coder-console-token') || '',
  tasks: [],
  statuses: new Map(),
  selected: '',
  selectedDetail: null,
  refreshTimer: 0,
  refreshing: false,
};

const $ = (id) => document.getElementById(id);

function loopbackHost() {
  const h = location.hostname;
  return h === 'localhost' || h === '::1' || h === '[::1]' || /^127\./.test(h);
}

function setMessage(text, isError = true) {
  const el = $('message');
  el.textContent = text || '';
  el.style.color = isError ? '#991b1b' : '#166534';
}

async function api(path, options = {}) {
  if (!state.token) throw new Error('paste the operator token first');
  if (location.protocol === 'http:' && !loopbackHost()) {
    throw new Error('refusing to send a bearer token over non-loopback plain HTTP');
  }
  const headers = { Authorization: 'Bearer ' + state.token };
  let body;
  if (options.body !== undefined) {
    headers['Content-Type'] = 'application/json';
    body = JSON.stringify(options.body);
  }
  const response = await fetch(path, { method: options.method || 'GET', headers, body });
  if (!response.ok) {
    let message = response.status + ' ' + response.statusText;
    try {
      const data = await response.json();
      if (data.error) message = data.error;
    } catch (_) {}
    throw new Error(message);
  }
  if (response.status === 204) return null;
  return response.json();
}

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function statusBadge(status) {
  const badge = el('span', 'badge ' + (status || 'unknown'), status || 'unknown');
  return badge;
}

function taskLabel(task) {
  if (task.issue_number) return '#' + task.issue_number + ' ' + (task.issue_title || '');
  return task.issue_title || task.task_id;
}

async function refreshThreadStatus(task) {
  if (!task.thread_id) return;
  try {
    const thread = await api('/v1/threads/' + encodeURIComponent(task.thread_id));
    state.statuses.set(task.task_id, thread);
  } catch (err) {
    state.statuses.set(task.task_id, { status: 'unavailable', error: err.message, pending: [] });
  }
}

async function refreshTasks() {
  if (!state.token || state.refreshing) return;
  state.refreshing = true;
  try {
    const data = await api('/coder/v1/tasks');
    state.tasks = data.tasks || [];
    renderTasks(data.warnings || []);
    await Promise.all(state.tasks.filter((task) => task.thread_id).map(refreshThreadStatus));
    renderTasks(data.warnings || []);
    if (state.selected) await refreshDetail(false);
    setMessage('', false);
  } catch (err) {
    setMessage(err.message);
  } finally {
    state.refreshing = false;
  }
}

function renderTasks(warnings) {
  const warningBox = $('taskWarnings');
  warningBox.textContent = warnings.length ? warnings.join('\n') : '';
  const rows = $('taskRows');
  rows.textContent = '';
  if (!state.tasks.length) {
    const tr = el('tr');
    const td = el('td', 'empty', 'No tasks recorded.');
    td.colSpan = 4;
    tr.appendChild(td);
    rows.appendChild(tr);
    return;
  }
  for (const task of state.tasks) {
    const tr = el('tr');
    if (task.task_id === state.selected) tr.classList.add('selected');
    tr.addEventListener('click', () => selectTask(task.task_id));

    const id = el('td');
    const open = el('button', 'secondary open-task', 'Open');
    open.type = 'button';
    open.addEventListener('click', (event) => {
      event.stopPropagation();
      selectTask(task.task_id);
    });
    id.appendChild(open);
    id.appendChild(el('div', 'key', task.task_id));
    id.appendChild(el('div', 'muted', task.in_place ? 'in-place' : 'worktree'));

    const status = el('td');
    const thread = state.statuses.get(task.task_id);
    status.appendChild(statusBadge(thread && thread.status ? thread.status : (task.thread_id ? 'loading' : 'no thread')));
    const pendingCount = thread && Array.isArray(thread.pending) ? thread.pending.length : 0;
    if (pendingCount) status.appendChild(el('div', 'muted', pendingCount + ' pending'));

    const issue = el('td');
    issue.appendChild(el('div', '', taskLabel(task)));
    issue.appendChild(el('div', 'muted', (task.model || 'default model') + ' · ' + (task.approval_mode || 'default mode')));

    const registered = el('td', '', task.registered ? 'yes' : 'no');
    tr.append(id, status, issue, registered);
    rows.appendChild(tr);
  }
}

async function selectTask(id) {
  state.selected = id;
  // Selection is a navigation boundary. Drop the previous detail model and
  // artifact contents before loading the next task; otherwise a slow or
  // failed detail request would leave artifact controls bound to the prior
  // task visibly underneath the new selection.
  state.selectedDetail = null;
  $('artifactView').textContent = '';
  renderDetail();
  renderTasks([]);
  await refreshDetail(true);
}

async function refreshDetail(showErrors) {
  if (!state.selected) return;
  try {
    const detail = await api('/coder/v1/tasks/' + encodeURIComponent(state.selected));
    state.selectedDetail = detail;
    renderDetail();
    if (detail.thread_id) {
      const thread = await api('/v1/threads/' + encodeURIComponent(detail.thread_id));
      state.statuses.set(detail.task_id, thread);
      renderDetail();
    }
  } catch (err) {
    if (showErrors) setMessage(err.message);
  }
}

function metaRow(dl, name, value) {
  if (value === undefined || value === null || value === '') return;
  dl.appendChild(el('dt', '', name));
  dl.appendChild(el('dd', '', String(value)));
}

function renderDetail() {
  const detail = state.selectedDetail;
  $('detailEmpty').classList.toggle('hidden', !!detail);
  $('detailContent').classList.toggle('hidden', !detail);
  if (!detail) return;
  const thread = state.statuses.get(detail.task_id) || {};
  const dl = $('detailMeta');
  dl.textContent = '';
  metaRow(dl, 'task', detail.task_id);
  metaRow(dl, 'status', (thread.status || 'unknown') + (thread.pending && thread.pending.length ? ' · ' + thread.pending.length + ' pending' : ''));
  metaRow(dl, 'thread', detail.thread_id);
  metaRow(dl, 'repository', detail.repository);
  metaRow(dl, 'workspace', detail.workspace);
  metaRow(dl, 'model', detail.model);
  metaRow(dl, 'approval mode', detail.approval_mode);
  metaRow(dl, 'issue', detail.issue_url);
  metaRow(dl, 'published', detail.published_url);
  metaRow(dl, 'registered', detail.registered ? 'yes' : 'no');

  renderPending(thread.pending || []);
  renderArtifactSummary(detail.artifacts || {});
}

function renderPending(pending) {
  const box = $('pendingList');
  box.textContent = '';
  if (!pending.length) {
    box.appendChild(el('div', 'empty', 'No pending approvals.'));
    return;
  }
  for (const item of pending) {
    const card = el('div', 'pending');
    card.appendChild(el('div', 'key', item.key || ''));
    const preview = el('pre', 'json-preview', JSON.stringify(item.prompt || item.effect || item, null, 2));
    card.appendChild(preview);
    box.appendChild(card);
  }
}

function renderArtifactSummary(artifacts) {
  const box = $('artifactSummary');
  box.textContent = '';
  const patch = artifacts.patch || {};
  const evidence = artifacts.evidence || {};
  const lines = [];
  lines.push(patch.available
    ? 'patch: ' + (patch.empty ? 'empty' : patch.files + ' files') + ', ' + patch.size_bytes + ' bytes, ' + patch.excluded_files + ' excluded'
    : 'patch: unavailable');
  lines.push(evidence.available
    ? 'evidence: ' + evidence.successful_commands + ' successful / ' + evidence.attempted_commands + ' attempted / ' + evidence.pending_commands + ' pending, false claims ' + evidence.false_claims
    : 'evidence: unavailable');
  if (artifacts.artifact_errors) lines.push('artifact errors: ' + artifacts.artifact_errors);
  box.appendChild(el('div', 'muted', lines.join('\n')));
  box.style.whiteSpace = 'pre-wrap';
}

async function loadArtifact(name) {
  const detail = state.selectedDetail;
  if (!detail) return;
  const view = $('artifactView');
  view.textContent = 'loading…';
  try {
    if (!state.token) throw new Error('paste the operator token first');
    const response = await fetch('/coder/v1/tasks/' + encodeURIComponent(detail.task_id) + '/artifacts/' + encodeURIComponent(name), {
      headers: { Authorization: 'Bearer ' + state.token },
    });
    if (!response.ok) {
      let message = response.status + ' ' + response.statusText;
      try {
        const data = await response.json();
        if (data.error) message = data.error;
      } catch (_) {}
      throw new Error(message);
    }
    let text = await response.text();
    if (text.length > 200000) text = text.slice(0, 200000) + '\n… truncated in console; use the task artifact file for the complete content …\n';
    view.textContent = text || '(empty artifact)';
  } catch (err) {
    view.textContent = err.message;
  }
}

async function scanTasks() {
  try {
    const out = await api('/coder/v1/tasks/scan', { method: 'POST' });
    setMessage('scan completed: ' + out.registered + ' newly registered of ' + out.scanned + ' scanned', false);
    await refreshTasks();
  } catch (err) {
    setMessage(err.message);
  }
}

async function submitIntake(event) {
  event.preventDefault();
  const form = event.currentTarget;
  const data = new FormData(form);
  const body = {
    repo: String(data.get('repo') || '').trim(),
    prompt: String(data.get('prompt') || ''),
    issue_url: String(data.get('issue_url') || '').trim(),
    model: String(data.get('model') || '').trim(),
    approval_mode: String(data.get('approval_mode') || '').trim(),
  };
  if (!body.prompt.trim()) delete body.prompt;
  if (!body.issue_url) delete body.issue_url;
  if (!body.model) delete body.model;
  if (!body.approval_mode) delete body.approval_mode;
  const result = $('intakeResult');
  const submit = form.querySelector('button[type="submit"]');
  // Intake creates durable workspace state before it returns, so there is no
  // client-side idempotency key that can make a second concurrent POST cheap
  // or invisible. Disable the one submit control for the duration of the
  // admission request instead of letting a double-click create two tasks.
  submit.disabled = true;
  try {
    const out = await api('/coder/v1/tasks/intake', { method: 'POST', body });
    result.classList.remove('hidden');
    result.textContent = JSON.stringify(out, null, 2);
    form.reset();
    setMessage('task queued', false);
    await refreshTasks();
    if (out.task_id) selectTask(out.task_id);
  } catch (err) {
    setMessage(err.message);
  } finally {
    submit.disabled = false;
  }
}

function saveToken() {
  state.token = $('tokenInput').value.trim();
  if (state.token) sessionStorage.setItem('coder-console-token', state.token);
  else sessionStorage.removeItem('coder-console-token');
  $('tokenInput').value = '';
  refreshTasks();
}

function clearToken() {
  state.token = '';
  sessionStorage.removeItem('coder-console-token');
  state.tasks = [];
  state.statuses.clear();
  state.selected = '';
  state.selectedDetail = null;
  renderTasks([]);
  renderDetail();
  setMessage('token cleared', false);
}

function install() {
  $('saveTokenButton').addEventListener('click', saveToken);
  $('clearTokenButton').addEventListener('click', clearToken);
  $('refreshButton').addEventListener('click', refreshTasks);
  $('scanButton').addEventListener('click', scanTasks);
  $('intakeForm').addEventListener('submit', submitIntake);
  $('loadPatchButton').addEventListener('click', () => loadArtifact('patch.diff'));
  $('loadPatchMetaButton').addEventListener('click', () => loadArtifact('patch.json'));
  $('loadEvidenceButton').addEventListener('click', () => loadArtifact('evidence.json'));
  renderTasks([]);
  if (state.token) refreshTasks();
  state.refreshTimer = window.setInterval(() => { if (state.token) refreshTasks(); }, 10000);
}

install();
