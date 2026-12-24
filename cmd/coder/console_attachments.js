'use strict';

// Local review happens before staging. Keep the original bytes for a deliberate
// reset, separate from the object sent by stageQuickAttachments. Never put the
// contents of either version, or the search term, in tab storage.
const attachmentReview = (() => {
  const originals = new WeakMap();
  const maxBytes = 512 * 1024;
  const utf8 = new TextEncoder();
  let active;

  function uploadName(name) {
    // Match the service's whitespace rules and byte limit before the first
    // file in a multi-file intake can be staged.
    const trimmed = name.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, '');
    if (!trimmed || trimmed.startsWith('.') || /[\\/\p{Cc}]/u.test(trimmed) || utf8.encode(trimmed).length > 120) return '';
    return trimmed;
  }

  function read(file) {
    if (!file?.size || file.size > maxBytes) return null;
    try {
      const bytes = Uint8Array.from(atob(file.contentBase64), ch => ch.charCodeAt(0));
      if (bytes.length !== file.size) return null;
      // Retain an optional BOM. Masking must not change line endings, encoding
      // or punctuation elsewhere in the source.
      const text = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(bytes);
      return /[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]/.test(text) ? null : text;
    } catch (_) {
      return null;
    }
  }

  function encoded(text) {
    const bytes = utf8.encode(text);
    if (!bytes.length || bytes.length > maxBytes) throw new RangeError('attachment size');
    let binary = '';
    for (let i = 0; i < bytes.length; i += 8192) {
      binary += String.fromCharCode(...bytes.subarray(i, i + 8192));
    }
    return { size: bytes.length, contentBase64: btoa(binary) };
  }

  // Only literal single-line matches. Avoid creating a node or allocating a
  // new string per match when the query occurs throughout a large document.
  function matches(text, term, offsets) {
    if (!term.trim() || term.length > 512 || /[\r\n\uD800-\uDFFF]/u.test(term)) return 0;
    let start = 0, n = 0;
    while ((start = text.indexOf(term, start)) >= 0) {
      offsets?.push(start);
      n++;
      start += term.length;
    }
    return n;
  }

  function lineNumber(text, end) {
    let n = 1;
    for (let i = 0; i < end; i++) {
      if (text[i] === '\r' || (text[i] === '\n' && text[i - 1] !== '\r')) n++;
    }
    return n;
  }

  function mask(text, term) {
    const count = matches(text, term);
    if (!count) return null;
    const mark = ['*', '#', '•', '×'].find(ch => !term.includes(ch));
    if (!mark) return null;
    const replacement = mark.repeat(3);
    if (utf8.encode(text).length + count * (utf8.encode(replacement).length - utf8.encode(term).length) > maxBytes) return null;
    return text.replaceAll(term, replacement);
  }

  function button(style, label, action) {
    const node = el('button', style, label);
    node.type = 'button';
    node.addEventListener('click', action);
    return node;
  }

  function close() {
    active?.();
  }

  function open(file, trigger) {
    if (trigger.disabled || !quickAttachments().includes(file) || $('quickIntakeForm').dataset.intakeSubmitting === 'true') return;
    close();
    const dialog = el('dialog', 'reader-dialog attachment-dialog');
    const title = t('Review attachment');
    dialog.setAttribute('aria-label', title);
    const heading = el('div', 'reader-row');
    const cancel = button('ghost attachment-cancel', t('Close'), dismiss);
    heading.append(el('h2', '', title), cancel);
    const meta = el('div', 'attachment-meta');
    meta.dir = 'auto';
    const original = originals.get(file) || file;
    const initial = read(file);
    let draft = initial;
    const info = el('div', 'muted reader-info');
    info.setAttribute('role', 'status');
    const body = el('pre', 'reader-body attachment-body');
    body.tabIndex = 0;
    body.setAttribute('aria-label', t('Local file contents'));
    const toolbar = el('div', 'attachment-tools');
    const term = el('input', 'reader-find attachment-term');
    term.type = 'text';
    term.autocomplete = 'off';
    term.autocapitalize = 'off';
    term.spellcheck = false;
    term.setAttribute('autocorrect', 'off');
    // Keep an overflow character so pasted or typed text over the limit
    // cannot become a different, shorter query with valid matches.
    term.maxLength = 513;
    term.placeholder = t('Select text below or type an exact value');
    term.setAttribute('aria-label', t('Text to hide in this copy'));
    const previous = button('secondary attachment-previous', '↑', () => move(-1));
    const next = button('secondary attachment-next', '↓', () => move(1));
    previous.title = t('Previous match');
    next.title = t('Next match');
    previous.setAttribute('aria-label', previous.title);
    next.setAttribute('aria-label', next.title);
    const hide = button('secondary attachment-mask', t('Hide matches'), replace);
    const reset = button('ghost attachment-reset', t('Restore original'), () => {
      draft = read(original);
      update(t('Original restored in preview. Review it before applying.'));
    });
    const save = button('attachment-apply', t('Use this copy'), apply);
    const actions = el('div', 'reader-row attachment-actions');
    const note = el('p', 'muted reader-info', t('Review locally. The file on disk stays unchanged. Only exact, case-sensitive matches are hidden.'));
    let matchesAt = [], current = 0;
    const controls = el('div', 'attachment-controls');
    controls.append(previous, next, hide);
    toolbar.append(term, controls);
    actions.append(reset, save);
    dialog.append(heading, meta, note, toolbar, info, body, actions);

    function update(message) {
      term.value = '';
      matchesAt = [];
      previous.disabled = next.disabled = hide.disabled = true;
      const bytes = draft === null ? file.size : utf8.encode(draft).length;
      meta.textContent = t('{name} · {size} bytes', { name: file.name, size: bytes.toLocaleString() });
      body.textContent = draft;
      info.textContent = message;
      reset.disabled = draft === initial && original === file;
      save.disabled = draft === initial;
      cancel.textContent = draft === initial ? t('Close') : t('Discard preview');
    }

    function find(highlight = true) {
      current = -1;
      matchesAt = [];
      const count = matches(draft, term.value, matchesAt);
      hide.disabled = count === 0;
      previous.disabled = next.disabled = count < 2;
      info.textContent = term.value.length > 512 ? t('Select up to 512 characters on one line.') :
        term.value ? t('{count} exact matches', { count }) : status();
      // Do not replace the active selection during a pointer drag.
      if (!highlight) return;
      if (count) move(1);
      else if (body.querySelector('mark')) body.textContent = draft;
    }

    function move(step) {
      if (!matchesAt.length) return;
      if (current < 0 && step < 0) current = 0;
      current = (current + step + matchesAt.length) % matchesAt.length;
      const start = matchesAt[current], end = start + term.value.length;
      const mark = el('mark', '', draft.slice(start, end));
      body.replaceChildren(draft.slice(0, start), mark, draft.slice(end));
      info.textContent = t('Match {current} of {total} · line {line}', {
        current: current + 1, total: matchesAt.length,
        line: lineNumber(draft, start),
      });
      mark.scrollIntoView({ block: 'center', inline: 'nearest' });
    }

    function status() {
      if (draft !== initial) return t('Preview only. Choose Use this copy to keep these changes.');
      return originals.has(file) ? t('This is the edited copy for the task.') : t('Original attachment');
    }

    function selection() {
      const range = window.getSelection();
      if (!range || range.isCollapsed || !body.contains(range.anchorNode) || !body.contains(range.focusNode)) return;
      const selected = range.toString();
      if (!matches(draft, selected)) {
        term.value = '';
        find(false);
        info.textContent = t('Select up to 512 characters on one line.');
        return;
      }
      term.value = selected;
      find(false);
    }

    function replace() {
      if (hide.disabled) return;
      const count = matches(draft, term.value);
      const next = mask(draft, term.value);
      if (next === null) {
        info.textContent = t('Cannot hide this text within the preview limit. Try a more specific value.');
        return;
      }
      draft = next;
      update(t('Hidden in {count} places. Choose Use this copy to keep the changes.', { count }));
      save.focus();
    }

    function apply() {
      if (save.disabled || !quickAttachments().includes(file) || $('quickIntakeForm').dataset.intakeSubmitting === 'true') return;
      const data = encoded(draft);
      if (data.contentBase64 === original.contentBase64) originals.delete(file);
      else if (!originals.has(file)) originals.set(file, { size: file.size, contentBase64: file.contentBase64 });
      Object.assign(file, data);
      const index = quickAttachments().indexOf(file);
      dispose();
      renderAttachChips();
      $('quickAttachChips').querySelectorAll('.attach-chip-review')[index]?.focus({ preventScroll: true });
    }

    function dismiss() {
      if (draft !== initial && !window.confirm(t('Discard these changes? The previously attached version will be used.'))) return;
      dispose();
    }

    function dispose() {
      if (active !== dispose) return;
      active = null;
      document.removeEventListener('selectionchange', selection);
      term.value = '';
      body.textContent = '';
      dialog.close();
      dialog.remove();
    }

    if (initial === null) {
      note.textContent = t('Local review supports UTF-8 text up to 512 KiB. This attachment has not been reviewed.');
      meta.textContent = t('{name} · {size} bytes', { name: file.name, size: file.size.toLocaleString() });
      body.textContent = t('Remove it before starting if you are unsure what it contains.');
      toolbar.remove();
      info.remove();
      actions.remove();
      dialog.classList.add('attachment-unavailable');
    } else {
      update(status());
      document.addEventListener('selectionchange', selection);
      term.addEventListener('input', () => find());
      term.addEventListener('paste', event => {
        // Single-line inputs discard newlines in pasted text. Do not hide a
        // concatenation the user never intended to search for.
        const pasted = event.clipboardData?.getData('text/plain') || '';
        if (!/[\r\n]/.test(pasted) && pasted.length <= 512) return;
        event.preventDefault();
        term.value = '';
        find();
        info.textContent = t('Select up to 512 characters on one line.');
      });
      term.addEventListener('keydown', event => {
        if (event.key === 'Enter' && !event.isComposing) {
          event.preventDefault();
          move(event.shiftKey ? -1 : 1);
        }
      });
    }
    active = dispose;
    dialog.addEventListener('cancel', event => { event.preventDefault(); dismiss(); });
    dialog.addEventListener('close', dispose, { once: true });
    trigger.focus({ preventScroll: true });
    document.body.append(dialog);
    dialog.showModal();
    cancel.focus();
  }

  return { open, close, edited: file => originals.has(file), read, encoded, matches, mask, lineNumber, uploadName };
})();
