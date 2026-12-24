'use strict';

// Keep long messages compact without dropping a correction near the end.
// Only use the original block already in the transcript. Partial markdown,
// HTML, links and tool instructions are always inert in this view.
const messageReader = (() => {
  let active;
  const normalized = text => text.replace(/\r\n?/g, '\n');

  function excerpt(text) {
    if (text.length <= 6000) return null;
    let left = 220, right = text.length - 320;
    if (/[\uDC00-\uDFFF]/.test(text[left])) left--;
    if (/[\uDC00-\uDFFF]/.test(text[right])) right++;
    const head = normalized(text.slice(0, left)).trimEnd().split('\n').slice(0, 3).join('\n');
    const tail = normalized(text.slice(right)).replace(/^\n+/, '').trimEnd().split('\n').slice(-4).join('\n');
    return { head, tail };
  }

  // Store offsets only. The dialog creates one mark even when a very common
  // term occurs tens of thousands of times.
  function matches(text, query) {
    const positions = [];
    if (!query || query.length > 160) return positions;
    const pattern = new RegExp(query.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'), 'giu');
    let match;
    while ((match = pattern.exec(text))) positions.push(match.index);
    return positions;
  }

  function lineAt(text, index) {
    const start = text.lastIndexOf('\n', index - 1) + 1;
    const end = text.indexOf('\n', index);
    let number = 1;
    for (let i = 0; i < start; i++) if (text[i] === '\n') number++;
    return { number, text: text.slice(start, end < 0 ? undefined : end) };
  }

  function button(style, label, action) {
    const node = el('button', style, label);
    node.type = 'button';
    node.addEventListener('click', action);
    return node;
  }

  function append(parent, value) {
    const text = String(value ?? '');
    if (!text.trim()) return;
    const parts = excerpt(text);
    if (!parts) return appendTranscriptMarkdown(parent, text);
    const wrap = el('div', 'message-excerpt');
    const opener = button('secondary reader-open', t('Read full text'), () => open(text, opener));
    wrap.append(el('div', 'transcript-text', parts.head), opener, el('div', 'transcript-text', parts.tail));
    parent.append(wrap);
  }

  function close() {
    active?.();
  }

  function open(text, trigger) {
    close();
    const task = state.selected;
    const thread = state.selectedDetail?.thread_id;
    const display = normalized(text);
    const dialog = el('dialog', 'reader-dialog');
    const title = t('Full text');
    dialog.setAttribute('aria-label', title);
    const heading = el('div', 'reader-row');
    heading.append(el('h2', '', title), button('ghost reader-close', t('Close'), () => dialog.close()));
    const toolbar = el('div', 'reader-toolbar');
    const input = el('input', 'reader-find');
    input.type = 'search';
    input.maxLength = 160;
    input.placeholder = t('Find in this message');
    input.setAttribute('aria-label', input.placeholder);
    const prev = button('secondary reader-previous', '↑', () => move(-1));
    const next = button('secondary reader-next', '↓', () => move(1));
    prev.title = t('Previous match');
    next.title = t('Next match');
    prev.setAttribute('aria-label', prev.title);
    next.setAttribute('aria-label', next.title);
    toolbar.append(input, prev, next);
    const info = el('div', 'muted reader-info');
    info.setAttribute('role', 'status');
    const body = el('pre', 'reader-body', display);
    body.tabIndex = 0;
    const actions = el('div', 'reader-row reader-actions');
    const copy = copyButton(() => text, t('Copy full text'), t('Copy full text'));
    const save = button('secondary reader-save', t('Download text'), () => {
      downloadBlob(new Blob([text], { type: 'text/plain;charset=utf-8' }), 'message.txt');
    });
    const quote = button('reader-quote', t('Quote selection'), add);
    actions.append(copy, save, quote);
    dialog.append(heading, toolbar, info, body, actions);
    const stats = t('{lines} lines · {size} bytes', {
      lines: countLines(display).toLocaleString(), size: new TextEncoder().encode(text).length.toLocaleString(),
    });
    let hits = [], at = 0, line, selected = '';

    function canQuote() {
      return task && state.selected === task && thread && state.selectedDetail?.thread_id === thread &&
        !state.queueingRevision && !state.editingOperatorMessage && !revisionReceipts.pending(state.selectedDetail);
    }

    function selection() {
      const range = window.getSelection();
      selected = range && !range.isCollapsed && body.contains(range.anchorNode) && body.contains(range.focusNode)
        ? normalizeQuoteSelectionText(range.toString()) : '';
      if (!selected.trim()) selected = '';
      quote.textContent = !selected && line ? t('Quote this line') : t('Quote selection');
      quote.disabled = !(selected || line) || !canQuote();
    }

    function add() {
      const value = selected || line?.text;
      if (!value || !canQuote()) return;
      dispose();
      appendQuoteToDraft(value);
    }

    function show() {
      prev.disabled = next.disabled = hits.length < 2;
      line = null;
      if (!hits.length) {
        if (body.querySelector('mark')) body.textContent = display;
        info.textContent = input.value ? t('No matches in this message.') : stats;
      } else {
        const start = hits[at], end = start + input.value.length;
        line = lineAt(display, start);
        const mark = el('mark', '', display.slice(start, end));
        body.replaceChildren(display.slice(0, start), mark, display.slice(end));
        info.textContent = t('Match {current} of {total} · line {line}', {
          current: at + 1, total: hits.length, line: line.number,
        });
        mark.scrollIntoView({ block: 'center' });
      }
      selection();
    }

    function move(step) {
      if (!hits.length) return;
      at = (at + hits.length + step) % hits.length;
      show();
    }

    function dispose() {
      document.removeEventListener('selectionchange', selection);
      if (active === dispose) active = null;
      dialog.close();
      dialog.remove();
    }

    quote.addEventListener('mousedown', event => event.preventDefault());
    document.addEventListener('selectionchange', selection);
    input.addEventListener('input', () => {
      hits = matches(display, input.value);
      at = 0;
      show();
    });
    dialog.addEventListener('keydown', event => {
      if (event.isComposing) return;
      if (event.target === input && event.key === 'Enter') {
        event.preventDefault();
        move(event.shiftKey ? -1 : 1);
      } else if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'f') {
        event.preventDefault();
        input.focus();
        input.select();
      }
    });
    dialog.addEventListener('close', dispose, { once: true });
    active = dispose;
    trigger.focus({ preventScroll: true });
    document.body.append(dialog);
    dialog.showModal();
    input.focus();
    show();
  }

  return { append, close, excerpt, matches, lineAt };
})();
