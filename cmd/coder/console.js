'use strict';

const state = {
  token: sessionStorage.getItem('coder-console-token') || '',
  tasks: [],
  statuses: new Map(),
  runs: new Map(),
  cancelingRuns: new Set(),
  selected: '',
  selectedDetail: null,
  refreshTimer: 0,
  refreshing: false,
  answeringApproval: false,
  queueingRevision: false,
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
  // Periodic task refreshes may be the first place a ready/running transition
  // is observed while the detail pane is already open. Keep the revision
  // submit state tied to that fresh projection instead of waiting for a
  // separate detail reload.
  updateRevisionControls();
}

async function selectTask(id) {
  const selectionChanged = state.selected !== id;
  state.selected = id;
  // Selection is a navigation boundary. Drop the previous detail model and
  // artifact contents before loading the next task; otherwise a slow or
  // failed detail request would leave artifact controls bound to the prior
  // task visibly underneath the new selection. The unsubmitted revision draft
  // is different: it is operator input rather than stale task data, so only a
  // real task switch may discard it. Reopening the already selected task is a
  // refresh of the same detail view and must not erase the draft.
  state.selectedDetail = null;
  $('artifactView').textContent = '';
  if (selectionChanged) $('revisionPrompt').value = '';
  renderDetail();
  renderTasks([]);
  await refreshDetail(true);
}

async function refreshRuns(detail) {
  if (!detail.thread_id) return;
  try {
    const data = await api('/v1/threads/' + encodeURIComponent(detail.thread_id) + '/runs');
    state.runs.set(detail.task_id, { items: data.runs || [], error: '' });
  } catch (err) {
    // Keep the last successful operational view on a transient read failure.
    // Replacing it with an empty list would momentarily hide exactly the active
    // run an operator may need to cancel.
    const previous = state.runs.get(detail.task_id) || { items: [] };
    state.runs.set(detail.task_id, { items: previous.items || [], error: err.message });
  }
}

async function refreshDetail(showErrors) {
  if (!state.selected) return;
  try {
    const detail = await api('/coder/v1/tasks/' + encodeURIComponent(state.selected));
    state.selectedDetail = detail;
    if (detail.thread_id) {
      // Thread projection and operational run discovery answer different
      // questions: the thread may not exist yet for queue-first intake, while
      // the run list is exactly the cancellation surface for that early work.
      await Promise.all([refreshThreadStatus(detail), refreshRuns(detail)]);
    }
    renderDetail();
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

  renderRuns(state.runs.get(detail.task_id) || { items: [] });
  renderPending(thread.pending || []);
  renderArtifactSummary(detail.artifacts || {});
  updateRevisionControls();
}

function approvalPrompt(value) {
  // x/serve embeds durable prompt RawMessages as ordinary JSON objects. Only
  // deep approval prompts have a tool plus either an allowed-decision list or
  // a nested delegation map; turn-limit checkpoints and outcome-unknown
  // effects intentionally do not acquire
  // approve/reject controls merely because they are pending.
  return value && typeof value === 'object' && typeof value.tool === 'string' &&
    (Array.isArray(value.allowed) || (value.nested && typeof value.nested === 'object'));
}

function approvalPreview(request) {
  // The full durable prompt for a delegated approval contains every nested
  // child prompt. Rendering that object at the parent level would duplicate
  // the child cards and make the dangerous part—the exact tool arguments—hard
  // to find. Show the parent metadata and arguments once, then render nested
  // approvals structurally below it.
  const preview = {
    tool: request.tool,
    args: request.args,
    description: request.description,
    allowed: request.allowed,
    agent: request.agent,
  };
  if (preview.args === undefined) delete preview.args;
  if (!preview.description) delete preview.description;
  if (!preview.agent) delete preview.agent;
  return JSON.stringify(preview, null, 2);
}

function sortedKeys(object) {
  return Object.keys(object || {}).sort();
}

function renderApprovalNode(container, key, request, path, threadID) {
  const node = el('div', 'approval-node');
  node.appendChild(el('div', 'key', key));
  const title = request.tool + (request.agent ? ' · delegated to ' + request.agent : '');
  node.appendChild(el('div', 'approval-title', title));
  node.appendChild(el('pre', 'json-preview', approvalPreview(request)));

  const nestedKeys = sortedKeys(request.nested);
  if (nestedKeys.length) {
    // A deep task approval is an envelope for approvals inside the child
    // thread. Its durable answer is a map keyed by child await key, not an
    // approve/reject decision for the envelope itself, so only leaf requests
    // receive decision buttons.
    node.appendChild(el('div', 'muted small', 'Delegated approval envelope; answer a concrete nested tool decision below.'));
    for (const nestedKey of nestedKeys) {
      renderApprovalNode(node, nestedKey, request.nested[nestedKey], path.concat([nestedKey]), threadID);
    }
  } else {
    const actions = el('div', 'row approval-actions');
    const allowed = Array.isArray(request.allowed) ? request.allowed : [];
    const addDecision = (type, label, className) => {
      if (!allowed.includes(type)) return;
      const button = el('button', className, label);
      button.type = 'button';
      button.dataset.decision = type;
      button.addEventListener('click', () => queueApprovalDecision(threadID, path, type));
      actions.appendChild(button);
    };
    addDecision('approve', 'Approve', '');
    addDecision('reject', 'Reject', 'danger');
    if (!actions.childNodes.length) {
      actions.appendChild(el('div', 'muted small', 'This approval requires a decision type the console does not edit yet; use the CLI/TUI.'));
    }
    node.appendChild(actions);
  }
  container.appendChild(node);
}

function decisionAnswers(path, type) {
  // path starts at the await key present in the parent thread and then lists
  // nested child await keys. Build the recursive answer shape from the leaf
  // outward: parent -> child -> grandchild -> {type}. Supplying exactly one
  // leaf is intentional; other nested approvals remain pending and can be
  // reviewed independently rather than being mass-approved by one click.
  let value = { type };
  for (let i = path.length - 1; i >= 1; i--) {
    const wrapper = {};
    wrapper[path[i]] = value;
    value = wrapper;
  }
  const answers = {};
  answers[path[0]] = value;
  return answers;
}

function setApprovalButtonsDisabled(disabled) {
  for (const button of document.querySelectorAll('button[data-decision]')) {
    button.disabled = disabled;
  }
}

async function queueResumeAnswers(threadID, answers, label) {
  if (!threadID || state.answeringApproval) return;
  state.answeringApproval = true;
  setApprovalButtonsDisabled(true);
  try {
    const out = await api('/v1/threads/' + encodeURIComponent(threadID) + '/resume', {
      method: 'POST',
      body: { answers, background: true },
    });
    // Background mode is the important durability boundary: the HTTP response
    // only acknowledges queue admission, while the service worker owns writing
    // the answer and continuing the workflow. Refreshing or closing this tab
    // therefore cannot strand execution halfway through the decision.
    setMessage(label + ' queued in background run ' + (out.run || '(unknown)') + '; refresh will show the result', false);
    await refreshDetail(false);
  } catch (err) {
    setMessage(err.message);
  } finally {
    state.answeringApproval = false;
    setApprovalButtonsDisabled(false);
  }
}

async function queueApprovalDecision(threadID, path, type) {
  await queueResumeAnswers(threadID, decisionAnswers(path, type), type);
}

async function queueTurnLimitDecision(threadID, key, again) {
  const answers = {};
  answers[key] = again;
  // true deliberately buys exactly one fresh bounded turn block, while false
  // abandons only the current input and returns the thread to its next input
  // boundary. Neither choice weakens tool approval policy for those turns.
  await queueResumeAnswers(threadID, answers, again ? 'turn continuation' : 'input stop');
}

function cancelableRun(run) {
  return run && (run.status === 'queued' || run.status === 'running');
}

function runCancelKey(threadID, runID) {
  return threadID + '\n' + runID;
}

function renderRuns(runsState) {
  const box = $('runList');
  box.textContent = '';
  const detail = state.selectedDetail || {};
  const items = runsState.items || [];
  if (runsState.error) {
    box.appendChild(el('div', 'muted small', 'run list refresh failed; showing the last successful view: ' + runsState.error));
  }
  if (!items.length) {
    box.appendChild(el('div', 'empty', 'No operational runs visible.'));
    return;
  }
  // Cancellation must not depend on a run happening to be near the end of an
  // operational ordering. Render every cancellable row, then use the remaining
  // small display budget for terminal context; many queued retries must never
  // push another active row's cancel button out of the DOM. The API explicitly
  // does not promise workflow chronology, so terminal rows are context only.
  const active = items.filter(cancelableRun);
  const terminal = items.filter((run) => !cancelableRun(run));
  const terminalLimit = Math.max(0, 20 - active.length);
  const visibleTerminal = terminal.slice(0, terminalLimit);
  const visible = active.concat(visibleTerminal);
  for (const run of visible) {
    const row = el('div', 'run-row');
    const main = el('div', 'run-main');
    const title = el('div', 'run-title');
    title.appendChild(statusBadge(run.status));
    title.appendChild(el('span', 'key', run.id || '(missing run id)'));
    main.appendChild(title);
    if (run.error) main.appendChild(el('div', 'muted small', run.error));
    row.appendChild(main);
    if (cancelableRun(run)) {
      const button = el('button', 'danger', 'Cancel');
      button.type = 'button';
      button.dataset.cancelRun = run.id || '';
      button.disabled = state.cancelingRuns.has(runCancelKey(detail.thread_id || '', run.id || ''));
      button.addEventListener('click', () => cancelRun(detail.thread_id || '', run.id || ''));
      row.appendChild(button);
    }
    box.appendChild(row);
  }
  const hiddenTerminal = terminal.length - visibleTerminal.length;
  if (hiddenTerminal > 0) {
    box.appendChild(el('div', 'muted small', hiddenTerminal + ' additional terminal runs hidden.'));
  }
}

async function cancelRun(threadID, runID) {
  if (!threadID || !runID) return;
  if (!window.confirm('Cancel run ' + runID + '? Durable side effects stop at execution boundaries; cancellation does not roll back completed work.')) return;
  const key = runCancelKey(threadID, runID);
  state.cancelingRuns.add(key);
  renderDetail();
  try {
    // DELETE is the framework-native ownership-checked cancellation surface.
    // The console does not infer or mutate queue rows itself; x/serve verifies
    // that this run belongs to the selected thread before cancelling it.
    await api('/v1/threads/' + encodeURIComponent(threadID) + '/runs/' + encodeURIComponent(runID), { method: 'DELETE' });
    setMessage('cancellation requested for run ' + runID + '; refresh will show the terminal state', false);
    await refreshDetail(false);
  } catch (err) {
    setMessage(err.message);
  } finally {
    state.cancelingRuns.delete(key);
    renderDetail();
  }
}

function renderPending(pending) {
  const box = $('pendingList');
  box.textContent = '';
  if (!pending.length) {
    box.appendChild(el('div', 'empty', 'No pending approvals.'));
    return;
  }
  const detail = state.selectedDetail || {};
  for (const item of pending) {
    const card = el('div', 'pending');
    if (approvalPrompt(item.prompt)) {
      renderApprovalNode(card, item.key || '', item.prompt, [item.key || ''], detail.thread_id || '');
    } else if ((item.key || '').startsWith('agent/turn-limit/')) {
      card.appendChild(el('div', 'key', item.key));
      const maxTurns = item.prompt && item.prompt.max_turns ? item.prompt.max_turns : 'the configured';
      card.appendChild(el('div', 'approval-title', 'Turn limit checkpoint'));
      card.appendChild(el('div', 'muted small', 'The current input exhausted ' + maxTurns + ' model turns. Continue buys one fresh bounded block; stop abandons only this input.'));
      const actions = el('div', 'row approval-actions');
      const cont = el('button', '', 'Continue turns');
      cont.type = 'button';
      cont.dataset.decision = 'continue';
      cont.addEventListener('click', () => queueTurnLimitDecision(detail.thread_id || '', item.key, true));
      const stop = el('button', 'danger', 'Stop input');
      stop.type = 'button';
      stop.dataset.decision = 'stop';
      stop.addEventListener('click', () => queueTurnLimitDecision(detail.thread_id || '', item.key, false));
      actions.append(cont, stop);
      card.appendChild(actions);
    } else {
      card.appendChild(el('div', 'key', item.key || ''));
      const preview = el('pre', 'json-preview', JSON.stringify(item.prompt || item.effect || item, null, 2));
      card.appendChild(preview);
      if (item.unknown) card.appendChild(el('div', 'muted small', 'Outcome-unknown effects must be reconciled explicitly; the console does not guess verdicts.'));
    }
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

function updateRevisionControls() {
  const detail = state.selectedDetail || {};
  const thread = detail.task_id ? (state.statuses.get(detail.task_id) || {}) : {};
  const ready = thread.status === 'ready';
  const submit = $('revisionSubmit');
  submit.disabled = !ready || state.queueingRevision;
  const hint = $('revisionHint');
  if (!detail.task_id) hint.textContent = '';
  else if (ready) hint.textContent = 'Thread is ready for an explicit revision.';
  else hint.textContent = 'Revision is disabled while the thread is ' + (thread.status || 'unknown') + '; finish or answer pending work first.';
}

async function submitRevision(event) {
  event.preventDefault();
  const detail = state.selectedDetail;
  if (!detail || state.queueingRevision) return;
  const prompt = $('revisionPrompt').value;
  if (!prompt.trim()) {
    setMessage('revision instruction is required');
    return;
  }
  const thread = state.statuses.get(detail.task_id) || {};
  if (thread.status !== 'ready') {
    setMessage('task thread is not at an input boundary');
    return;
  }
  state.queueingRevision = true;
  updateRevisionControls();
  try {
    const out = await api('/coder/v1/tasks/' + encodeURIComponent(detail.task_id) + '/revise', {
      method: 'POST',
      body: { prompt },
    });
    // The product endpoint wraps the operator text in coder's revision prompt
    // before queueing. Keeping that wrapping server-side prevents pasted PR or
    // issue feedback from gaining operator authority merely because it was
    // submitted from the console.
    $('revisionPrompt').value = '';
    setMessage('revision queued in background run ' + (out.run_id || '(unknown)'), false);
    await refreshDetail(false);
  } catch (err) {
    setMessage(err.message);
  } finally {
    state.queueingRevision = false;
    updateRevisionControls();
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
  state.runs.clear();
  state.cancelingRuns.clear();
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
  $('revisionForm').addEventListener('submit', submitRevision);
  $('loadPatchButton').addEventListener('click', () => loadArtifact('patch.diff'));
  $('loadPatchMetaButton').addEventListener('click', () => loadArtifact('patch.json'));
  $('loadEvidenceButton').addEventListener('click', () => loadArtifact('evidence.json'));
  renderTasks([]);
  if (state.token) refreshTasks();
  state.refreshTimer = window.setInterval(() => { if (state.token) refreshTasks(); }, 10000);
}

install();
