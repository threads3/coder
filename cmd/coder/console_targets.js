'use strict';

// Only service-issued identifiers are namespaced. Never search and replace
// in a prompt, transcript, command, path, approval payload or artifact.
const agentIDs = (() => {
  const key = /^([0-9a-f]{64})~(.+)$/;
  const identity = id => key.exec(id || '')?.[1] || '';
  const qualify = (host, id) => host && id ? host + '~' + id : id;
  function original(host, id) {
    if (!host || !id) return id;
    const match = key.exec(id);
    if (match?.[1] !== host) throw new Error(t('This session belongs to a different host.'));
    return match[2];
  }
  function route(path, explicit = '') {
    const parts = /^(\/(?:coder\/v1\/tasks|v1\/threads)\/)([^/?]+)(.*)$/.exec(path);
    const id = parts && decodeURIComponent(parts[2]);
    const target = identity(id) || explicit;
    if (!target) return { path, target };
    if (!/^[0-9a-f]{64}$/.test(target) || (explicit && explicit !== target)) {
      throw new Error(t('This session belongs to a different host.'));
    }
    if (parts && identity(id)) {
      path = parts[1] + encodeURIComponent(original(target, id)) + parts[3];
      if (parts[3].startsWith('/reply-stream?')) {
        const [base, search] = path.split('?');
        const query = new URLSearchParams(search);
        query.set('thread_id', original(target, query.get('thread_id')));
        path = base + '?' + query;
      }
    }
    return { target, path: '/coder/v1/targets/' + target + '/api' + path };
  }
  function project(target, path, result) {
    if (!target || !result) return result;
    function scoped(item, fields) {
      const copy = { ...item };
      for (const field of fields) {
        if (typeof item[field] === 'string' && item[field]) copy[field] = qualify(target, item[field]);
      }
      return copy;
    }
    function task(item) {
      if (!item || typeof item.task_id !== 'string' || !/^task-[a-z0-9]+$/.test(item.task_id)) {
        throw new Error(t('This session belongs to a different host.'));
      }
      const copy = scoped(item, ['task_id', 'thread_id', 'branch_source_task_id', 'thread']);
      // Studio and the task brief compare their own references to the
      // selected thread. Leave entry IDs, message contents and paths intact.
      for (const field of ['branch_snapshots', 'operator_messages']) {
        if (Array.isArray(item[field])) copy[field] = item[field].map(row => scoped(row, ['thread', 'task']));
      }
      return copy;
    }
    if (path === '/coder/v1/tasks') return { ...result, tasks: (result.tasks || []).map(task) };
    if (path.startsWith('/coder/v1/tasks/') && result.task_id) return task(result);
    if (path.startsWith('/v1/threads/') && result.id) return scoped(result, ['id']);
    return result;
  }
  return { identity, qualify, original, route, project };
})();

function createAgentHosts() {
  let selected = '', serviceID = '';
  let list = new Map();
  let localTasks = [];
  let devices = [];
  let generation = 0;
  let codeTimer;
  const paths = new Map();
  const form = () => $('quickIntakeForm');
  const dialog = () => $('agentDialog');
  const own = () => forwardedConsole ? t('Cloud console over SSH') : t('Local agent');
  const current = () => list.get(selected);
  const info = () => selected ? current()?.info || {} : state.serviceInfo || {};
  const label = id => id ? list.get(id)?.name || t('Cloud agent') : own();
  const location = task => label(agentIDs.identity(task));
  const isOffline = task => {
    const id = agentIDs.identity(task);
    return !!id && !list.get(id)?.online;
  };
  function message(error) {
    switch (error.code) {
      case 'agent_intake_paused': return t('The host has paused new paired tasks. Existing sessions are available.');
      case 'host_offline': return t('Host offline. Check SSH and reconnect. No local fallback.');
      case 'host_denied': return t('Access expired or revoked. Create a new pairing code on the host.');
      case 'host_invalid': return t('Check the host name, forwarding port and one-time pairing code.');
      case 'host_unknown': return t('Host removed. Pair it again to resume.');
      case 'host_mismatch': return t('Different service on this port. Verify the SSH connection.');
      default: return error.message;
    }
  }
  function button(text, action, style = 'ghost') {
    const b = el('button', style, text);
    b.type = 'button';
    b.addEventListener('click', action);
    return b;
  }
  function announce(text, error = false) {
    $('agentStatus').textContent = text;
    $('agentStatus').classList.toggle('error', error);
  }
  function acceptsTasks(host) {
    return host?.online && host.info.has_workers && !host.info.paired_intake_paused;
  }
  function needsModel(host) {
    return !!acceptsTasks(host) && !!host.info.model_setup_required;
  }
  function status(host) {
    if (!host) return t('Host removed. Pair it again to resume.');
    if (!host.online) return host.error || t('Checking host…');
    if (host.info.paired_intake_paused) return t('The host has paused new paired tasks. Existing sessions are available.');
    if (!host.info.has_workers) return t('No worker on this host');
    if (host.info.model_setup_required) return t('Online') + ' · ' + t('Set up a model on the host');
    return t('Online') + ' · ' + host.info.default_model;
  }
  function choices() {
    const content = $('agentChoices');
    content.replaceChildren();
    const pool = form().elements.placement.value.trim();
    if (pool) {
      const edit = button('', () => projectPicker.show(true), 'ghost quick-choice');
      const title = el('span', '', t('Remote target · {name}', {name:pool}));
      title.append(el('small','',t('Edit the project and worker together')));
      edit.setAttribute('aria-pressed', 'true');
      edit.append(workIcon('server'), title, workIcon('check'));
      content.append(edit);
    }
    function choice(id, name, note) {
      const b = button('', () => {
        if (needsModel(list.get(id))) {
          open();
          $('agentLinks').querySelector('[data-host="'+id+'"] .agent-check-model')?.focus();
        } else choose(id);
      }, 'ghost quick-choice');
      b.dataset.agent = id;
      const active = id === selected && !pool;
      b.setAttribute('aria-pressed', String(active));
      const title = el('span', '', name);
      title.append(el('small', '', note));
      b.append(workIcon(id || forwardedConsole ? 'cloudSend' : 'laptop'), title);
      if (active) b.append(workIcon('check'));
      content.append(b);
    }
    choice('', own(), forwardedConsole ? t('Run on the connected server') : t('Use files and tools on the current service'));
    if (!forwardedConsole) {
      for (const peer of list.values()) choice(peer.id, t('Cloud agent') + ' · ' + peer.name, status(peer));
      if (!list.size) {
        const pair = button('', () => open(true), 'ghost quick-choice');
        const title = el('span','',t('Cloud agent'));
        title.append(el('small','',t('Pair my cloud host')));
        pair.append(workIcon('cloudSend'), title, workIcon('next'));
        content.append(pair);
      }
    }
    $('gitStartAgent').hidden = forwardedConsole || !list.size;
    $('agentManage').textContent = forwardedConsole ? t('Allow a device') : t('Connect or manage hosts');
  }

  function updateChoice() {
    const pool = form().elements.placement.value.trim();
    const name = pool ? t('Remote target · {name}', {name:pool}) : label(selected);
    $('agentSymbol').setAttribute('d', pool ? workIcon('server').firstChild.getAttribute('d') : selected || forwardedConsole ?
      'M6 18a4.5 4.5 0 0 1 0-9 6.5 6.5 0 0 1 12.5 1A4 4 0 0 1 18 18z' : 'M4 4h16v12H4zM2 20h20');
    $('agentName').textContent = name;
    $('agentChoice').title = $('agentChoice').ariaLabel = t('Choose where to run') + ' · ' + name;
    $('agentChoice').classList.toggle('configured', !!(selected || pool));
  }
  function paint() {
    const name = label(selected);
    $('agentHint').hidden = !selected;
    const host = current();
    $('agentHint').textContent = selected ? (acceptsTasks(host) && !host.info.model_setup_required
      ? t('Runs on {host}. Review the materials before sending.', {host: name})
      : status(host)) : '';
    $('advancedHost').hidden = !selected;
    $('advancedHost').textContent = t('Cloud agent') + ' · ' + name;
    const advanced = $('intakeForm').elements;
    for (const field of [advanced.placement, advanced.clone_url]) field.closest('label').hidden = !!selected;
    if (!document.activeElement?.closest('#agentChoices')) choices();
    updateCreateFormPreviews();
    if (!intakeSubmitting()) updateQuickSubmit();
    banner();
  }

  // Draft text and reviewed files can be carried across a deliberate choice.
  // Machine paths, permission settings and API model choices cannot.
  function choose(id) {
    if (intakeSubmitting() || state.readingAttachments) return;
    closeQuickPanels();
    if (dialog().open) dialog().close();
    if (selected === id && !id && form().elements.placement.value) {
      // Only the quick project is moving back to the current service. Do
      // not discard an independent advanced draft or its model and policy.
      form().elements.placement.value = form().elements.source.value = '';
      rememberQuickDraft();
    } else if (selected !== id) {
      const quick = form().elements;
      const advanced = $('intakeForm').elements;
      // Never turn a worker path (or clone URL) into a local directory
      // when returning from a paired host.
      paths.set(selected, {quick:quick.placement.value ? '' : quick.source.value,
        advanced:advanced.placement.value ? '' : advanced.repo.value, issue:advanced.issue_url.value});
      selected = id;
      quick.source.value = paths.get(id)?.quick || '';
      advanced.repo.value = paths.get(id)?.advanced || '';
      advanced.issue_url.value = paths.get(id)?.issue || '';
      for (const controls of [quick, advanced]) {
        controls.placement.value = '';
        controls.model.value = '';
        controls.approval_mode.value = id ? 'ask' : '';
      }
      advanced.clone_url.value = '';
      projectPicker.rememberHead($('intakeForm'));
      mirroredIntake = '';
      rememberQuickDraft();
    }
    paint();
    openingReceipt.render();
    if (document.body.dataset.view === 'intake') $('intakeForm').elements.prompt.focus();
    else $('quickPrompt').focus();
  }

  function merge() {
    state.tasks = localTasks.concat(...[...list.values()].map(peer => peer.tasks || []));
    renderTasks(state.taskWarnings);
  }
  function banner() {
    const hostID = agentIDs.identity(state.selected);
    const node = $('agentBanner');
    const host = list.get(hostID);
    const offline = !!hostID && !host?.online;
    if ($('pendingList').inert !== offline) {
      $('pendingList').inert = offline;
      if (state.selected === state.selectedDetail?.task_id) updateRevisionControls();
    }
    node.hidden = !offline;
    if (offline) {
      if ($('decisionDialog').open) $('decisionDialog').close();
      state.stopDialog?.close();
    }
    if (node.hidden) { node.replaceChildren(); return; }
    const reason = host?.error || (list.has(hostID) ? t('Checking host…') : t('Host removed. Pair it again to resume.'));
    if (node.dataset.reason === reason && node.firstChild) return;
    node.dataset.reason = reason;
    node.replaceChildren(el('span','', reason + ' ' + t('Showing the last known state.')),
      button(t('Reconnect'), () => refresh(true), 'secondary'), button(t('Agent connections'), () => open()));
  }
  function unavailable(peer, error) {
    // Ignore failures from an old tunnel after a successful reconnect.
    if (list.get(peer.id) !== peer || !peer.online ||
        !['host_offline','host_denied','host_mismatch','host_unknown'].includes(error.code)) return;
    peer.online = false;
    peer.error = message(error);
    paint();
    renderTasks(state.taskWarnings);
    if (dialog().open) manage();
  }
  async function probe(peer, version, connection) {
    const options = { target:peer.id, priority:'low', probing:true };
    const live = () => generation === version && connection === state.connection && list.get(peer.id) === peer;
    try {
      const info = await api('/coder/v1/service', options);
      if (!live()) return;
      if (!info?.intake_receipts) throw new Error(t('Update Coder on the host before pairing.'));
      const data = await api('/coder/v1/tasks', options);
      if (!live()) return;
      peer.tasks = data.tasks;
      peer.info = info;
      peer.online = true;
      peer.error = '';
    } catch (err) {
      if (!live()) return;
      peer.online = false;
      peer.error = message(err);
    }
  }
  async function refresh(retry = false) {
    if (!state.token) return;
    const connection = state.connection;
    const version = ++generation;
    try {
      const data = await api('/coder/v1/targets', {priority:'low'});
      if (connection !== state.connection || version !== generation) return;
      serviceID = /^[0-9a-f]{64}$/.test(data.service_id) ? data.service_id : '';
      const next = new Map();
      for (const peer of (forwardedConsole ? [] : data.targets || [])) {
        if (/^[0-9a-f]{64}$/.test(peer.id)) next.set(peer.id, {...list.get(peer.id), ...peer});
      }
      const changed = list.size !== next.size || [...next].some(([id, peer]) =>
        list.get(id)?.name !== peer.name || list.get(id)?.port !== peer.port);
      list = next;
      devices = data.devices || [];
      fileHandoff.connected();
      if (dialog().open) manage();
      if (changed || (selected && !current())) {
        merge();
        paint();
      }
      if (!list.size) return;
      await readInPairs([...list.values()], async peer => {
        const wasOnline = peer.online;
        const before = status(peer);
        await probe(peer,version,connection);
        if (connection !== state.connection || version !== generation) return;
        merge();
        if (before !== status(peer) || wasOnline !== peer.online) paint();
        if (peer.online && !wasOnline) fileHandoff.reconnected(peer.id);
        if (dialog().open) manage();
        if (peer.online && (!wasOnline || retry) && agentIDs.identity(state.selected) === peer.id) {
          if (state.selectionError) await retryConversation();
          else await refreshDetail(false);
        }
      });
      if (connection === state.connection && version === generation) {
        renderTasks(state.taskWarnings);
        refreshSessionRows().catch(() => {});
        return true;
      }
    } catch (err) {
      if (connection === state.connection && version === generation && (list.size || dialog().open)) announce(message(err),true);
    }
  }
  function time(peer) {
    return t('Expires {date}',{date:new Date(peer.expires_at).toLocaleDateString(document.documentElement.lang)});
  }
  // A periodic status read must not replace focused controls, reset an
  // edited port or collapse a disclosure while the operator is typing.
  function manage() {
    const panel = $('agentLinks');
    for (const row of [...panel.children]) if (!list.has(row.dataset.host)) row.remove();
    for (const peer of list.values()) {
      const box = panel.querySelector('[data-host="'+peer.id+'"]') || hostRow(peer);
      const port = box.querySelector('input');
      if (!box.isConnected) panel.append(box);
      if (document.activeElement !== port && port.value === port.defaultValue) {
        port.defaultValue = port.value = String(peer.port);
      }
      box.querySelector('strong').textContent = peer.name;
      box.querySelector('small').textContent = status(peer)+' · '+time(peer);
      const setup = needsModel(peer);
      const use = box.querySelector('.agent-use');
      const check = box.querySelector('.agent-check-model');
      const moveFocus = document.activeElement === (setup ? use : check);
      box.querySelector('.agent-model-guide').hidden = check.hidden = !setup;
      use.hidden = setup;
      use.disabled = !acceptsTasks(peer) || setup;
      if (moveFocus) (setup ? check : use).focus();
      if (!peer.online && peer.error && !box.classList.contains('offline')) box.querySelector('details').open = true;
      box.classList.toggle('offline', !!peer.error);
    }
    const devicesPanel = $('agentDevices');
    const key = JSON.stringify(devices);
    if (devicesPanel.dataset.snapshot === key) return;
    devicesPanel.dataset.snapshot = key;
    devicesPanel.replaceChildren();
    for (const device of devices) {
      const row = el('div','agent-device');
      row.append(el('span','',device.name+' · '+time(device)),button(t('Revoke access'),()=>remove(device,true),'secondary'));
      devicesPanel.append(row);
    }
  }
  function hostRow(peer) {
    const box = el('div','agent-link');
    box.dataset.host = peer.id;
    const action = el('div','agent-actions');
    const title = el('div','agent-description');
    title.append(el('strong'), el('small'));
    const use = button(t('Use this host'),()=>choose(peer.id),'agent-use');
    const check = button(t('Check again'), async () => {
      if (check.getAttribute('aria-busy') === 'true') return;
      check.setAttribute('aria-busy', 'true');
      check.textContent = t('Checking host…');
      announce('');
      try {
        const updated = await refresh(true);
        if (updated && dialog().open && list.get(peer.id)?.online) announce(t('Host status updated.'));
      } finally {
        check.removeAttribute('aria-busy');
        check.textContent = t('Check again');
      }
    }, 'secondary agent-check-model');
    action.append(title, check, use);
    const guide = el('div','agent-model-guide');
    guide.append(el('p','',t('In the host console you opened through SSH, go to Models and set a default. Enter your key only on the host. Then check again here.')),
      button(t('Specify a model for just this task'), () => {
        if (!needsModel(list.get(peer.id))) return;
        choose(peer.id);
        if (selected !== peer.id) return;
        if (document.body.dataset.view === 'intake') {
          const field = $('intakeForm').elements.model;
          field.closest('details').open = true;
          field.focus();
        } else $('quickModel').focus();
      }));

    const settings = el('details','agent-settings');
    const port = el('input');
    port.type = 'number';
    port.min = '1024';
    port.max = '65535';
    port.required = true;
    const label = el('label','',t('Forwarded local port'));
    label.append(port);
    const edit = el('form','agent-port');
    const remap = el('button','secondary',t('Reconnect'));
    remap.type = 'submit';
    edit.append(label, remap);
    edit.onsubmit = async event => {
      event.preventDefault();
      if (!port.reportValidity() || remap.disabled) return;
      try {
        remap.disabled = port.disabled = true;
        announce(t('Checking host…'));
        await api('/coder/v1/targets/'+peer.id,{method:'PUT',body:{port:port.valueAsNumber}});
        port.defaultValue = port.value;
        if (!await refresh(true)) return;
        const connected = list.get(peer.id);
        if (connected?.online && connected.port === port.valueAsNumber) {
          announce(t('Connected'));
          settings.open = false;
          (needsModel(connected) ? check : use).focus();
        } else announce(status(connected),true);
      } catch(err) { announce(message(err),true); }
      finally { remap.disabled = port.disabled = false; }
    };
    settings.append(el('summary','',t('Connection settings')), edit,
      button(t('Remove connection'),()=>remove(peer,false)));
    box.append(action, guide, settings);
    return box;
  }
  async function remove(peer,device) {
    const warning = device ? t('End this device’s access? Active tasks will keep running.')
      : t('Remove this connection here? Tasks and device access on the host remain. Revoke access on the host separately.');
    if (!window.confirm(warning)) return;
    try {
      await api('/coder/v1/'+(device?'devices/':'targets/')+peer.id,{method:'DELETE'});
      if (!device) {
        paths.delete(peer.id);
        // A draft stays bound to its original host. Removing a connection
        // must never silently redirect the next submission to this computer.
        if (selected === peer.id) rememberQuickDraft();
        if (agentIDs.identity(state.selected) === peer.id) await selectTask('');
      }
      announce(device ? t('Device access revoked') : t('Host removed'));
      await refresh();
    } catch(err) { announce(message(err),true); }
  }
  function open(pair = false) {
    closeQuickPanels();
    if ($('cloudDialog').open) $('cloudDialog').close();
    $('agentClient').hidden = forwardedConsole;
    $('agentPairSection').open = !forwardedConsole && (pair || !list.size);
    $('agentGrantSection').open = forwardedConsole;
    announce('');
    manage();
    if (!dialog().open) dialog().showModal();
    refresh();
  }
  function clearCode() {
    clearTimeout(codeTimer);
    $('agentTicket').hidden = true;
    $('agentCode').type = 'password';
    $('agentCode').value = '';
    $('agentPair').elements.ticket.value = '';
  }
  function install() {
    choices();
    $('agentChoice').setAttribute('aria-label', t('Choose where to run')+' · '+own());
    $('agentName').textContent = own();
    $('agentManage').onclick = () => open();
    $('advancedHost').onclick = () => open();
    $('cloudPair').onclick = () => open(true);
    $('agentClose').onclick = () => dialog().close();
    dialog().addEventListener('close', clearCode);
    $('agentSSH').onclick = () => {
      dialog().close();
      document.querySelector('[data-cloud-open]').click();
    };
    $('agentGrant').onsubmit = async event => {
      event.preventDefault();
      const grant = event.currentTarget;
      const submit = grant.querySelector('button');
      submit.disabled = true;
      clearCode();
      try {
        const result = await api('/coder/v1/targets/invite',{method:'POST',body:{name:grant.elements.device.value}});
        if (!dialog().open) return;
        $('agentCode').value = result.code;
        $('agentTicket').hidden = false;
        codeTimer = setTimeout(clearCode, 300000);
        $('agentCopy').focus();
      } catch(err) { announce(message(err),true); }
      finally { submit.disabled = false; }
    };
    $('agentCopy').onclick = async () => {
      if (await copyText($('agentCode').value)) announce(t('Copied'));
      else { $('agentCode').type = 'text'; $('agentCode').select(); }
    };
    $('agentPair').onsubmit = async event => {
      event.preventDefault();
      const pair = event.currentTarget.elements;
      const submit = event.currentTarget.querySelector('button');
      submit.disabled = true;
      try {
        const link = await api('/coder/v1/targets',{method:'POST',body:{
          name:pair.alias.value, port:pair.port.valueAsNumber, code:pair.ticket.value.trim()
        }});
        pair.ticket.value = '';
        $('agentPairSection').open = false;
        announce(t('Host paired.'));
        await refresh(true);
        const host = list.get(link.id);
        if (host?.error) announce(host.error,true);
        if (dialog().open && acceptsTasks(host)) {
          const row = $('agentLinks').querySelector('[data-host="'+link.id+'"]');
          row?.querySelector(needsModel(host) ? '.agent-check-model' : '.agent-use').focus();
        }
      } catch(err) { announce(message(err),true); }
      finally { submit.disabled = false; }
    };
  }
  function reset() {
    generation++;
    list.clear();
    serviceID = '';
    paths.clear();
    devices = [];
    localTasks = [];
    selected = '';
    dialog().close();
    $('agentReview').close('cancel');
    clearCode();
    $('agentLinks').replaceChildren();
    $('pendingList').inert = false;
    $('agentDevices').replaceChildren();
    delete $('agentDevices').dataset.snapshot;
    $('agentManifest').replaceChildren();
    updateChoice();
    const controls = $('intakeForm').elements;
    for (const field of [controls.placement, controls.clone_url]) field.closest('label').hidden = false;
    $('agentHint').hidden = $('advancedHost').hidden = $('agentBanner').hidden = true;
    choices();
  }
  return {
    install, open, info, current, location, label, message, isOffline, paint, updateChoice, banner, refresh, reset, choices,
    selected: () => selected, serviceID: () => serviceID, peers: () => [...list.values()], status,
    get: id => list.get(id), unavailable,
    online: id => !!list.get(id)?.online,
    clearPaths() { paths.clear(); },
    restore(id) { if (!forwardedConsole && /^[0-9a-f]{64}$/.test(id)) selected=id; },
    local(rows) { localTasks = rows; merge(); },
    forward(port, host) {
      const pair = $('agentPair').elements;
      pair.port.value = String(port);
      // Do not carry a nickname or an unconsumed ticket across hosts.
      pair.alias.value = host.length <= pair.alias.maxLength ? host : '';
      pair.ticket.value = '';
    },
  };
}


async function reviewAgentInput(host, body, files) {
  if (!host?.online) throw new Error(host?.error || t('Host offline. Check SSH and reconnect. No local fallback.'));
  if (host.info.paired_intake_paused) throw new Error(t('The host has paused new paired tasks. Existing sessions are available.'));
  if (!host.info.has_workers) throw new Error(t('No worker on this host'));
  if (body.placement || body.clone_url) throw new Error(t('Choose an existing folder on the host. Worker pools and clone URLs are separate.'));
  const protectedFile = files.find(file =>
    /^(?:id_(?:rsa|dsa|ecdsa|ed25519)|credentials(?:\.json)?|cookies(?:\.sqlite)?|login data|operator-token)$|\.(?:pem|key|p12|pfx)$/i.test(file.name));
  if (protectedFile) throw new Error(t('Remove {name} before sending. Credential files stay on this computer.', {name:protectedFile.name}));
  if (files.length > host.info.max_files || files.some(file => file.size > host.info.max_file_bytes)) {
    throw new Error(t('This host accepts up to {count} files of {size} bytes each.', {count:host.info.max_files, size:host.info.max_file_bytes}));
  }
  body.approval_mode ||= 'ask';
  if (!body.model && host.info.model_setup_required) throw new Error(t('Set up a model on the host'));
  // Bind the visible model to this request even if the default later changes.
  body.model ||= host.info.default_model;
  const dialog = $('agentReview');
  const content = $('agentManifest');
  content.replaceChildren();
  function row(key, value) {
    const node = el('div','agent-material');
    node.append(el('span','',key),el('strong','',value));
    content.append(node);
  }
  row(t('Cloud agent'), host.name + ' · ' + host.id.slice(0, 10));
  row(t('After disconnecting'), host.info.independent_agent
    ? t('Host confirms it can keep running. Approvals pause the task.')
    : t('Independence not confirmed. Keep this computer online.'));
  row(t('Model'),body.model);
  row(t('Approval'),approvalModeMeta(body.approval_mode).label);
  row(t('Work folder'),body.repo || t('New isolated workspace'));
  if (body.issue_url) row(t('Issue URL'),body.issue_url);
  if (body.prompt) row(t('Task instructions'),body.prompt);
  for (const file of files) row(t('File'),file.name + ' · ' + file.size + ' B');
  if (!files.length) row(t('Attachments'),t('No files'));
  const project = $('agentProject');
  const branch = $('agentBranch');
  const check = $('agentCheck');
  const send = $('agentConfirm');
  const base = $('agentBase');
  let request;
  const invalidate = () => {
    request?.abort();
    check.disabled = false;
    send.disabled = !!body.repo;
    base.replaceChildren();
    delete body.base_commit;
    delete body.base_branch;
  };
  const inspect = async () => {
    invalidate();
    const source = branch.value.trim();
    const controller = request = new AbortController();
    check.disabled = true;
    base.textContent = t('Checking project…');
    try {
      const data = await api('/coder/v1/projects/inspect', {
        target:host.id, method:'POST', signal:controller.signal, body:{repo:body.repo, branch:source},
      });
      if (controller.signal.aborted) return;
      if (!/^(?:[0-9a-f]{40}|[0-9a-f]{64})$/.test(data?.commit)) throw new Error(t('Check the path and branch on this host.'));
      body.base_commit = data.commit;
      if (source) body.base_branch = source;
      base.replaceChildren(workIcon('branch'), el('strong','',data.branch || 'HEAD'), el('code','',data.commit));
      send.disabled = false;
    } catch (err) {
      if (!controller.signal.aborted) base.textContent = err.code === 'project_unavailable'
        ? t('Check the path and branch on this host.') : intakeFieldErrorCopy(err.code) || err.message;
    } finally {
      if (!controller.signal.aborted) check.disabled = false;
    }
  };
  project.hidden = !body.repo;
  branch.value = '';
  branch.oninput = invalidate;
  branch.onkeydown = event => {
    if (event.key === 'Enter' && !event.isComposing) { event.preventDefault(); inspect(); }
  };
  check.onclick = inspect;
  invalidate();
  dialog.returnValue = '';
  return new Promise(resolve => {
    dialog.addEventListener('close', () => {
      request?.abort();
      check.onclick = branch.oninput = branch.onkeydown = null;
      branch.value = '';
      content.replaceChildren();
      base.replaceChildren();
      resolve(dialog.returnValue === 'send' && !send.disabled);
    },{once:true});
    dialog.showModal();
    if (body.repo) inspect();
  });
}

// Keep only the target and request key across refreshes, never the prompt,
// credential, model settings or file bytes. An absent receipt is inconclusive.
const openingReceipt = (() => {
  const storage = 'coder-intake-receipt-v1';
  const records = new Map();
  const active = () => records.has(agentHosts.selected());
  const current = item => records.get(item.target) === item;
  function persist() {
    try {
      if (!records.size) sessionStorage.removeItem(storage);
      else sessionStorage.setItem(storage, JSON.stringify([...records.values()].map(
        ({ target, request_id }) => ({ target, request_id }))));
    } catch (_) {}
  }
  function clear(target) {
    if (target === undefined) records.clear();
    else records.delete(target);
    persist();
    render();
    updateQuickSubmit();
  }
  function render() {
    const bar = $('intakeCheck');
    const form = $(document.body.dataset.view === 'intake' ? 'intakeForm' : 'quickIntakeForm');
    if (bar.parentNode !== form.parentNode) form.before(bar);
    const item = records.get(agentHosts.selected()) || records.values().next().value;
    bar.hidden = !item?.text;
    if (bar.hidden) { bar.replaceChildren(); return; }
    const check = el('button','secondary',item.task ? t('Open task') : t('Check receipt'));
    const dismiss = el('button','ghost',t('Dismiss'));
    check.type = dismiss.type = 'button';
    check.disabled = !!item.busy;
    check.onclick = () => {
      if (!item.task) return lookup(item);
      clear(item.target);
      openCreatedTask(item.task);
    };
    dismiss.onclick = () => {
      if (item.task || window.confirm(t('The original task may already exist. Check the session list before starting another. Dismiss this reminder?'))) clear(item.target);
    };
    const note = el('span', '', agentHosts.label(item.target) + ' · ' + item.text);
    note.prepend(workIcon(item.task ? 'passed' : 'pending'));
    bar.classList.toggle('recovered', !!item.task);
    bar.replaceChildren(note, check, dismiss);
  }
  // Keep an in-memory comparison for this page only. A later correction or
  // even a new attachment with the same name must survive a late receipt.
  function snapshot(form) {
    const fields = () => JSON.stringify([...form.elements].filter(field => field.name).map(field => field.value));
    const before = fields();
    const attached = form.id === 'quickIntakeForm' ? [...quickAttachments()] : null;
    return () => fields() === before && (!attached || (!state.readingAttachments &&
      attached.length === quickAttachments().length && attached.every((file, i) => file === quickAttachments()[i])));
  }
  function hold(target, form, unchanged) {
    const bytes = crypto.getRandomValues(new Uint8Array(16));
    const request_id = Array.from(bytes,n=>n.toString(16).padStart(2,'0')).join('');
    if (form.id === 'quickIntakeForm' && unchanged()) rememberQuickDraft({ intakeKey: request_id });
    records.set(target, { target, request_id, form, unchanged });
    persist();
    return request_id;
  }
  async function lookup(item = records.get(agentHosts.selected())) {
    if (!item || item.busy || item.task || !state.token || !current(item)) return;
    item.busy = true;
    item.text = t('Checking receipt…');
    render();
    try {
      const out = await api('/coder/v1/tasks/intake/receipt', {
        method:'POST', body:{ request_id:item.request_id }, target:item.target,
      });
      if (!current(item)) return;
      if (out?.task_id && out.operator_message_id) {
        item.task = out.task_id;
        item.text = t('Original task found. No need to send again.');
        if (item.target === agentHosts.selected() && item.unchanged?.()) clearIntakeDrafts(item.form);
        delete item.unchanged;
        refreshTasks();
      } else {
        item.text = out?.status === 'preparing' ? t('Preparing the workspace. Do not resend.') : t('Receipt unconfirmed. Check before resending.');
      }
    } catch (err) {
      if (!current(item)) return;
      if (err.code === 'intake_failed') {
        clear(item.target);
        setMessage(t('Task preparation failed. Review the draft before retrying.'));
      } else item.text = t('Receipt unconfirmed. Check before resending.');
    } finally {
      item.busy = false;
      if (current(item)) render();
    }
  }
  function restore() {
    if (!state.token) return;
    try {
      const saved = JSON.parse(sessionStorage.getItem(storage));
      if (!Array.isArray(saved)) return;
      for (const item of saved.slice(0,13)) {
        if (/^[0-9a-f]{32}$/.test(item?.request_id) && (item.target === '' || /^[0-9a-f]{64}$/.test(item.target))) {
          const record = { target:item.target, request_id:item.request_id };
          const draft = drafts.get('');
          // Match the original tab, host and submission before clearing a
          // reloaded draft. An edit made while the lookup runs wins too.
          if (draft?.intakeKey === record.request_id && draft.target === record.target) {
            record.form = $('quickIntakeForm');
            const unchanged = snapshot(record.form);
            record.unchanged = () => drafts.get('')?.intakeKey === record.request_id && unchanged();
          }
          records.set(item.target, record);
        }
      }
      readInPairs([...records.values()], lookup).catch(() => {});
    } catch (_) {}
  }
  return { clear, hold, restore, lookup, active, render, snapshot };
})();
