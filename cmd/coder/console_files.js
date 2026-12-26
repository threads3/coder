'use strict';

// Both Studio and Results inspect a single, bounded response. The displayed
// content, its structural check, comparisons and download all use those bytes.
const filePreview = (() => {
  const textBytes = 512 * 1024;
  const textLimit = 20000;

  function versions(detail) {
    if (detail.in_place || detail.remote || !detail.thread_id || !Array.isArray(detail.branch_snapshots)) return [];
    return detail.branch_snapshots.filter(s => s?.thread === detail.thread_id && s.checkpoint && s.boundary_entry && !s.error);
  }

  function picker(snapshots, label, selected = '', origin = '') {
    const select = el('select', 'file-version');
    select.setAttribute('aria-label', label);
    select.add(new Option(t('Current file'), ''));
    for (const [i, snapshot] of snapshots.entries()) {
      const number = snapshots.length - i;
      const time = new Date(snapshot.created_at).toLocaleString();
      const caption = snapshot.boundary_entry === origin
        ? t('Branch start · {time}', { time }) : t('Turn {number} · {time}', { number, time });
      const option = new Option(caption, snapshot.boundary_entry);
      option.dataset.version = number;
      select.add(option);
    }
    select.value = selected;
    return select;
  }

  function badge(check) {
    const type = check.type.toUpperCase();
    const header = ['PNG', 'JPEG', 'PDF', 'GIF', 'ZIP'].includes(type);
    const unchecked = check.unchecked || /^(unchecked|unreadable):/.test(check.detail);
    const text = unchecked ? t('{type} unchecked', { type })
      : header ? (check.valid ? t('{type} header found', { type }) : t('{type} header missing', { type }))
      : check.valid ? t('{type} format OK', { type }) : t('{type} format error', { type });
    const node = el('span', 'delivered-file-validation ' + (unchecked ? 'unchecked' : check.valid ? 'valid' : 'invalid'), text);
    node.title = check.detail || '';
    return node;
  }

  // Keep the UI bounded even for delimiter-heavy files. Multiline quoted
  // values, doubled quotes, CRLF and TSVs use the same rules as the service.
  function tableRows(text, delimiter, rowLimit = 200, columnLimit = 40) {
    const rows = [];
    let field = '', row = [], quoted = false, cropped = false, started = false;
    const endField = () => {
      if (row.length < columnLimit) row.push(field);
      else cropped = true;
      field = '';
    };
    const endRow = () => {
      endField();
      rows.push(row);
      row = [];
      started = false;
    };
    for (let i = 0; i < text.length; i++) {
      const char = text[i];
      if (char !== '\n' && char !== '\r') started = true;
      if (quoted) {
        if (char === '"' && text[i + 1] === '"') { field += '"'; i++; }
        else if (char === '"') quoted = false;
        else field += char;
      } else if (char === '"' && !field) quoted = true;
      else if (char === delimiter) endField();
      else if (char === '\n' || (char === '\r' && text[i + 1] === '\n')) {
        if (char === '\r') i++;
        if (started) endRow();
        if (rows.length === rowLimit) { cropped ||= i + 1 < text.length; break; }
      } else field += char;
    }
    if (started) endRow();
    return { rows, cropped };
  }

  async function read(task, path, turn, signal, expected = null) {
    const response = await fetchWorkspaceFile(task, path, turn, signal, true);
    const raw = response.headers.get('X-Coder-File-Check');
    const check = raw ? JSON.parse(raw) : null;
    const size = Number(response.headers.get('Content-Length'));
    const limit = staticPreview.raster.test(path) ? 4 * 1024 * 1024 : textBytes;
    const mismatch = () => new Error(t('This file no longer matches the copy. Open another saved version or check the original task.'));
    if (expected && (size !== expected.size || size > 2 * 1024 * 1024)) {
      await response.body?.cancel();
      throw mismatch();
    }
    if (!expected && size > limit) {
      await response.body?.cancel();
      return { size, check };
    }
    const bytes = new Uint8Array(await response.arrayBuffer());
    if (expected && (bytes.length !== expected.size || await sha256HexBytes(bytes.buffer) !== expected.sha256)) throw mismatch();
    if (bytes.length > limit) return { size: bytes.length, check, blob: expected ? new Blob([bytes]) : undefined };
    let text = null;
    if (bytes.length <= textBytes && !bytes.includes(0)) {
      try { text = new TextDecoder('utf-8', { fatal: true }).decode(bytes); }
      catch (_) { /* Keep the download intact for other encodings. */ }
    }
    return { size: bytes.length, bytes, check, text, blob: new Blob([bytes]) };
  }

  function facts(data) {
    const node = el('div', 'file-facts');
    if (data.check) node.append(badge(data.check));
    node.append(el('span', '', t('file size {bytes} bytes', { bytes: data.size })));
    const { rows, columns } = data.check || {};
    if (rows) node.append(el('span', '', columns ? t('{rows} rows × {cols} columns', { rows, cols: columns }) : t('{rows} records', { rows })));
    if (data.check && !data.check.valid && !data.check.unchecked) {
      const mismatch = data.check.detail?.match(/^row (\d+) has (\d+) columns, expected (\d+)$/);
      if (mismatch) node.append(el('span', '', t('Row {row} has {got} columns, expected {expected}', {
        row: mismatch[1], got: mismatch[2], expected: mismatch[3],
      })));
      else if (data.check.detail) node.append(el('span', '', t(data.check.detail)));
    }
    return node;
  }

  function tabular(path, data) {
    if (!/\.[ct]sv$/i.test(path) || data.check?.valid === false || data.text == null) return null;
    return tableRows(data.text, /\.tsv$/i.test(path) ? '\t' : ',');
  }

  // Presentation only. Keep short values intact without parsing, rounding
  // or changing leading zeros. Long fields still wrap within the viewer.
  function compactCell(value) {
    return value.length > 0 && value.length <= 22 && (
      /^[^\s]{1,4}$/u.test(value) ||
      /^(?:[+\-−]?[¥￥$€£]?|[¥￥$€£][+\-−]?)\d[\d.,:/\-]*(?:[%％]|元)?$/.test(value)
    );
  }

  function renderTable(rows, highlights) {
    const wrap = el('div', 'markdown-table-wrap file-preview-table');
    const scroll = el('div', 'markdown-table-scroll');
    const table = el('table', 'markdown-table');
    for (const [i, row] of rows.entries()) {
      const tr = el('tr');
      for (const [j, cell] of row.entries()) {
        const td = el(i ? 'td' : 'th');
        if (i === 0) td.scope = 'col';
        if (compactCell(cell) && (!highlights || compactCell(highlights[i][j]))) td.classList.add('table-compact');
        if (highlights && highlights[i][j] !== cell) {
          td.classList.add('cell-change');
          td.append(el('del', '', highlights[i][j] || t('(empty)')), el('ins', '', cell || t('(empty)')));
        } else td.textContent = cell;
        tr.append(td);
      }
      table.append(tr);
    }
    scroll.append(table);
    wrap.append(scroll);
    return wrap;
  }

  function render(container, path, data, detail, turn, signal, revealDraft) {
    container.replaceChildren(facts(data));
    if (!data.blob) {
      container.append(el('p', 'muted small', staticPreview.raster.test(path)
        ? t('Image exceeds 4 MiB. Download to open it.')
        : t('File is larger than 512 KB; use download instead of preview.')));
      return;
    }
    const context = { task: detail.task_id, names: detail.artifacts?.patch?.file_names || [], turn, signal };
    if (staticPreview.showImage(container, path, data) || staticPreview.showDocument(container, path, data, context)) return;
    if (data.text == null) {
      container.append(el('p', 'muted small', t('Binary or non-UTF-8 file. Download to open it in another app.')));
      return;
    }
    if (!data.size) {
      container.append(el('p', 'muted small', t('This file is empty.')));
      return;
    }
    if (/\.(md|markdown)$/i.test(path) && data.text.length <= textLimit) {
      appendTranscriptMarkdown(container, data.text);
      return;
    }
    const table = tabular(path, data);
    if (table?.rows.length) {
      const wrap = renderTable(table.rows);
      if (tableInspect.eligible(table, data.check)) {
        const quote = !turn && revealDraft ? text => {
          if (!signal?.aborted && wrap.isConnected) revealDraft(text, detail);
        } : null;
        tableInspect.mount(wrap, table.rows, path, quote);
        mountTableReview(wrap, table.rows, path, quote);
      }
      container.append(wrap);
      if (table.cropped) container.append(el('p', 'muted small', t('Showing up to 200 rows and 40 columns. Download for all values.')));
      return;
    }
    container.append(el('pre', 'file-preview-text', data.text.slice(0, textLimit)));
    if (data.text.length > textLimit) container.append(el('p', 'muted small', t('Showing the first 20,000 characters. Download for the full file.')));
  }

  // LCS on a small middle window avoids cascading false changes when a line
  // is inserted. Cap the work *before* allocating the matrix or DOM nodes.
  function changedLines(before, after) {
    if (before.length > 80000 || after.length > 80000) return null;
    const a = before.split('\n'), b = after.split('\n');
    let start = 0, m = a.length, n = b.length;
    while (start < Math.min(m, n) && a[start] === b[start]) start++;
    while (m > start && n > start && a[m - 1] === b[n - 1]) { m--; n--; }
    const width = n - start + 1;
    if ((m - start + 1) * width > 1000000) return null;
    const lengths = new Uint32Array((m - start + 1) * width);
    const index = (i, j) => (i - start) * width + j - start;
    for (let i = m - 1; i >= start; i--) {
      for (let j = n - 1; j >= start; j--) {
        lengths[index(i, j)] = a[i] === b[j] ? lengths[index(i + 1, j + 1)] + 1
          : Math.max(lengths[index(i + 1, j)], lengths[index(i, j + 1)]);
      }
    }
    const rows = [];
    let added = 0, removed = 0;
    for (let i = start, j = start; i < m || j < n;) {
      if (i < m && j < n && a[i] === b[j]) { i++; j++; continue; }
      const minus = j === n || (i < m && lengths[index(i + 1, j)] >= lengths[index(i, j + 1)]);
      if (rows.length < 150) rows.push({ minus, line: 1 + (minus ? i : j), text: minus ? a[i] : b[j] });
      if (minus) { i++; removed++; } else { j++; added++; }
    }
    return { added, removed, rows };
  }

  function compare(container, path, previous, selected, tooLarge) {
    container.replaceChildren();
    const notice = message => container.append(el('p', 'file-comparison-note', message));
    if (!previous.bytes || !selected.bytes) return notice(t('File too large to compare here. Download both versions.'));
    if (previous.size === selected.size && previous.bytes.every((x, i) => selected.bytes[i] === x)) {
      return notice(t('The two files are byte-for-byte identical.'));
    }
    if (previous.text == null || selected.text == null || previous.text === selected.text) {
      return notice(t('The file bytes changed. Download both versions for an exact comparison.'));
    }
    const left = tabular(path, previous), right = tabular(path, selected);
    // Only call these cell changes when the header and row labels line up.
    // Reordered/inserted records and cropped tables fall back to line changes.
    if (left && right && !left.cropped && !right.cropped && left.rows.length === right.rows.length &&
        left.rows.length > 1 && left.rows.every((row, i) => row.length === right.rows[i].length &&
          row[0] === right.rows[i][0] && (i || row.every((cell, j) => cell === right.rows[i][j])))) {
      let count = 0;
      left.rows.forEach((row, i) => row.forEach((cell, j) => { if (cell !== right.rows[i][j]) count++; }));
      if (count) {
        notice(t('{count} cells changed. The previous values are crossed out.', { count }));
        container.append(renderTable(right.rows, left.rows));
        return;
      }
    }
    const diff = changedLines(previous.text, selected.text);
    if (!diff) return notice(tooLarge || t('File too large to compare here. Download both versions.'));
    notice(t('{added} lines added · {removed} removed', diff));
    const lines = el('div', 'file-comparison-lines');
    for (const row of diff.rows) {
      const line = el('div', row.minus ? 'diff-del' : 'diff-add');
      line.append(el('span', '', (row.minus ? '− ' : '+ ') + row.line), el('code', '', row.text.replace(/\r$/, '␍') || '↵'));
      lines.append(line);
    }
    container.append(lines);
    if (diff.added + diff.removed > diff.rows.length) notice(t('Showing the first 150 changed lines.'));
  }

  return { versions, picker, badge, read, render, compare, tableRows, changedLines };
})();
