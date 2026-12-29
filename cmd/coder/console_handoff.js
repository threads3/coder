'use strict';

// A link is a task on a specific installation. In particular, an absent or
// unrecognized service ID must never turn into a link to a local namesake.
function fileHandoffLinks(detail, tasks, localID) {
  const id = detail?.task_id;
  if (!id || !/^[0-9a-f]{64}$/.test(localID)) return [];
  function source(task) {
    const from = task.file_origin;
    if (!/^[0-9a-f]{64}$/.test(from?.service_id) || !/^task-[a-z0-9]+$/.test(from.task_id) ||
        !/^[0-9a-f]{64}$/.test(from.sha256) || !Number.isInteger(from.size) || from.size < 1 || from.size > 2 * 1024 * 1024 ||
        typeof from.name !== 'string' || !from.name || /[\\/]/.test(from.name) || typeof from.turn !== 'string' || !from.turn) return '';
    // Only the two ends of this connection may appear as relatives.
    const host = agentIDs.identity(task.task_id);
    if (host === localID || !!host !== (from.service_id === localID)) return '';
    return agentIDs.qualify(host ? '' : from.service_id, from.task_id);
  }
  const parent = source(detail);
  const links = [];
  for (const row of tasks) {
    const original = row.task_id === parent;
    if (original || source(row) === id) {
      const origin = (original ? detail : row).file_origin;
      links.push({ id:row.task_id, original, origin, title:taskLabel(row), host:agentHosts.location(row.task_id) });
    }
  }
  return links;
}

function createFileHandoff() {
  const dialog = $('handoffDialog');
  const send = $('handoffSend');
  const back = $('handoffBack');
  const retry = $('handoffRetry');
  const target = $('handoffTarget');
  const prompt = $('handoffPrompt');
  const notice = $('handoffNotice');
  const homeNotice = $('gitHomeNotice');
  const checks = $('handoffChecks');
  const storage = spaceStorageKey('coder-handoff-v1');
  const path = '/coder/v1/handoffs';
  const pending = new Map();
  let active;
  let restored = false;

  function addAction(container, detail, file, snapshot) {
    if (teamMode) return;
    if (forwardedConsole || !detail.empty_workspace || detail.input_files?.includes(file) || !filePreview.versions(detail).length) return;
    const caption = agentIDs.identity(detail.task_id) ? t('Continue locally') : t('Continue on a cloud host');
    const b = el('button', 'secondary small-button handoff-file-action', caption);
    b.type = 'button';
    b.setAttribute('aria-haspopup', 'dialog');
    b.prepend(workIcon('handoff'));
    b.onclick = () => {
      if (b.isConnected && detail.task_id === state.selected && state.selectedDetail?.task_id === state.selected) {
        // Some browsers do not focus a button when it is clicked. Give
        // the native dialog a stable return point for both Escape and Cancel.
        b.focus({ preventScroll:true });
        open(detail, file, snapshot());
      }
    };
    container.append(b);
    return b;
  }

  function status(text, danger = false) {
    $('handoffStatus').textContent = text;
    $('handoffStatus').classList.toggle('error', danger);
  }

  function errorText(err) {
    switch (err.code) {
      case 'handoff_unavailable':
        return t('Choose a saved output up to 2 MiB. Original attachments, empty files and protected names cannot be copied.');
      case 'handoff_changed':
        return t('The version or destination changed, or the review expired. Check the file again.');
      case 'handoff_model_changed': case 'model_configuration':
        return t('Check the model on the destination before trying again.');
      case 'agent_intake_paused':
        return t('The host has paused new paired tasks. Existing sessions are available.');
      case 'handoff_invalid': case 'handoff_copy_failed': case 'intake_failed':
        return t('The new workspace was not ready. Your original task is unchanged.');
      case 'intake_conflict':
        return t('This receipt belongs to different input. Your draft is unchanged. Check the session list.');
      default: return agentHosts.message(err);
    }
  }

  function open(detail, file, {turn, blob}) {
    if (dialog.open) return;
    const id = detail.task_id;
    const host = agentIDs.identity(id);
    if (pending.has(id)) {
      notice.querySelector('button')?.focus();
      return;
    }
    if (!host && !agentHosts.peers().length) return agentHosts.open(true);
    const versions = filePreview.versions(detail);
    const version = turn ? versions.find(v => v.boundary_entry === turn) : versions[0];
    if (!version) return setMessage(t('This saved version is no longer available. Choose a different version.'));
    const destination = host ? [''] : agentHosts.peers().sort((a,b) => Number(b.online) - Number(a.online)).map(p => p.id);
    target.replaceChildren(...destination.map(to => new Option(agentHosts.label(to) + (to ? ' · ' + to.slice(0,8) : ''),to || 'local')));
    target.disabled = destination.length === 1;
    const task = agentIDs.original(host,id);
    active = { id, host, turn, blob, selection:{ task_id: task, turn: version.boundary_entry, path:file },
      version: t('Turn {number} · {time}', {number:versions.length - versions.indexOf(version),
        time:new Date(version.created_at).toLocaleString(document.documentElement.lang)}) };
    $('handoffName').textContent = file;
    $('handoffVersion').textContent = agentHosts.label(host) + ' · ' + active.version;
    $('handoffScope').textContent = t('Only this file, its version reference and your new request are copied. Chat history and approvals stay here. The original task is not stopped.');
    prompt.value = '';
    prompt.disabled = false;
    back.textContent = t('Cancel');
    checks.open = false;
    dialog.showModal();
    prompt.focus();
    prepare();
  }

  function current(item) {
    return dialog.open && active === item && state.selected === item.id && state.selectedDetail?.task_id === item.id;
  }

  function update() {
    send.disabled = !active?.review || !prompt.value.trim() || active.busy;
  }

  async function previewDigest(item, signal) {
    if (item.blob) return sha256HexBytes(await item.blob.arrayBuffer());
    // Large or still-loading previews may not have retained their bytes.
    // Compare the selected version (or the current working file) to the
    // sealed copy before enabling the transfer.
    const res = await fetchWorkspaceFile(item.id, item.selection.path, item.turn || '', signal);
    if (Number(res.headers.get('Content-Length')) > 2 * 1024 * 1024) {
      await res.body?.cancel();
      throw new Error(errorText({code:'handoff_unavailable'}));
    }
    return sha256HexBytes(await res.arrayBuffer());
  }

  async function prepare() {
    const item = active;
    if (!item || !current(item) || item.busy) return;
    item.read?.abort();
    const read = item.read = new AbortController();
    const signal = read.signal;
    const local = agentHosts.serviceID();
    const to = target.value === 'local' ? '' : target.value;
    const remote = agentHosts.get(item.host || to);
    const info = to ? remote?.info : state.serviceInfo;
    const selection = item.selection;
    const plan = {selection, source_id:item.host || local, destination_id:to || local, model:info?.default_model};
    item.review = null;
    retry.hidden = checks.hidden = true;
    checks.querySelector('div').replaceChildren();
    $('handoffInfo').textContent = '';
    update();
    status(t('Checking the saved file…'));
    try {
      if (!local || !remote?.online) throw new Error(remote?.error || t('Host offline. Check SSH and reconnect. No local fallback.'));
      if (!info?.file_handoff || !remote.info.file_handoff) throw new Error(t('Update Coder on both machines to copy saved files.'));
      if (!info.has_workers) throw new Error(t('This host cannot run tasks right now'));
      if (to && info.paired_intake_paused) throw new Error(errorText({code:'agent_intake_paused'}));
      if (info.model_setup_required || !info.default_model) throw new Error(errorText({code:'model_configuration'}));
      const model = info.default_model;
      $('handoffInfo').textContent = t('{model} · Ask each time · New workspace', {model});
      const [review, digest] = await Promise.all([
        api(path + '/prepare', { method:'POST', body:plan, signal }),
        previewDigest(item, signal),
      ]);
      if (!current(item) || signal.aborted) return;
      const file = review.origin;
      if (!review.ticket || review.model !== model || review.destination_id !== plan.destination_id || file?.service_id !== plan.source_id ||
          file.task_id !== selection.task_id || file.turn !== selection.turn || review.path !== selection.path ||
          file.sha256 !== digest) {
        throw new Error(t('The displayed file differs from this saved version. Select a saved turn in Preview and check it before copying.'));
      }
      $('handoffVersion').textContent = agentHosts.label(item.host) + ' · ' + item.version + ' · ' + t('file size {bytes} bytes',{bytes:file.size});
      checks.querySelector('div').append(el('span','',t('Copied as {name}', {name:file.name})),el('code','','SHA-256 ' + file.sha256));
      checks.hidden = false;
      item.review = { ...plan, review };
      item.to = to;
      status('');
      update();
    } catch (err) {
      if (!current(item) || signal.aborted) return;
      status(errorText(err),true);
      retry.hidden = false;
    }
  }

  // An admission can outlive the dialog and even this page. Keep only
  // the installation and operation keys in this tab, never the form, path
  // or bytes. A later lookup is read-only, including after a 404.
  function persist() {
    try {
      if (!pending.size) sessionStorage.removeItem(storage);
      else sessionStorage.setItem(storage,JSON.stringify([...pending.values()].map(
        ({id,to,request_id,local}) => ({id,to,request_id,local}))));
    } catch (_) {}
  }
  function owns(row) {
    return row === pending.get(row.id) && row.local === agentHosts.serviceID();
  }
  function forget(row) {
    if (!owns(row)) return;
    clearTimeout(row.timer);
    pending.delete(row.id);
    persist();
    paint();
  }
  function accept(row, result) {
    if (!owns(row) || !result?.operator_message_id) return false;
    const id = result.task_id;
    if (agentIDs.identity(id) !== row.to || !/^task-[a-z0-9]+$/.test(agentIDs.original(row.to,id))) return false;
    clearTimeout(row.timer);
    row.task = id;
    delete row.retry;
    if (active?.row === row && current(active)) {
      dialog.close();
      forget(row);
      openCreatedTask(id);
    } else {
      refreshTasks();
      persist();
      paint();
    }
    return true;
  }
  function rejected(row, err) {
    forget(row);
    if (active?.row === row && current(active)) {
      active.busy = false;
      send.hidden = false;
      send.textContent = t('Copy and start task');
      retry.textContent = t('Retry');
      active.review = active.row = null;
      prompt.disabled = false;
      back.textContent = t('Cancel');
      target.disabled = target.options.length <= 1;
      retry.hidden = false;
      status(errorText(err), true);
      update();
    } else setMessage(errorText(err));
  }
  async function lookup(row) {
    if (row.busy || row.task || !owns(row)) return;
    clearTimeout(row.timer);
    row.issue = '';
    row.offline = false;
    row.busy = true;
    row.absent = false;
    paint();
    try {
      const result = await api('/coder/v1/tasks/intake/receipt', {
        method:'POST',target:row.to,body:{request_id:row.request_id},
      });
      if (!owns(row) || accept(row, result)) return;
      if (result?.status === 'preparing') {
        row.issue = t('The new workspace is being prepared. No need to send again.');
        row.attempt = (row.attempt || 0) + 1;
        // Poll only a recorded reservation. Never repeat a write on a timer.
        if (row.attempt <= 3) row.timer = setTimeout(() => lookup(row), 1500 * row.attempt);
      }
    } catch (err) {
      if (!owns(row)) return;
      if (err.code === 'intake_failed') rejected(row, err);
      else if (err.code === 'not_recorded') {
        row.absent = true;
        row.issue = t('No receipt yet. Check the session list before retrying.');
      } else if (err.field === 'target') {
        row.issue = agentHosts.message(err);
        row.offline = true;
      }
    } finally {
      row.busy = false;
      if (owns(row)) paint();
    }
  }
  function reconnected(host) {
    for (const row of pending.values()) {
      if (row.offline && row.to === host) lookup(row);
    }
  }
  function paint() {
    const row = pending.get(state.selected || '');
    const notice = state.selected ? $('handoffNotice') : homeNotice;
    const inactive = state.selected ? homeNotice : $('handoffNotice');
    inactive.hidden = true;
    inactive.replaceChildren();
    notice.hidden = !row || !owns(row);
    if (notice.hidden) { notice.replaceChildren(); return; }
    const text = row.task ? t('New task found. No need to send again.') : row.busy
      ? t('Waiting for the new task receipt…') : row.issue || t('Receipt unconfirmed. Check before resending.');
    if (active?.row === row && current(active)) {
      status(text, !row.busy && !row.task);
      retry.hidden = row.busy;
      retry.textContent = t('Check receipt');
      send.hidden = !(row.absent && row.retry);
      send.disabled = row.busy;
      send.textContent = t('Retry same request');
    }
    const check = el('button','secondary',row.task ? t('Open task') : t('Check receipt'));
    const dismiss = el('button','ghost',t('Dismiss'));
    check.type = dismiss.type = 'button';
    check.disabled = dismiss.disabled = !!row.busy;
    check.onclick = () => {
      if (!row.task) return lookup(row);
      forget(row);
      openCreatedTask(row.task);
    };
    dismiss.onclick = () => {
      if (row.task || window.confirm(t('The original task may already exist. Check the session list before starting another. Dismiss this reminder?'))) forget(row);
    };
    notice.replaceChildren(el('span','',agentHosts.label(row.to)+' · '+text),check,dismiss);
  }

  async function submit(row) {
    if (row.busy || !owns(row) || !row.retry) return;
    row.busy = true;
    row.absent = false;
    paint();
    try {
      const result = await api(path,{method:'POST',body:row.retry});
      if (accept(row,agentIDs.project(row.to,'/coder/v1/tasks/intake',result))) return;
    } catch (err) {
      if (!owns(row)) return;
      if ([400,403,404,409].includes(err.status)) {
        rejected(row,err);
        return;
      }
    } finally {
      row.busy = false;
    }
    if (owns(row)) await lookup(row);
  }
  function start(event) {
    event.preventDefault();
    const item = active;
    if (!item || !current(item)) return;
    if (item.row?.absent) return submit(item.row);
    if (!item.review || item.busy || !prompt.value.trim() || pending.has(item.id)) return;
    const local = agentHosts.serviceID();
    const {to, review, id} = item;
    const info = to ? agentHosts.get(to)?.info : state.serviceInfo;
    const peer = agentHosts.get(item.host || to);
    let changed = '';
    if (!local || review.source_id !== (item.host || local) || review.destination_id !== (to || local) ||
        target.value !== (to || 'local') || Date.parse(review.review.expires_at) <= Date.now()) {
      changed = errorText({code:'handoff_changed'});
    } else if (!peer?.online) changed = agentHosts.status(peer);
    else if (!info?.has_workers) changed = t('This host cannot run tasks right now');
    else if (to && info.paired_intake_paused) changed = errorText({code:'agent_intake_paused'});
    else if (info.default_model !== review.model || info.model_setup_required) changed = errorText({code:'model_configuration'});
    if (changed) {
      item.review = null;
      status(changed,true);
      retry.hidden = false;
      update();
      return;
    }
    const request_id = Array.from(crypto.getRandomValues(new Uint8Array(16)),n => n.toString(16).padStart(2,'0')).join('');
    const row = item.row = {id,to,local,request_id,retry:{...review,prompt:prompt.value.trim(),request_id}};
    item.busy = prompt.disabled = target.disabled = true;
    back.textContent = t('Close');
    pending.set(id,row);
    persist();
    submit(row);
  }
  // Project and file transfers use the same durable intake receipt. A
  // direct checkout transfer has no source task and lives on the home page.
  function trackProject(id, to, request_id) {
    const row = {id,to,request_id,local:agentHosts.serviceID(),busy:true};
    if (pending.has(id)) return null;
    pending.set(id,row);
    persist();
    paint();
    return {
      clear() { forget(row); },
      check() { row.busy = false; return lookup(row); },
      found(task) { row.busy = false; accept(row,task); },
    };
  }
  function connected() {
    const local = agentHosts.serviceID();
    if (!local || restored || !state.token || forwardedConsole) return;
    restored = true;
    try {
      const rows = JSON.parse(sessionStorage.getItem(storage));
      if (!Array.isArray(rows)) return;
      for (const {id,to,request_id,local:saved} of rows.slice(0,30)) {
        if (saved !== local || !/^[0-9a-f]{32}$/.test(request_id) ||
            (id !== '' && !/^(?:[0-9a-f]{64}~)?task-[a-z0-9]+$/.test(id)) ||
            (agentIDs.identity(id) ? to !== '' : !/^[0-9a-f]{64}$/.test(to))) continue;
        pending.set(id,{id,to,request_id,local});
      }
      paint();
      readInPairs([...pending.values()],lookup).catch(()=>{});
    } catch (_) {}
  }
  function clearReview() {
    active?.read?.abort();
    if (active?.row) delete active.row.retry;
    active = null;
    prompt.value = '';
    send.hidden = false;
    send.disabled = true;
    send.textContent = t('Copy and start task');
    retry.textContent = t('Retry');
    target.replaceChildren();
    checks.querySelector('div').replaceChildren();
    for (const id of ['handoffName','handoffVersion','handoffInfo','handoffStatus']) $(id).textContent = '';
  }
  function switchTask() {
    if (dialog.open) dialog.close();
    paint();
  }
  function reset() {
    for (const row of pending.values()) clearTimeout(row.timer);
    pending.clear();
    restored = false;
    persist();
    switchTask();
    clearReview();
  }
  $('handoffForm').onsubmit = start;
  $('handoffClose').onclick = back.onclick = () => dialog.close();
  retry.onclick = async () => {
    const item = active;
    if (!item) return;
    if (item.row) return lookup(item.row);
    retry.disabled = true;
    try {
      await Promise.all([agentHosts.refresh(true),refreshServiceInfo()]);
      if (current(item)) prepare();
    } catch (err) {
      if (current(item)) status(errorText(err),true);
    } finally {retry.disabled = false;}
  };
  target.onchange = prepare;
  prompt.oninput = update;
  dialog.addEventListener('close', () => { if (!dialog.open) clearReview(); });
  return { addAction, switchTask, reset, connected, reconnected, trackProject, pending:id => pending.has(id) };
}
