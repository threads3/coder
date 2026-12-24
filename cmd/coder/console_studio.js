'use strict';

// This is a second view onto the selected task. It never changes placement,
// executes shell text or binds an artifact digest for publication.
function createStudio() {
  const pane = $('studioPane');
  const body = $('studioBody');
  const toggle = $('studioToggle');
  const content = $('detailContent');
  const switches = [...pane.querySelectorAll('[data-studio]')];
  let task = '';
  let preference = null;
  let tab = '';
  let version = '';
  let file = '';
  let turn = '';
  let cached = null;
  let pending;
  let commands = [];
  let transcriptNotice = '';
  let wide = false;

  function hint(message) {
    const node = el('p', 'studio-hint', message);
    node.setAttribute('role', 'status');
    return node;
  }

  function action(label, callback) {
    const button = el('button', 'secondary', label);
    button.type = 'button';
    button.addEventListener('click', callback);
    return button;
  }

  function cancelRead() {
    pending?.abort();
    pending = null;
  }

  function sync(detail, force = false) {
    const id = state.token && detail && detail.task_id === state.selected ? detail.task_id : '';
    if (id !== task) {
      cancelRead();
      task = id;
      preference = null;
      turn = file = tab = version = transcriptNotice = '';
      cached = null;
      commands = [];
      body.replaceChildren();
      $('studioPath').textContent = '';
      $('studioLocation').textContent = '';
      force = true;
    }
    const chat = !!task && currentDetailTab() === 'chat';
    const patch = detail?.artifacts?.patch;
    const changed = !!(patch?.available && !patch.empty);
    const hasActivity = changed || commands.length || (detail?.repository && !detail.empty_workspace);
    const open = chat && (preference ?? (wide && !!hasActivity));
    const opening = open && pane.hidden;
    pane.hidden = !open;
    toggle.hidden = !chat;
    toggle.setAttribute('aria-expanded', String(open));
    toggle.querySelector('span').textContent = open && !wide ? t('Back to chat') : t('Studio');
    content.classList.toggle('studio-open', open);
    content.classList.toggle('studio-wide', wide);
    $('detailPanelChat').inert = open && !wide;
    if (!task) return;
    const location = detail.remote ? detail.remote_placement || t('Remote') : (forwardedConsole ? t('Cloud console over SSH') : t('Current service'));
    $('studioLocation').textContent = location;
    $('studioHost').title = location + ' · ' + t('Cloud hosts');
    $('studioPath').textContent = detail.workspace || detail.repository || location;
    $('studioPath').title = $('studioPath').textContent;
    const next = JSON.stringify([artifactVersion(detail, 'patch.diff'), patch?.empty, patch?.files,
      detail.thread_id, detail.remote, detail.checkpoint_id, detail.input_files, patch?.file_names, patch?.file_sizes]);
    if (next !== version) {
      version = next;
      cached = null;
      if (tab !== 'terminal') force = true;
    }
    if (!open) {
      cancelRead();
      body.replaceChildren();
      return;
    }
    if (opening || force) paint(detail);
  }

  function terminal() {
    const heading = el('div', 'studio-line');
    heading.append(el('strong', '', t('Command history')), el('span', 'muted', t('Read only')));
    body.append(heading);
    if (transcriptNotice) body.append(hint(transcriptNotice));
    if (!commands.length) body.append(hint(t('Shell commands and their results will appear here. Ask Coder to run checks in chat.')));
    for (const item of commands.slice().reverse()) {
      const block = el('section', 'studio-command');
      const head = el('div', 'studio-line');
      head.append(el('span', 'studio-outcome ' + item.status, item.label),
        copyButton(() => item.command, t('Copy command'), t('Copy command')));
      block.append(head, el('pre', 'studio-input', '$ ' + item.command));
      if (item.output) block.append(el('pre', '', item.output));
      body.append(block);
    }
  }

  function transcript(branch, pairs, record) {
    if (!task || state.selected !== task) return;
    const notice = record?.error ? t('Transcript unavailable: {error}', { error: record.error })
      : record?.truncated ? t('Showing the bounded recent tail of the durable thread; use CLI/API entries for earlier history.') : '';
    const rows = [];
    for (const entry of branch) {
      const message = transcriptMessage(entry);
      if (!Array.isArray(message?.content)) continue;
      for (const use of message.content) {
        if (use?.type !== 'tool_use' || !shellToolNames.has(use.tool_name)) continue;
        const result = pairs.resultByUse.get(use);
        const input = executedToolInput(use, result);
        const status = toolOutcomeState(result);
        const { statusLabel } = toolStepStatus(use, status);
        rows.push({
          command: typeof input?.command === 'string' ? input.command : toolInputPreview(input) || use.tool_name,
          status: status.status, label: statusLabel, output: result ? transcriptBlockText(result) : '',
        });
      }
    }
    if (notice === transcriptNotice && rows.length === commands.length &&
        rows.every((row, i) => Object.keys(row).every(key => commands[i][key] === row[key]))) return;
    commands = rows;
    transcriptNotice = notice;
    const patch = state.selectedDetail?.artifacts?.patch;
    sync(state.selectedDetail, tab === 'terminal' || (!tab && (!patch?.available || patch.empty)));
  }

  function revealDraft(text) {
    if (!wide && !pane.hidden) toggle.click();
    const prompt = $('revisionPrompt');
    if (!state.editingOperatorMessage && !state.queueingRevision && !prompt.value.includes(text)) {
      prompt.value = (prompt.value ? prompt.value + '\n' : '') + text + ' ';
      prompt.dispatchEvent(new Event('input', { bubbles: true }));
    }
    prompt.focus();
    prompt.setSelectionRange(prompt.value.length, prompt.value.length);
  }

  function branchAt(boundary) {
    // Use the same two-step reply action that owns idempotency and recovery.
    const items = state.transcripts.get(task)?.items || [];
    const entries = branchReplyBoundaryMap(activeTranscriptBranch(items).branch);
    const reply = [...entries].find(([, id]) => id === boundary)?.[0];
    const button = [...$('transcriptList').querySelectorAll('[data-branch-reply],[data-branch-confirm]')]
      .find(node => reply && (node.dataset.branchReply || node.dataset.branchConfirm) === reply);
    if (!button) {
      setMessage(t('The matching reply is unavailable. Reload the conversation to branch from this version.'));
      return;
    }
    if (!wide) toggle.click();
    if (button.dataset.branchReply) button.click();
    else button.focus();
  }

  function preview(detail, files) {
    if (detail.remote) {
      body.append(hint(t('This task ran on a remote execution domain; workspace files are not available from this service.')));
      return;
    }
    const choices = orderedWorkspaceFiles(detail, files);
    if (!choices.length) {
      body.append(hint(t('No current files to show. Open Changes to review removed files.')));
      return;
    }
    if (!choices.some(f => f.path === file)) {
      file = choices[0].path;
      turn = '';
    }
    const path = file;
    const header = el('div', 'studio-line file-head');
    const picker = el('select', 'file-picker');
    picker.setAttribute('aria-label', t('Preview file'));
    for (const entry of choices) {
      const input = detail.input_files?.includes(entry.path);
      picker.add(new Option(input ? t('{file} · attached at start', { file: entry.path }) : entry.path, entry.path));
    }
    picker.value = path;
    picker.title = path;
    picker.addEventListener('change', () => {
      file = picker.value;
      turn = '';
      paint(state.selectedDetail);
      body.querySelector('.file-picker')?.focus();
    });
    const snapshots = filePreview.versions(detail);
    const versions = filePreview.picker(snapshots, t('Version of {file}', { file: path }), turn);
    const selected = turn;
    const versionLine = el('div', 'studio-line file-time');
    versions.addEventListener('change', () => {
      turn = versions.value;
      paint(state.selectedDetail);
      body.querySelector('.file-version')?.focus();
    });
    const request = pending = new AbortController();
    const view = el('div', 'studio-preview delivered-file-preview');
    const comparison = el('div', 'studio-preview delivered-file-preview');
    let copy;
    const download = action(t('Download'), () => downloadWorkspaceFile(detail.task_id, path, download, selected, copy?.blob));
    download.classList.add('download-file');
    download.dataset.version = versions.selectedOptions[0]?.dataset.version || '';
    download.disabled = true;
    const revise = selected ? action(t('Branch from this turn'), () => branchAt(selected))
      : action(t('Continue editing'), () => revealDraft(t('Please update {file}', { file: JSON.stringify(path) })));
    revise.classList.add('revise-file');
    header.append(picker, download, revise);
    body.append(header);
    if (snapshots.length || selected) {
      versionLine.append(versions);
      body.append(versionLine);
    }
    if (versions.selectedIndex < 0) {
      revise.disabled = true;
      body.append(hint(t('This saved version is no longer available. Choose a different version.')));
      return;
    }
    if (selected) body.append(hint(t('Historical copy. Branch to edit independently, or select Current file to continue here.')));
    const compare = action(t('Compare'), () => {
      const open = comparison.hidden;
      comparison.hidden = !open;
      view.hidden = open;
      compare.setAttribute('aria-pressed', String(open));
      compare.textContent = open ? t('Back to preview') : t('Compare');
      if (open) showComparison();
      else {
        baseline?.abort();
        comparison.replaceChildren();
      }
    });
    compare.classList.add('compare-file');
    compare.setAttribute('aria-pressed', 'false');
    compare.disabled = true;
    comparison.hidden = true;
    if (snapshots.length) versionLine.append(compare);
    body.append(view, comparison);
    view.append(hint(t('loading…')));
    filePreview.read(detail.task_id, path, selected, request.signal).then(data => {
      if (request.signal.aborted || !view.isConnected) return;
      filePreview.render(view, path, data, detail, selected, request.signal);
      copy = data;
      download.disabled = false;
      compare.disabled = !copy.bytes;
    }).catch(err => {
      if (request.signal.aborted) return;
      view.replaceChildren(hint(t('Preview unavailable: {error}', { error: err.message })),
        action(t('Retry'), () => paint(state.selectedDetail)));
    });

    let baseline;
    function showComparison() {
      const controls = el('div', 'studio-line file-time');
      // The latest checkpoint normally corresponds to the live file. Start
      // one turn earlier when possible and always display the exact baseline.
      const before = selected ? '' : (snapshots[1] || snapshots[0]).boundary_entry;
      const previous = filePreview.picker(snapshots, t('Compare with'), before);
      previous.classList.add('compare-version');
      previous.options[versions.selectedIndex].disabled = true;
      controls.append(el('span', 'muted', t('Compare with')), previous);
      const diff = el('div', 'file-comparison');
      comparison.replaceChildren(controls, diff);
      const load = async () => {
        baseline?.abort();
        const op = baseline = new AbortController();
        const cancel = () => op.abort();
        request.signal.addEventListener('abort', cancel, { once: true });
        const signal = op.signal;
        diff.replaceChildren(hint(t('loading…')));
        try {
          const data = await filePreview.read(detail.task_id, path, previous.value, signal);
          if (signal.aborted) return;
          filePreview.compare(diff, path, data, copy);
        } catch (err) {
          if (!signal.aborted) diff.replaceChildren(hint(t('Preview unavailable: {error}', { error: err.message })));
        } finally {
          request.signal.removeEventListener('abort', cancel);
        }
      };
      previous.addEventListener('change', load);
      load();
    }
  }

  function renderFiles(detail, data, selected) {
    const { files, text } = data;
    if (selected === 'changes') {
      const header = el('div', 'studio-line');
      header.append(el('strong', '', t('File changes')), action(t('Open results'), () => $('detailTabArtifacts').click()));
      body.append(header);
      if (!renderPatchArtifact(body, text, true)) body.append(el('pre', 'file-preview-text', text));
    } else if (selected === 'files') {
      appendDeliveredFilesSection(body, files);
      if (!body.querySelector('.delivered-files')) body.append(hint(t('No current files to show. Open Changes to review removed files.')));
    } else preview(detail, files);
  }

  async function paint(detail) {
    cancelRead();
    body.replaceChildren();
    body.scrollTop = 0;
    const patch = detail.artifacts?.patch;
    const changed = patch?.available && !patch.empty;
    const selected = tab || (changed ? (detail.remote ? 'changes' : 'preview') : 'terminal');
    for (const button of switches) button.setAttribute('aria-pressed', String(selected === button.dataset.studio));
    if (selected === 'terminal') return terminal();
    if (!changed) {
      body.append(hint(t('No changes to show yet. Saved task files will appear here.')));
      return;
    }
    // A large patch (or a binary Git section) need not block a small
    // delivered file. Read the manifest directly, including literal names
    // that Git would otherwise quote or escape in the diff.
    if (selected !== 'changes' && !detail.remote && patch.file_names?.length) {
      const files = patch.file_names.filter(path => typeof patch.file_sizes?.[path] === 'number').map(path => ({ path }));
      if (patch.files > patch.file_names.length) {
        body.append(hint(t('Showing the first {count} paths. Open Results for the complete patch.', { count: patch.file_names.length })),
          action(t('Open results'), () => $('detailTabArtifacts').click()));
      }
      return renderFiles(detail, { files }, selected);
    }
    if (cached) return renderFiles(detail, cached, selected);
    const request = new AbortController();
    pending = request;
    body.append(hint(t('loading…')));
    try {
      const response = await fetch('/coder/v1/tasks/' + encodeURIComponent(task) + '/artifacts/patch.diff',
        { signal: request.signal, cache: 'no-store', headers: authHeaders() });
      if (!response.ok) throw new Error(String(response.status));
      if (Number(response.headers.get('Content-Length')) > 800000) {
        await response.body?.cancel();
        throw new Error(t('Large patch. Open Results to review it in sections.'));
      }
      const text = await response.text();
      if (pending !== request || state.selected !== task) return;
      if (text.length > 200000) throw new Error(t('Large patch. Open Results to review it in sections.'));
      cached = { text, files: mergePatchDuplicateSections(parsePatchArtifactFiles(text)) };
      body.replaceChildren();
      renderFiles(detail, cached, selected);
    } catch (err) {
      if (pending !== request) return;
      body.replaceChildren(hint(t('Preview unavailable: {error}', { error: err.message })),
        action(t('Open results'), () => $('detailTabArtifacts').click()));
    } finally {
      if (pending === request) pending = null;
    }
  }

  function install() {
    installCloudDialog();
    toggle.addEventListener('click', () => {
      preference = pane.hidden;
      sync(state.selectedDetail);
      if (!wide) window.scrollTo(0, 0);
      updateMobileComposerInset();
    });
    $('studioRefresh').addEventListener('click', async () => {
      const id = task;
      await refreshDetail(true);
      if (task !== id || !task) return;
      cached = null;
      sync(state.selectedDetail, true);
    });
    for (const button of switches) button.addEventListener('click', () => {
      tab = button.dataset.studio;
      paint(state.selectedDetail);
    });
    new ResizeObserver(([entry]) => {
      const next = entry.contentRect.width >= 860;
      if (!entry.contentRect.width || next === wide) return;
      wide = next;
      // A split view must never obscure a pending decision after resizing.
      if (!wide && preference === true) preference = null;
      sync(state.selectedDetail);
    }).observe(content);
  }
  return { sync, transcript, install };
}

function installCloudDialog() {
  const bridge = desktopBridge?.cloud;
  const modal = $('cloudDialog');
  const form = $('cloudForm');
  const status = $('cloudStatus');
  const guide = $('cloudGuide');
  const submit = $('cloudSubmit');
  const focus = $('cloudFocus');
  const disconnect = $('cloudDisconnect');
  let active = false;
  const errors = {
    invalid: t('Check the host, username and ports. Enter a host name without a URL scheme.'),
    'ssh-missing': t('OpenSSH is unavailable on this computer.'),
    'ssh-exit': t('SSH disconnected. Check your network, verified host key and SSH identity, then reconnect and check task status.'),
    'wrong-service': t('The forwarded port did not return a Coder console. Check the service port.'),
    timeout: t('Connection timed out. Check coder serve and local forwarding permissions.'),
    failed: t('Could not open the cloud console. Check the service and try again.'),
  };
  function showStatus({ phase, target }) {
    active = ['connecting', 'connected'].includes(phase);
    $('cloudActions').hidden = !active;
    form.hidden = active;
    focus.hidden = phase !== 'connected';
    $('cloudIndicator').hidden = phase !== 'connected';
    status.className = errors[phase] ? 'cloud-error' : '';
    if (active) {
      const name = target.user + '@' + target.host;
      status.textContent = phase === 'connecting' ? t('Connecting to {host}…', { host: name })
        : t('SSH connected to {host}. Sign in separately. Disconnecting does not cancel cloud tasks.', { host: name });
    } else {
      status.textContent = errors[phase] || '';
      if (errors[phase] && !modal.open) setMessage(errors[phase]);
    }
  }
  if (bridge) {
    bridge.onChange(showStatus);
    bridge.status().then(showStatus).catch(() => showStatus({ phase: 'failed' }));
    focus.addEventListener('click', () => bridge.focus().catch(() => showStatus({ phase: 'failed' })));
    disconnect.addEventListener('click', () => bridge.disconnect().catch(() => showStatus({ phase: 'failed' })));
  } else {
    submit.textContent = t('Prepare SSH command');
  }
  document.querySelectorAll('[data-cloud-open]').forEach(button => button.addEventListener('click', () => {
    if (!state.token) return;
    showNavigation(false);
    modal.showModal();
    if (!active) form.elements.host.focus();
    else (focus.hidden ? disconnect : focus).focus();
  }));
  $('cloudClose').addEventListener('click', () => modal.close());
  $('cloudCopy').addEventListener('click', async () => {
    status.textContent = await copyText($('cloudCommand').textContent) ? t('Copied') : t('Select the command and copy it manually.');
  });
  form.addEventListener('input', () => {
    guide.hidden = true;
    status.textContent = '';
  });
  modal.addEventListener('close', () => {
    if (!bridge) {
      guide.hidden = true;
      form.reset();
      status.textContent = $('cloudCommand').textContent = '';
    }
  });
  form.addEventListener('submit', async event => {
    event.preventDefault();
    if (!state.token || active || submit.disabled) return;
    const fields = new FormData(form);
    const host = fields.get('host').trim();
    const user = fields.get('user').trim();
    const port = Number(fields.get('port'));
    const service = Number(fields.get('service'));
    // Only plain argument atoms can enter the copyable terminal command.
    const dns = host.split('.').every(label => /^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$/.test(label));
    let ipv6 = false;
    if (/^[a-fA-F0-9:.]+$/.test(host) && host.includes(':')) {
      try { ipv6 = !!new URL('http://[' + host + ']/').hostname; } catch (_) {}
    }
    if (host.length > 253 || (!dns && !ipv6) || !/^[A-Za-z_][A-Za-z0-9_.-]{0,63}$/.test(user) ||
        ![port, service].every(n => Number.isInteger(n) && n > 0 && n <= 65535)) {
      return showStatus({ phase: 'invalid' });
    }
    if (bridge) {
      submit.disabled = true;
      try {
        await bridge.connect({ host, user, port, service, language: document.documentElement.lang });
      } catch (_) {
        showStatus({ phase: 'failed' });
      } finally {
        submit.disabled = false;
      }
    } else {
      const local = location.port === '17788' ? 17789 : 17788;
      $('cloudCommand').textContent = 'ssh -F /dev/null -NTax -o StrictHostKeyChecking=yes -o ExitOnForwardFailure=yes -L 127.0.0.1:' +
        local + ':127.0.0.1:' + service + ' -p ' + port + ' -l ' + user + ' ' + host;
      $('cloudForwarded').href = 'http://127.0.0.1:' + local + '/coder/console/?via=ssh';
      guide.hidden = false;
      $('cloudCopy').focus();
    }
  });
}
