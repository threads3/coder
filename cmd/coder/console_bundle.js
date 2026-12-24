'use strict';

// ZIP downloads are restricted to one saved turn. The archive picker owns
// its selection and never toggles any review or publication permission.
function appendBundlePicker(host, detail) {
  const snapshots = filePreview.versions(detail);
  if (!snapshots.length || !detail.artifacts?.patch?.file_names?.length) return;
  const action = (style, caption, onClick) => {
    const button = el('button', style, caption);
    button.type = 'button';
    button.addEventListener('click', onClick);
    return button;
  };
  const trigger = action('secondary bundle-open', t('Download as ZIP'), open);
  host.append(trigger);

  function open() {
    const dialog = el('dialog', 'bundle-dialog');
    dialog.setAttribute('aria-label', t('Download as ZIP'));
    const head = el('div', 'bundle-head');
    const close = action('ghost bundle-close', t('Close'), () => dialog.close());
    head.append(el('h2', '', t('Download as ZIP')), close);
    const version = filePreview.picker(snapshots, t('Saved version for ZIP'), snapshots[0].boundary_entry, detail.branch_boundary_entry);
    version.remove(0); // No mutable workspace option.
    version.addEventListener('change', load);
    const label = el('label', 'bundle-version', t('Saved version for ZIP'));
    label.append(version);
    const help = el('p', 'bundle-help', t('Choose files from one saved turn. Folders are preserved. Original attachments and unsaved changes stay out.'));
    const controls = el('div', 'bundle-toolbar');
    const all = el('input');
    all.type = 'checkbox';
    const toggle = el('label', 'bundle-all');
    toggle.append(all, t('Select all'));
    const total = el('span', 'bundle-total');
    total.setAttribute('role', 'status');
    controls.append(toggle, total);
    const list = el('div', 'bundle-list');
    const message = el('p', 'bundle-message');
    message.setAttribute('role', 'status');
    const foot = el('div', 'bundle-actions');
    const retry = action('secondary bundle-retry', t('Reload file list'), load);
    const download = action('bundle-download', t('Download ZIP'), save);
    foot.append(retry, download);
    dialog.append(head, label, help, controls, list, message, foot);
    let operation, manifest, rows = [];

    function url() {
      return '/coder/v1/tasks/' + encodeURIComponent(detail.task_id) + '/bundle?turn=' + encodeURIComponent(version.value);
    }

    function current(request) {
      return dialog.isConnected && dialog.open && !request.signal.aborted && operation === request &&
        detail.task_id === state.selectedDetail?.task_id && detail.thread_id === state.selectedDetail?.thread_id;
    }

    function selected() {
      return rows.filter(row => row.check.checked).map(row => row.file);
    }

    function summary() {
      const chosen = selected();
      const bytes = chosen.reduce((n, file) => n + file.size, 0);
      const over = bytes > manifest.max_bytes || chosen.length > manifest.max_files;
      const format = n => n.toLocaleString();
      total.textContent = t('{count} selected · {bytes} bytes', { count: chosen.length, bytes: format(bytes) });
      all.checked = chosen.length > 0 && chosen.length === rows.length;
      all.indeterminate = chosen.length > 0 && !all.checked;
      download.disabled = !chosen.length || over;
      message.classList.toggle('bundle-error', over);
      message.textContent = over
        ? t('Select at most {files} files and {mib} MiB in total.', { files: manifest.max_files, mib: manifest.max_bytes / 1048576 })
        : manifest.omitted
          ? t('{count} paths excluded. Only changed, eligible files up to 8 MiB from the first 100 listed paths are available.', { count: manifest.omitted })
          : t('Review your selection for private data before sharing the ZIP.');
    }

    all.addEventListener('change', () => {
      for (const row of rows) row.check.checked = all.checked;
      summary();
    });

    function failed(text) {
      message.textContent = text;
      message.classList.add('bundle-error');
      retry.hidden = false;
      controls.hidden = list.hidden = true;
      download.disabled = true;
    }

    async function load() {
      operation?.abort();
      const request = operation = new AbortController();
      rows = [];
      list.replaceChildren();
      retry.hidden = controls.hidden = list.hidden = true;
      message.classList.remove('bundle-error');
      message.textContent = t('Loading saved outputs…');
      download.disabled = true;
      try {
        const data = await api(url(), { signal: request.signal });
        if (!current(request)) return;
        manifest = data;
        if (!data.files.length) {
          failed(t('No eligible outputs in this version. Choose another turn or download files individually.'));
          return;
        }
        for (const file of data.files) {
          const line = el('label', 'bundle-file');
          const check = el('input');
          check.type = 'checkbox';
          check.addEventListener('change', summary);
          const path = el('bdi', '', file.path);
          path.dir = 'ltr';
          line.append(check, path, el('span', '', t('file size {bytes} bytes', { bytes: file.size.toLocaleString() })));
          list.append(line);
          rows.push({ file, check });
        }
        controls.hidden = list.hidden = false;
        summary();
      } catch (error) {
        if (current(request)) failed(t('Could not open this saved version. Reload the list or choose another turn.'));
      }
    }

    async function save() {
      if (download.disabled) return;
      const request = operation = new AbortController();
      const number = version.selectedOptions[0].dataset.version;
      const body = { revision: manifest.revision, paths: selected().map(file => file.path) };
      version.disabled = all.disabled = download.disabled = true;
      for (const row of rows) row.check.disabled = true;
      message.textContent = t('Preparing ZIP…');
      try {
        const response = await api(url(), { method: 'POST', body, signal: request.signal, rawResponse: true });
        const blob = await response.blob();
        if (!current(request)) return;
        if (blob.type !== 'application/zip' || !blob.size) throw new Error();
        downloadBlob(blob, 'coder-files-v' + number + '.zip');
        dialog.close();
      } catch (error) {
        if (current(request)) failed(t('ZIP unavailable. Reload the list and review the saved files again.'));
      } finally {
        version.disabled = all.disabled = false;
      }
    }

    dialog.addEventListener('close', () => {
      operation?.abort();
      dialog.remove();
      if (trigger.isConnected && document.activeElement === document.body) trigger.focus();
    });
    // A mouse or programmatic activation may not focus a button. Give
    // showModal an explicit return target before the browser takes focus.
    trigger.focus({ preventScroll: true });
    host.append(dialog);
    dialog.showModal();
    version.focus();
    load();
  }
}
