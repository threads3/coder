'use strict';

// The task brief has no special model authority. It becomes visible user
// text only when the operator sends a new message from the console. Existing
// queue records, approval edits and separate questions retain their own input.
function createTaskBrief() {
  const opener = $('briefOpen');
  const bar = $('briefBar');
  const summary = $('briefSummary');
  const skip = $('briefSkip');
  let owner = '', brief, changed = false, excluded = false, editor;

  opener.querySelector('span').textContent = opener.title = t('Task brief');
  opener.setAttribute('aria-label', opener.title);
  opener.addEventListener('click', open);
  summary.addEventListener('click', open);
  skip.addEventListener('click', () => {
    excluded = !excluded;
    updateRevisionControls();
    $('revisionPrompt').focus();
  });

  function close() {
    editor?.close();
    editor = null;
  }

  function clear() {
    close();
    brief = null;
    owner = '';
    excluded = changed = false;
    bar.hidden = opener.hidden = true;
  }

  function identity(detail) {
    if (detail?.task_id !== state.selected || !detail?.thread_id || !detail.brief || !state.token) return '';
    return JSON.stringify([detail.task_id, detail.thread_id]);
  }

  function sync(detail, receipt) {
    const id = identity(detail);
    if (id !== owner) clear();
    if (!id) return false;
    owner = id;
    // An old poll may finish after a successful save. Never roll back the
    // version used by the composer, even for a single render.
    if (!brief || detail.brief.revision > brief.revision) {
      changed = !!brief;
      brief = detail.brief;
      editor?.update();
    }
    const editing = !!state.editingOperatorMessage;
    const active = !!brief.text || changed;
    const busy = editing || state.queueingRevision || !!receipt;
    opener.hidden = active || editing || !!receipt;
    opener.disabled = busy;
    bar.hidden = !active || editing || !!receipt;
    summary.disabled = skip.disabled = busy;
    skip.hidden = changed;
    if (!bar.hidden) {
      bar.classList.toggle('brief-changed', changed);
      bar.classList.toggle('brief-off', excluded);
      const label = changed ? t('Brief changed · review before sending') :
        excluded ? t('Brief off for this message') : t('Including brief v{version}', { version: brief.revision });
      summary.title = brief.text ? label + '\n' + brief.text : label;
      summary.textContent = label + (brief.text ? ' · ' + brief.text.split('\n')[0] : '');
      skip.textContent = excluded ? t('Include') : t('Skip once');
    }
    return changed && !busy;
  }

  function conflict() {
    changed = true;
    setMessage(t('The task brief changed. No message was sent. Review the current version and send again.'));
  }

  function prepare(detail, text, retry) {
    // Retry only the exact text checked by the receipt digest. In particular
    // a retry of an unpinned message can never acquire a new brief.
    if (retry && retry.briefRevision == null) return { text };
    if (!identity(detail)) return retry ? null : { text };
    if (!brief || identity(detail) !== owner || changed || (retry && retry.briefRevision !== brief.revision)) {
      setMessage(t('Review the updated task brief before sending.'));
      return null;
    }
    if (!brief.text || (excluded && !retry)) return { text };
    // Keep the latest correction last in both model input and line search.
    // Retries must reproduce the same text after a language switch.
    const locale = retry?.briefLocale || document.documentElement.lang;
    const header = t('Task brief v{version} · use these requirements unless the current message corrects them', {
      version: brief.revision,
    }, locale);
    const current = t('Current message', null, locale);
    return { text: header + '\n' + brief.text + '\n\n' + current + '\n' + text, revision: brief.revision, locale };
  }

  function button(style, label, action) {
    const control = el('button', style, label);
    control.type = 'button';
    control.addEventListener('click', action);
    return control;
  }

  function history(detail, field, message) {
    const section = el('details', 'brief-history');
    section.append(el('summary', '', t('Find an earlier instruction')));
    section.append(el('p', 'muted small', t('Search your admitted inputs from the last 200 messages in this task, newest first. Check for later corrections.')));
    const search = el('input', 'brief-find');
    search.type = 'search';
    search.placeholder = t('Search my instructions');
    search.setAttribute('aria-label', search.placeholder);
    search.maxLength = 120;
    const results = el('div', 'brief-results');
    const rows = (detail.operator_messages || []).filter(row => row.task === detail.task_id &&
      row.thread === detail.thread_id && row.state === 'admitted' && row.operator_prompt)
      .sort((a, b) => b.sequence - a.sequence).slice(0, 200);
    section.append(search, results);

    // In a single long note the last matching line often supersedes an
    // earlier instruction. Do not silently return only the first occurrence.
    function* instructions(pattern) {
      for (const row of rows) {
        const text = row.operator_prompt.replace(/\r\n?/g, '\n');
        if (!pattern) {
          yield { row, text, line: text, index: 0 };
          continue;
        }
        if (!pattern.test(text)) continue;
        const lines = text.split('\n');
        for (let i = lines.length - 1; i >= 0; i--) {
          const index = lines[i].search(pattern);
          if (index >= 0) yield { row, text, line: lines[i], number: i + 1, index };
        }
      }
    }

    let matches, current;
    const more = button('secondary brief-more', t('Show more matches'), () => {
      const before = results.childElementCount;
      page();
      results.children[before]?.querySelector('button')?.focus();
    });
    section.append(more);

    function show() {
      const query = search.value.trim();
      const pattern = query && new RegExp(query.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'), 'iu');
      results.replaceChildren();
      matches = instructions(pattern);
      current = matches.next();
      page();
    }

    function page() {
      for (let i = 0; i < 6 && !current.done; i++, current = matches.next()) {
        const { row, text, line, number, index } = current.value;
        const card = el('div', 'brief-result');
        const heading = el('div', 'brief-line');
        heading.append(el('span', 'muted', new Date(row.created_at).toLocaleString()));
        const preview = el('textarea', 'brief-original');
        preview.readOnly = true;
        preview.rows = 3;
        preview.value = line;
        if (number) heading.append(el('span', 'muted', t('Line {line}', { line: number })));
        preview.setAttribute('aria-label', t('Original instruction'));
        const use = button('secondary brief-use', number ? t('Add line') : t('Add to brief'), () => {
          const selected = preview.value.slice(preview.selectionStart, preview.selectionEnd) || preview.value;
          const joined = [field.value.trimEnd(), selected.trim()].filter(Boolean).join('\n');
          if (joined.length > field.maxLength) {
            message.textContent = t('Select a shorter passage from the original instruction first.');
            return;
          }
          field.value = joined;
          field.dispatchEvent(new Event('input'));
          field.focus();
          field.setSelectionRange(joined.length, joined.length);
          section.open = false;
        });
        heading.append(use);
        card.append(heading, preview);
        results.append(card);
        if (number && text !== line) {
          const context = el('details', 'brief-context');
          context.append(el('summary', '', t('Original instruction')));
          context.addEventListener('toggle', () => {
            if (context.open && !context.querySelector('pre')) context.append(el('pre', '', text));
          });
          card.append(context);
          preview.scrollTop = preview.scrollHeight * index / Math.max(1, preview.value.length);
        }
      }
      more.hidden = current.done;
      if (!results.childElementCount) results.append(el('p', 'muted small', t('No matching instructions in this window.')));
    }
    search.addEventListener('input', show);
    section.addEventListener('toggle', () => {
      if (!section.open) return;
      if (!results.childElementCount) show();
      search.focus();
    });
    return section;
  }

  function open() {
    const detail = state.selectedDetail;
    const id = identity(detail);
    if (!id || owner !== id || editor || !brief || state.editingOperatorMessage || state.queueingRevision) return;
    const dialog = el('dialog', 'brief-dialog');
    dialog.setAttribute('aria-label', t('Task brief'));
    const heading = el('div', 'brief-line');
    heading.append(el('h2', '', t('Task brief')), button('ghost brief-close', t('Close'), () => dialog.close()));
    const help = el('p', 'brief-help', t('Saved on this service for this task. Future messages in this console include the brief unless you skip it. Saving alone does not send a message or change work in progress.'));
    const label = el('label', 'brief-field', t('Requirements to keep'));
    const field = el('textarea', 'brief-text');
    field.rows = 5;
    field.maxLength = 2000;
    field.placeholder = t('For example, use only this quarter, keep amounts in USD and flag missing figures.');
    field.value = brief.text;
    label.append(field);
    const info = el('div', 'brief-line brief-meta');
    const version = el('span');
    const count = el('span');
    info.append(version, count);
    const message = el('p', 'brief-message');
    message.setAttribute('role', 'status');
    const conflictBox = el('div', 'brief-conflict');
    const latest = el('pre');
    const controls = el('div', 'brief-line brief-actions');
    const remove = button('ghost brief-remove', t('Remove brief'), () => {
      if (window.confirm(t('Remove the brief for future messages? Previously sent messages keep their text.'))) save('');
    });
    const submit = button('brief-save', t('Save brief'), () => save(field.value.trim()));
    controls.append(remove, submit);
    let base = brief, pending, disposed = false, comparing = false;
    conflictBox.append(el('strong', '', t('Another window updated the brief. Your edits are still above.')), latest,
      button('secondary brief-reload', t('Load latest'), () => {
        if (field.value !== base.text && !window.confirm(t('Replace your unsaved edits with the latest version?'))) return;
        field.value = brief.text;
        base = brief;
        comparing = false;
        message.textContent = '';
        refresh();
      }),
      button('secondary brief-keep', t('Keep editing after review'), () => {
        base = brief;
        comparing = true;
        message.textContent = t('Compare your edits with the version you reviewed before saving.');
        refresh();
        field.focus();
      }));

    function valid() {
      return !disposed && dialog.open && owner === id && identity(state.selectedDetail) === id;
    }

    function refresh() {
      const stale = base.revision !== brief.revision;
      conflictBox.hidden = !stale && !comparing;
      conflictBox.querySelector('.brief-keep').hidden = !stale;
      if (!conflictBox.hidden) latest.textContent = t('Version {version}', { version: brief.revision }) +
        '\n' + (brief.text || t('The brief was removed.'));
      const same = field.value.trim() === base.text;
      version.textContent = base.revision ? t('Version {version}', { version: base.revision }) : t('New brief');
      count.textContent = field.value.length + ' / ' + field.maxLength;
      submit.textContent = same && changed ? t('Use reviewed version') : t('Save brief');
      submit.disabled = !!pending || stale || (same ? !changed : !field.value.trim());
      remove.hidden = !base.text;
      remove.disabled = !!pending || stale;
      field.disabled = !!pending;
      dialog.querySelector('.brief-find').disabled = !!pending;
      for (const control of dialog.querySelectorAll('.brief-history button, .brief-conflict button')) control.disabled = !!pending;
    }

    async function save(text) {
      if (!valid() || pending || base.revision !== brief.revision) return;
      if (base.text === text) {
        changed = excluded = false;
        close();
        updateRevisionControls();
        return;
      }
      const request = pending = new AbortController();
      const timeout = setTimeout(() => request.abort(), 15000);
      message.textContent = t('Saving…');
      refresh();
      try {
        const saved = await api('/coder/v1/tasks/' + encodeURIComponent(detail.task_id) + '/brief', {
          method: 'POST', signal: request.signal,
          body: { thread_id: detail.thread_id, base_revision: base.revision, text },
        });
        if (!valid()) return;
        if (saved.revision < brief.revision) {
          message.textContent = t('The brief changed again. Review the latest version.');
          return;
        }
        brief = saved;
        changed = excluded = false;
        state.selectedDetail.brief = saved;
        close();
        updateRevisionControls();
        setMessage(text ? t('Task brief saved. No message sent.') : t('Brief removed. Sent messages are unchanged.'), false);
        $('revisionPrompt').focus();
      } catch (err) {
        if (!valid()) return;
        message.textContent = err.code === 'brief_changed' ? t('The brief changed again. Review the latest version.') :
          t('Save not confirmed. Check the current version before retrying.');
        await refreshDetail(false);
      } finally {
        clearTimeout(timeout);
        pending = null;
        if (valid()) refresh();
      }
    }

    function dispose() {
      disposed = true;
      pending?.abort();
      dialog.close();
      dialog.remove();
      if (editor?.close === dispose) editor = null;
    }
    editor = { close: dispose, update: refresh };
    field.addEventListener('input', () => { message.textContent = ''; refresh(); });
    dialog.addEventListener('close', dispose, { once: true });
    dialog.append(heading, help, label, info, conflictBox, history(detail, field, message), message, controls);
    document.body.append(dialog);
    refresh();
    dialog.showModal();
    field.focus();
    field.setSelectionRange(field.value.length, field.value.length);
  }

  return { sync, prepare, clear, close, conflict, accepted() { excluded = false; } };
}
