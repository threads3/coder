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
  let version = '', source = '';
  let file = '';
  let choseFile = false;
  let expectedOrigin;
  let turn = '';
  let cached = null;
  let pending;
  let commands = [];
  let filters = {};
  let updateHistory;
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
      choseFile = false;
      expectedOrigin = null;
      turn = file = tab = version = transcriptNotice = '';
      cached = null;
      commands = [];
      filters = {};
      updateHistory = null;
      body.replaceChildren();
      $('studioLocation').textContent = '';
      force = true;
    }
    const chat = !!task && currentDetailTab() === 'chat';
    const patch = detail?.artifacts?.patch;
    const changed = !!(patch?.available && !patch.empty && !onlyAttachmentPaths(detail));
    // Command logs alone shouldn't resize a conversation when a result arrives.
    // Keep them available on demand, and surface file changes for review.
    const open = chat && (preference ?? (wide && changed));
    const opening = open && pane.hidden;
    pane.hidden = !open;
    toggle.hidden = !chat;
    toggle.setAttribute('aria-expanded', String(open));
    toggle.querySelector('span').textContent = open && !wide ? t('Back to chat') : t('Studio');
    content.classList.toggle('studio-open', open);
    content.classList.toggle('studio-wide', wide);
    $('detailPanelChat').inert = open && !wide;
    if (!task) return;
    const location = detail.remote && !agentIDs.identity(id)
      ? t('Remote task') : agentHosts.location(id);
    $('studioLocation').textContent = location;
    $('taskContextToggle').title = location + ' · ' + t('Task details');
    const next = JSON.stringify([artifactVersion(detail, 'patch.diff'), patch?.empty, patch?.files,
      detail.thread_id, detail.remote, detail.checkpoint_id, detail.input_files, patch?.file_names, patch?.file_sizes]);
    const identity = JSON.stringify([task, detail.thread_id, detail.workspace, detail.remote]);
    if (next !== version || identity !== source) {
      const reviewing = identity === source && !force && open && !opening &&
        body.querySelector('.compare-file[aria-pressed=true], .bundle-dialog[open], .visual-dialog[open], .table-review[open]');
      version = next;
      source = identity;
      cached = null;
      if (reviewing) {
        // An arriving task event must not tear down a comparison or a
        // selection. Preserve the displayed read until the operator leaves
        // this view or explicitly requests a new one.
        if (!body.querySelector('.studio-update')) {
          const notice = el('div', 'studio-line studio-update');
          notice.setAttribute('role', 'status');
          notice.append(el('span', '', t('Task files updated. You are still viewing the earlier copy.')),
            action(t('Refresh'), () => paint(state.selectedDetail)));
          body.prepend(notice);
        }
        return;
      }
      if (tab !== 'terminal') force = true;
    }
    if (!open) {
      cancelRead();
      updateHistory = null;
      body.replaceChildren();
      return;
    }
    if (opening || force) paint(detail);
  }

  function reviewPending() {
    if (!wide && !pane.hidden) toggle.click();
    if (!$('reviewPending').classList.contains('hidden')) $('expandDecision').click();
    else setMessage(t('No pending decision is visible. Refresh to check the latest state.'), false);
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
        const { awaiting, inFlight, statusLabel } = toolStepStatus(use, status);
        rows.push({
          command: typeof input?.command === 'string' ? input.command : toolInputPreview(input) || use.tool_name,
          status: status.status, awaiting, inFlight, label: statusLabel, exit: status.exitMatch?.[1],
          output: result ? transcriptBlockText(result) : '',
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

  function revealDraft(text, source) {
    if (source && (state.selectedDetail?.task_id !== source.task_id || state.selectedDetail?.thread_id !== source.thread_id)) {
      setMessage(t('Open the current task again before quoting this cell.'));
      return;
    }
    if (state.editingOperatorMessage || state.queueingRevision) {
      setMessage(t('Finish editing or sending your current message before adding a reference.'));
      return;
    }
    if (source && !document.querySelector('[data-detail-tab="chat"].active')) setDetailTab('chat');
    if (!wide && !pane.hidden) toggle.click();
    const prompt = $('revisionPrompt');
    if (!prompt.value.includes(text)) {
      prompt.value = (prompt.value ? prompt.value + '\n' : '') + text + ' ';
      prompt.dispatchEvent(new Event('input', { bubbles: true }));
    }
    prompt.focus();
    prompt.setSelectionRange(prompt.value.length, prompt.value.length);
  }

  function showOutput(path) {
    const detail = state.selectedDetail;
    if (!task || task !== detail?.task_id || task !== state.selected || !path || singleTaskOutput(detail) !== path) return;
    preference = choseFile = true;
    tab = 'preview';
    expectedOrigin = null;
    turn = '';
    file = path;
    sync(detail, true);
    if (!wide) window.scrollTo(0, 0);
    body.focus({ preventScroll: true });
    updateMobileComposerInset();
  }

  function showBranchStart() {
    const detail = state.selectedDetail;
    if (!task || task !== detail?.task_id || task !== state.selected || !detail.branch_boundary_entry) return;
    const boundary = detail.branch_boundary_entry;
    if (!filePreview.versions(detail).some(s => s.boundary_entry === boundary)) {
      setMessage(t('This saved version is no longer available. Choose a different version.'));
      return;
    }
    tab = 'preview';
    turn = boundary;
    preference = true;
    if (currentDetailTab() !== 'chat') setDetailTab('chat');
    sync(detail, true);
    (body.querySelector('.file-version') || body).focus();
  }

  function showFileOrigin(origin) {
    const detail = state.selectedDetail;
    if (!task || task !== detail?.task_id || task !== state.selected) return;
    const names = (detail.artifacts?.patch?.file_names || []).filter(p => p.split('/').at(-1) === origin.name);
    if (names.length !== 1 || !filePreview.versions(detail).some(s => s.boundary_entry === origin.turn)) {
      setMessage(t('This saved version is no longer available. Choose a different version.'));
      return;
    }
    file = names[0];
    expectedOrigin = { path:file, origin };
    choseFile = preference = true;
    tab = 'preview';
    turn = origin.turn;
    if (currentDetailTab() !== 'chat') setDetailTab('chat');
    sync(detail, true);
    (body.querySelector('.file-version') || body).focus();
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
      body.append(hint(t('Workspace files are only available on the original host.')));
      return;
    }
    const choices = orderedWorkspaceFiles(detail, files);
    if (!choices.length) {
      body.append(hint(t('No current files to show. Open Changes to review removed files.')));
      return;
    }
    // An input is often the only visible file during the first update.
    // Follow a new deliverable until the user chooses a file or version.
    // Prefer a report over its source tables in a standalone task.
    const present = choices.some(f => f.path === file);
    if (!present) choseFile = false;
    if (!present || (!choseFile && !turn)) {
      const report = detail.empty_workspace && choices.find(entry =>
        !detail.input_files?.includes(entry.path) && /\.html?$/i.test(entry.path));
      const output = choices.find(entry => !detail.input_files?.includes(entry.path));
      file = report?.path || output?.path || choices[0].path;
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
      choseFile = true;
      turn = '';
      paint(state.selectedDetail);
      body.querySelector('.file-picker')?.focus();
    });
    const snapshots = filePreview.versions(detail);
    const versions = filePreview.picker(snapshots, t('Version of {file}', { file: path }), turn, detail.branch_boundary_entry);
    const selected = turn;
    const versionLine = el('div', 'studio-line file-time');
    versions.addEventListener('change', () => {
      turn = versions.value;
      choseFile = true;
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
    if (choices.length === 1) {
      const name = el('span', 'studio-filename');
      name.append(workIcon('file'), el('bdi', '', picker.selectedOptions[0].textContent));
      header.append(name);
    } else header.append(picker);
    if (!selected && singleTaskOutput(detail) === path) header.classList.add('current-output');
    header.append(download);
    if (!teamMode || (detail.team?.write && !selected)) header.append(revise);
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
    if (selected) body.append(hint(selected === detail.branch_boundary_entry
      ? t('This is the starting copy. Choose Current file to keep editing this branch.')
      : t('Historical copy. Branch to edit independently, or select Current file to continue here.')));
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
        if (body.querySelector('.studio-update')) paint(state.selectedDetail);
      }
    });
    compare.classList.add('compare-file');
    compare.setAttribute('aria-pressed', 'false');
    compare.disabled = true;
    comparison.hidden = true;
    if (snapshots.length) versionLine.append(compare);
    const expected = expectedOrigin?.path === path && expectedOrigin.origin.turn === selected ? expectedOrigin.origin : null;
    const handoff = fileHandoff.addAction(versionLine, detail, path, () => ({ turn: selected, blob: copy?.blob }));
    if (expected) {
      if (handoff) handoff.disabled = true;
      revise.disabled = true;
    }
    body.append(view, comparison);
    view.append(hint(t('loading…')));
    filePreview.read(detail.task_id, path, selected, request.signal, expected).then(data => {
      if (request.signal.aborted || !view.isConnected) return;
      filePreview.render(view, path, data, detail, selected, request.signal, revealDraft);
      copy = data;
      if (expected) {
        if (handoff) handoff.disabled = false;
        revise.disabled = false;
      }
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
      const previous = filePreview.picker(snapshots, t('Compare with'), before, detail.branch_boundary_entry);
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
      const handoff = patchHandoff(detail, data.bytes);
      if (handoff) body.append(handoff);
      body.append(header);
      if (!renderPatchArtifact(body, text, 'studio')) body.append(el('pre', 'file-preview-text', text));
    } else if (selected === 'files') {
      appendDeliveredFilesSection(body, files);
      if (!body.querySelector('.delivered-files')) body.append(hint(t('No current files to show. Open Changes to review removed files.')));
    } else preview(detail, files);
  }

  async function paint(detail) {
    cancelRead();
    const patch = detail.artifacts?.patch;
    const changed = patch?.available && !patch.empty;
    const selected = tab || (changed ? (detail.remote ? 'changes' : 'preview') : 'terminal');
    for (const button of switches) button.setAttribute('aria-pressed', String(selected === button.dataset.studio));
    // Reuse the controls when an execution update arrives. A new result
    // should not take focus away from someone typing into the search box.
    if (selected === 'terminal' && updateHistory) return updateHistory(commands, transcriptNotice);
    updateHistory = null;
    body.replaceChildren();
    body.scrollTop = 0;
    if (selected === 'terminal') {
      updateHistory = commandHistory.mount(body, filters, revealDraft, reviewPending);
      return updateHistory(commands, transcriptNotice);
    }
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
      const response = await browserLogin.send(agentIDs.route('/coder/v1/tasks/' + encodeURIComponent(task) + '/artifacts/patch.diff').path,
        { signal: request.signal, cache: 'no-store', headers: authHeaders() });
      if (!response.ok) throw new Error(String(response.status));
      if (Number(response.headers.get('Content-Length')) > 800000) {
        await response.body?.cancel();
        throw new Error(t('Large patch. Open Results to review it in sections.'));
      }
      const bytes = await response.arrayBuffer();
      const text = new TextDecoder().decode(bytes);
      if (pending !== request || state.selected !== task) return;
      if (text.length > 200000) throw new Error(t('Large patch. Open Results to review it in sections.'));
      cached = { bytes, text, files: mergePatchDuplicateSections(parsePatchArtifactFiles(text)) };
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
      // ResizeObserver may run after a branch-start click in the same
      // frame. Keep the explicit version or focused review across a resize,
      // except when the operator has a pending decision to review.
      if (!wide) {
        const reviewing = !pane.hidden && (turn || body.contains(document.activeElement) ||
          body.querySelector('dialog[open], .table-review[open]'));
        if (reviewing && $('reviewPending').classList.contains('hidden')) preference = true;
        else if (preference === true) preference = null;
      }
      sync(state.selectedDetail);
    }).observe(content);
  }
  return { sync, transcript, install, revealDraft, showOutput, showBranchStart, showFileOrigin };
}
