'use strict';

// Each pending leaf owns its own draft, preview and cancellation token. The
// approval key may outlive this DOM node, but a preview must never do so.
const writeReview = (() => {
  function supports(request, detail) {
    return !!detail?.task_id && !detail.remote &&
      ['edit_file', 'write_file'].includes(request.tool) &&
      request.allowed?.includes('approve_if') && request.allowed.includes('edit_if');
  }

  function button(label, cls, handler) {
    const b = el('button', cls, label);
    b.type = 'button';
    b.addEventListener('click', handler);
    return b;
  }

  function showReview(box, data) {
    box.replaceChildren();
    const fresh = data.condition.before === 'absent';
    const same = data.condition.before === data.condition.after;
    const summary = el('div', 'write-review-summary');
    const kind = fresh ? t('New file') : same ? t('No content changes')
      : data.replacements ? t('{count} replacements', { count: data.replacements }) : t('Replace entire file');
    summary.append(el('span', 'write-kind', kind), el('bdi', 'write-target', data.condition.path));
    box.append(summary);
    const view = el('div', 'write-review-body');
    const tabs = el('div', 'write-review-tabs');
    tabs.setAttribute('role', 'group');
    tabs.setAttribute('aria-label', t('Review file change'));
    const display = (mode) => {
      for (const item of tabs.children) item.setAttribute('aria-pressed', String(item.dataset.mode === mode));
      if (mode === 'diff') {
        const file = text => {
          const bytes = new TextEncoder().encode(text);
          return { bytes, size: bytes.length, text };
        };
        filePreview.compare(view, data.condition.path, file(data.original), file(data.proposed),
          t('Too many changes for a line comparison. Use Before and After to review the full text.'));
      } else {
        const text = mode === 'before' ? data.original : data.proposed;
        view.replaceChildren(text ? el('pre', 'write-full-text', text) : el('p', 'file-comparison-note', t('Empty file')));
      }
      view.scrollTop = 0;
      view.scrollLeft = 0;
    };
    if (!fresh && !same) {
      for (const [mode, label] of [['diff', t('Changes')], ['before', t('Before')], ['after', t('After')]]) {
        const option = button(label, 'ghost small', () => display(mode));
        option.dataset.mode = mode;
        tabs.append(option);
      }
      summary.append(tabs);
    }
    view.tabIndex = 0;
    box.append(view);
    display(fresh || same ? 'after' : 'diff');
  }

  // Suggest only independent line replacements at the same positions.
  // Opposing edits, insertions, deletions, repeated targets and apparent
  // reordering need manual review. A suggestion never sends an answer.
  function combine(base, latest, proposal) {
    if ([base, latest, proposal].some(text => !text || text.length > 80000)) return null;
    const rows = base.split('\n'), live = latest.split('\n'), proposed = proposal.split('\n');
    if (rows.length !== live.length || rows.length !== proposed.length || rows.length > 5000) return null;
    const counts = new Map();
    for (const line of rows) counts.set(line, (counts.get(line) || 0) + 1);
    let kept = false, applied = false;
    for (const [i, line] of rows.entries()) {
      const incoming = live[i] !== line, edited = proposed[i] !== line;
      if (!incoming && !edited) continue;
      if (incoming && edited || !line.trim() || counts.get(line) !== 1) return null;
      const replacement = incoming ? live[i] : proposed[i];
      if (!replacement.trim() || counts.has(replacement)) return null;
      if (incoming) { proposed[i] = live[i]; kept = true; }
      else applied = true;
    }
    return kept && applied ? proposed.join('\n') : null;
  }

  function editor(form, tool, original, draft) {
    const inputs = new Map();
    const exact = { ...draft };
    const field = (key, title, kind, rows) => {
      const label = el('label', '', title);
      const input = el(rows ? 'textarea' : 'input');
      if (rows) input.rows = rows;
      input.dataset.inlineKind = kind;
      input.autocomplete = 'off';
      input.spellcheck = false;
      input.value = draft?.[key] ?? original[key] ?? '';
      label.append(input);
      inputs.set(key, input);
      form.append(label);
    };
    field('path', t('Target path'), 'path');
    if (tool === 'write_file') {
      field('content', t('File content to write'), 'content', 5);
    } else {
      field('old_string', t('Find this text'), 'old-string', 3);
      field('new_string', t('Replace with'), 'new-string', 3);
      const label = el('label', 'write-all');
      const all = el('input');
      all.type = 'checkbox';
      all.checked = draft?.replace_all ?? original.replace_all ?? false;
      label.append(all, document.createTextNode(t('Replace every match')));
      inputs.set('replace_all', all);
      form.append(label);
    }
    const read = () => {
      const args = { ...original };
      let changed = false;
      for (const [key, input] of inputs) {
        const check = input.type === 'checkbox';
        const initial = check ? !!original[key] : String(original[key] ?? '');
        // Textarea.value normalizes CRLF. An edit to the target alone must
        // preserve the exact original bytes, including line endings.
        const equal = check ? input.checked === initial : input.value === initial.replace(/\r\n?/g, '\n');
        if (!equal) {
          changed = true;
          args[key] = check ? input.checked
            : typeof exact[key] === 'string' && exact[key].replace(/\r\n?/g, '\n') === input.value ? exact[key] : input.value;
        }
      }
      return { args, changed };
    };
    const reset = () => {
      for (const [key, input] of inputs) {
        if (input.type === 'checkbox') input.checked = !!original[key];
        else input.value = original[key] || '';
      }
      form.dispatchEvent(new Event('input'));
    };
    const setContent = text => {
      exact.content = text;
      inputs.get('content').value = text;
      form.dispatchEvent(new Event('input'));
    };
    return { read, reset, setContent };
  }

  function mount(node, request, path, threadID, detail) {
    const draftKey = approvalDraftKey(threadID, path);
    const draft = state.approvalDrafts.get(draftKey);
    const endpoint = '/coder/v1/tasks/' + encodeURIComponent(detail.task_id) + '/write-preview';
    const original = request.args || {};
    const panel = el('div', 'write-review');
    const status = el('div', 'write-status');
    status.setAttribute('role', 'status');
    const warn = el('div', 'write-warning');
    warn.setAttribute('role', 'alert');
    const form = el('div', 'approval-inputs write-editor');
    const { read, reset, setContent } = editor(form, request.tool, original, draft?.write);
    const actions = el('div', 'row approval-actions');
    const submit = button(t('Approve'), 'approval-approve', () => refresh(true));
    const edit = button(t('Edit proposal'), 'secondary', () => {
      form.hidden = !form.hidden;
      edit.textContent = form.hidden ? t('Edit proposal') : t('Hide editor');
      edit.setAttribute('aria-expanded', String(!form.hidden));
      if (!form.hidden) form.querySelector('input').focus();
    });
    form.hidden = !draft?.write;
    edit.setAttribute('aria-expanded', String(!form.hidden));
    if (!form.hidden) edit.textContent = t('Hide editor');
    const undo = button(t('Reset edits'), 'ghost small', reset);
    form.append(undo);
    const retry = button(t('Refresh preview'), 'secondary', () => refresh(false));
    retry.hidden = true;
    actions.append(submit, edit, retry);
    let pending, reviewed, timer, response;
    const remember = () => {
      const { args, changed } = read();
      const message = response?.value || '';
      if (!changed && !message) state.approvalDrafts.delete(draftKey);
      else state.approvalDrafts.set(draftKey, { write: changed ? args : null, response: message });
    };
    function invalidate() {
      clearTimeout(timer);
      pending?.abort();
      reviewed = null;
      submit.disabled = true;
      submit.dataset.reviewBlocked = 'true';
    }
    if (request.allowed.includes('reject')) {
      const reject = button(t('Reject'), 'danger', async () => {
        invalidate();
        if (!await queueApprovalDecision(threadID, path, 'reject') && node.isConnected) refresh(false);
      });
      reject.dataset.decision = 'reject';
      actions.append(reject);
    }
    const scope = el('div', 'approval-scope-line small', detail.in_place
      ? t('This task writes directly to your original folder.')
      : t('Only the task copy will change. The file is checked again before writing.'));
    scope.classList.add(detail.in_place ? 'write-direct' : 'muted');
    node.append(scope, form, warn, panel, status, actions);
    if (request.allowed.includes('respond')) {
      const more = el('details', 'approval-more');
      more.open = !!draft?.response;
      more.append(el('summary', '', t('More options')));
      const inputs = el('div', 'approval-inputs');
      response = approvalResponseInput(inputs, draft?.response, remember);
      const reply = button(t('Respond without running'), 'danger', () => {
        queueApprovalRespond(threadID, path, response.value, draftKey);
      });
      reply.dataset.decision = 'respond';
      more.append(inputs, reply);
      node.append(more);
    }

    // A preview is valid for one exact form snapshot and one path. Refresh
    // before admission for an immediate explanation. The worker repeats the
    // check inside tool execution even if this client goes away.
    async function refresh(approve) {
      if (!node.isConnected || state.selectedDetail?.thread_id !== threadID) return;
      if (approve && (!reviewed || submit.disabled || state.answeringApproval)) return;
      const previous = reviewed;
      const { args, changed } = read();
      const signature = JSON.stringify(args);
      invalidate();
      pending = new AbortController();
      const signal = pending.signal;
      undo.hidden = !changed;
      retry.hidden = true;
      submit.dataset.decision = changed ? 'edit' : 'approve';
      status.textContent = approve ? t('Checking the file again…') : t('Preparing the change preview…');
      warn.textContent = '';
      if (!approve) panel.replaceChildren();
      const active = () => node.isConnected && !signal.aborted &&
        state.selectedDetail?.thread_id === threadID && state.selectedDetail?.task_id === detail.task_id;
      try {
        const next = await api(endpoint, { method: 'POST', signal, body: { thread_id: threadID, tool: request.tool, args } });
        if (!active()) return;
        const { condition } = next;
        if (!condition?.path || !condition.before || !condition.after ||
            typeof next.original !== 'string' || typeof next.proposed !== 'string') {
          throw new Error(t('Incomplete file preview. Refresh and try again.'));
        }
        const current = JSON.stringify(read().args);
        if (signature !== current) return refresh(false);
        status.textContent = '';
        if (approve && previous.signature === current && previous.condition.path === condition.path &&
            previous.condition.before === condition.before && previous.condition.after === condition.after) {
          if (state.answeringApproval) return;
          const decision = changed ? { type: 'edit_if', args, condition } : { type: 'approve_if', condition };
          const restore = discardApprovalDraftDuringQueue(draftKey);
          const accepted = await queueResumeAnswers(threadID, null, changed ? 'edited approval' : 'approve',
            approvalResumeBody(path, JSON.stringify(decision)));
          restore(accepted);
          if (!accepted && active()) refresh(false);
          return;
        }
        showReview(panel, next);
        reviewed = { signature, condition, original: next.original };
        submit.textContent = changed ? t('Apply my edits') : condition.before === 'absent'
          ? t('Create file') : request.tool === 'edit_file' ? t('Apply changes') : t('Replace file');
        submit.dataset.reviewBlocked = 'false';
        submit.disabled = state.answeringApproval;
        if (approve) {
          warn.textContent = t('The file changed. Nothing was submitted. Check the updated preview before approving again.');
          const suggestion = request.tool === 'write_file' && previous.signature === signature &&
            previous.condition.path === condition.path && combine(previous.original, next.original, next.proposed);
          if (suggestion) {
            const apply = button(t('Keep changes on other lines'), 'secondary small keep-lines', () => {
              setContent(suggestion);
              submit.focus();
            });
            warn.append(apply);
          }
          warn.scrollIntoView({ block: 'nearest' });
        }
      } catch (err) {
        if (!active()) return;
        panel.replaceChildren();
        status.textContent = '';
        warn.textContent = t('Cannot approve this change yet. {reason}', { reason: t(err.message) });
        retry.hidden = false;
      }
    }

    form.addEventListener('input', () => {
      remember();
      invalidate();
      warn.textContent = '';
      panel.replaceChildren();
      status.textContent = t('Preparing the change preview…');
      timer = setTimeout(() => refresh(false), 280);
    });
    invalidate();
    queueMicrotask(() => refresh(false));
  }
  return { supports, mount, combine };
})();
