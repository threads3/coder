'use strict';

// A project and a worker placement form one selection. In particular a path
// on a worker is not a path on the local agent after a reload or host change.
function projectPath(value) {
  return /^(?:\/|[a-z]:[\\/]|\\\\[^\\])/i.test(value) && !/[\x00-\x1f\x7f]/.test(value);
}

function projectURL(value) {
  // A pasted GitHub SSH URL commonly uses the short scp spelling. Show the
  // actual SSH URI for review before committing it to the form or tab draft.
  if (value.length > 4096 || new TextEncoder().encode(value).length > 4096) return '';
  const shorthand = /^git@([\w.-]+):([\w.-]+\/[\w./-]+)$/.exec(value);
  if (shorthand) return 'ssh://git@' + shorthand[1] + '/' + shorthand[2];
  if (!/^(https|ssh|file):\/\//.test(value) || /[\\\s?#\x00-\x1f\x7f]/.test(value)) return '';
  try {
    const url = new URL(value);
    if (url.password || url.pathname.length < 2 || /%(?![A-Fa-f0-9]{2})/.test(value)) return '';
    if (url.protocol === 'file:') return value.startsWith('file:///') ? value : '';
    if (!url.host || !/^\w+:\/\/[^/]+\//.test(value)) return '';
    const authority = value.split('/')[2];
    if (url.protocol === 'https:' && authority.includes('@')) return '';
    if (url.protocol === 'ssh:' && /:.*@/.test(authority)) return '';
    return value;
  } catch (_) { return ''; }
}

function validProjectHead(head) {
  return /^(?:[0-9a-f]{40}|[0-9a-f]{64})$/.test(head?.commit) &&
    (head.branch == null || typeof head.branch === 'string');
}

async function inspectLocalProject(repo, signal) {
  const head = await api('/coder/v1/projects/inspect', {method:'POST',body:{repo},signal});
  if (!validProjectHead(head)) throw new Error(t('Check the project folder.'));
  return head;
}

function recentProjects(tasks, host, query) {
  // Task IDs are random. Match before limiting so search also finds
  // older projects. Keep the latest record per folder, including when
  // multiple sessions use that same folder.
  const results = new Map();
  const term = query.toLowerCase();
  for (let i = tasks.length - 1; i >= 0; i--) {
    const task = tasks[i];
    if (agentIDs.identity(task.task_id) !== host || task.remote || task.remote_placement ||
        task.empty_workspace || task.project_origin || task.file_origin || task.archived_at) continue;
    const path = task.repository;
    if (typeof path !== 'string' || !projectPath(path) || !path.toLowerCase().includes(term)) continue;
    const updated = task.record_updated_ms || 0;
    if (!results.has(path) || updated > results.get(path)) results.set(path, updated);
  }
  return [...results].sort((a, b) => b[1] - a[1]).slice(0,3).map(([path]) => path);
}

// Share the same local-only browser between the home composer, the advanced
// editor and the handoff review. Only the explicit selection escapes the dialog.
function createFolderBrowser() {
  const dialog = $('folderDialog'), filter = $('folderFilter'), list = $('folderList');
  const status = $('folderStatus'), use = $('folderUse'), trail = $('folderTrail');
  const summary = $('folderSummary');
  let session, request, page;
  function button(label, action) {
    const b = el('button', 'ghost', label);
    b.type = 'button';
    b.onclick = action;
    return b;
  }
  function render() {
    list.replaceChildren();
    if (!page) return;
    const match = filter.value.toLowerCase();
    for (const name of page.folders) {
      if (!name.toLowerCase().includes(match)) continue;
      const b = button('', () => load([...page.parts, name]));
      b.title = name;
      b.append(workIcon('folder'), el('span', '', name), workIcon('next'));
      list.append(b);
    }
    if (!list.childElementCount && !list.hidden) list.append(el('span', 'folder-empty', match ? t('No matching folders') : t('No subfolders')));
    list.scrollTop = 0;
  }
  async function load(parts) {
    request?.abort();
    const read = request = new AbortController();
    page = null;
    use.disabled = filter.disabled = true;
    summary.hidden = true;
    summary.replaceChildren();
    dialog.classList.remove('folder-leaf');
    filter.hidden = list.hidden = false;
    list.replaceChildren();
    status.textContent = t('Loading folders…');
    filter.value = '';
    trail.replaceChildren();
    const path = [t('Home folder'), ...parts];
    path.forEach((name, i) => {
      if (i) trail.append(workIcon('next'));
      const b = button(name, () => load(parts.slice(0,i)));
      b.title = name;
      if (i === parts.length) b.setAttribute('aria-current', 'location');
      trail.append(b);
    });
    trail.scrollLeft = trail.scrollWidth;
    try {
      const data = await api('/coder/v1/projects/folders', {method:'POST', body:{parts}, signal:read.signal});
      if (read.signal.aborted) return;
      page = {...data, parts};
      filter.disabled = false;
      trail.title = page.path;
      if (parts.length && page.git && !page.folders.length) {
        dialog.classList.add('folder-leaf');
        filter.hidden = list.hidden = true;
      }
      render();
      if (!filter.hidden && !matchMedia('(pointer: coarse)').matches) filter.focus({preventScroll:true});
      if (!parts.length || !page.git) {
        status.textContent = page.truncated ? t('Some folders are hidden. You can paste a full path instead.')
          : t('Open a folder containing a Git project.');
        return;
      }
      status.textContent = t('Checking project…');
      // A .git entry alone does not guarantee a readable commit. Show the
      // actual revision of the directory the operator opened, never its siblings.
      const head = await inspectLocalProject(page.path, read.signal);
      if (read.signal.aborted) return;
      page.head = head;
      const name = el('strong','',parts.at(-1));
      name.title = page.path;
      const revision = el('div');
      revision.append(workIcon('branch'), el('span','',head.branch || 'HEAD'), el('code','',head.commit.slice(0,8)));
      revision.title = head.commit;
      const info = el('div');
      info.append(name, revision);
      summary.append(workIcon('folder'), info);
      summary.hidden = false;
      use.disabled = false;
      status.textContent = session.handoff ? t('Review uncommitted changes before sending.') :
        t('Starts from the latest commit. Uncommitted changes stay in your checkout.');
    } catch (_) {
      if (!read.signal.aborted) status.textContent = page?.git
        ? t('Cannot open this Git project. Check the folder and make sure it has a commit.')
        : t('Cannot open this folder. Go back or paste a full path.');
    }
  }
  // Mobile keyboards reduce the visible viewport without necessarily
  // changing the layout viewport used by a centered modal dialog.
  function resize() {
    const view = window.visualViewport;
    const height = view?.height || innerHeight;
    const top = view?.offsetTop || 0;
    dialog.style.setProperty('--folder-height', height + 'px');
    dialog.style.setProperty('--folder-top', top + 'px');
    dialog.style.setProperty('--folder-bottom', (innerHeight - height - top) + 'px');
    dialog.classList.toggle('folder-short', height < 470);
  }
  function close(accepted = false) {
    const current = session;
    if (!current) return;
    session = null;
    const selection = accepted && page?.head && !use.disabled ? page : null;
    window.removeEventListener('resize', resize);
    window.visualViewport?.removeEventListener('resize', resize);
    window.visualViewport?.removeEventListener('scroll', resize);
    request?.abort();
    page = null;
    filter.value = trail.title = status.textContent = '';
    trail.replaceChildren();
    summary.replaceChildren();
    list.replaceChildren();
    dialog.close();
    if (current.connection === state.connection && !intakeSubmitting()) current.done(selection?.path || '', selection?.head);
  }
  function open(done, handoff = false) {
    if (dialog.open || !loopbackHost() || forwardedConsole || !state.token || intakeSubmitting()) return;
    session = {done, handoff, connection:state.connection};
    resize();
    window.addEventListener('resize', resize);
    window.visualViewport?.addEventListener('resize', resize);
    window.visualViewport?.addEventListener('scroll', resize);
    dialog.showModal();
    load([]);
  }
  $('folderClose').append(workIcon('close'));
  $('folderClose').onclick = () => close();
  dialog.oncancel = event => { event.preventDefault(); close(); };
  use.onclick = () => close(true);
  filter.oninput = render;
  dialog.onkeydown = event => {
    if (event.isComposing || event.keyCode === 229) return;
    if (event.key === 'Enter' && event.target === filter) {
      event.preventDefault();
      if (!event.repeat && list.querySelectorAll('button').length === 1) list.querySelector('button').click();
    }
    if (!['ArrowUp', 'ArrowDown'].includes(event.key) || !(list.contains(event.target) || event.target === filter)) return;
    const items = [filter,...list.querySelectorAll('button')];
    event.preventDefault();
    items[items.indexOf(event.target) + (event.key === 'ArrowDown' ? 1 : -1)]?.focus();
  };
  return {open, reset() { if (session) { session.done = () => {}; close(); } }};
}

function createProjectPicker() {
  const fields = $('quickIntakeForm').elements;
  const panel = $('projectFields'), trigger = $('projectToggle');
  const entry = $('projectEntry'), worker = $('projectWorker'), use = $('quickFinishProject');
  const error = $('projectError'), hint = $('projectHint'), matches = $('projectMatches');
  const folders = createFolderBrowser();
  const mayBrowse = loopbackHost() && !forwardedConsole;
  let remote = false, fromURL = false, check, candidate;
  const paired = () => !!agentHosts.selected();
  const visible = () => nativeQuickPanels ? panel.matches(':popover-open') : panel.classList.contains('inline-open');

  // Light-dismiss cancels edits. A click on Start while editing must
  // never send the task against the previous project or no project.
  function editing() {
    return visible() && (!!check || !!candidate || !!error.textContent || entry.value.trim() !== fields.source.value ||
      worker.value.trim() !== fields.placement.value);
  }
  function cancelCheck() {
    check?.abort();
    check = candidate = null;
    panel.removeAttribute('aria-busy');
    use.textContent = t('Use');
    error.replaceChildren();
    for (const field of [entry,worker]) field.removeAttribute('aria-invalid');
  }
  function warn(message, field = entry) {
    error.textContent = message;
    field.setAttribute('aria-invalid','true');
    updateQuickStart();
    field.focus({preventScroll:true});
  }
  function close() {
    closeQuickPanels();
    trigger.focus({preventScroll:true});
  }
  // Keep reviews separate for independent drafts. Pin the checked HEAD
  // only while that same local folder is selected. The service compares
  // it at worktree creation and rejects a different commit.
  const reviews = new WeakMap();
  function revision(form = fields.source.form) {
    const head = reviews.get(form);
    const path = form.elements.source || form.elements.repo;
    return head && !paired() && !form.elements.placement.value && !form.elements.clone_url?.value &&
      head.path === path.value.trim() ? head : undefined;
  }
  function rememberHead(form, head) {
    const path = (form.elements.source || form.elements.repo).value.trim();
    if (validProjectHead(head) && projectPath(path) && !paired() && !form.elements.placement.value) {
      reviews.set(form, {path, branch:head.branch, commit:head.commit});
    } else reviews.delete(form);
    if (form.id === 'intakeForm') {
      const current = revision(form);
      $('advancedRevision').textContent = current ? (current.branch || 'HEAD') + ' · ' + current.commit.slice(0,8) : '';
    }
  }
  function save(source, target = '', head) {
    if (intakeSubmitting()) return;
    fields.source.value = source;
    fields.placement.value = target;
    rememberHead(fields.source.form, head);
    rememberQuickDraft();
    updateQuickContext();
    close();
  }
  function apply() {
    if (check || !visible() || intakeSubmitting()) return;
    const value = entry.value.trim();
    if (candidate?.path === value && !paired() && !remote) return save(value, '', candidate);
    cancelCheck();
    if (!value) return warn(t('Choose a project or paste a full path.'));
    if (remote) {
      const source = projectPath(value) ? value : projectURL(value);
      if (!source) return warn(t('Use a full worker path or a Git URL without credentials, query or fragment.'));
      if (source !== value) {
        entry.value = source;
        hint.textContent = t('Check the expanded SSH address before using it.');
      }
      if (!worker.value.trim()) return warn(t('Choose the worker that will open this project.'), worker);
      if (source !== value) return;
      if (quickAttachments().length) return warn(t('Remove attached files before using a remote worker.'));
      return save(source, worker.value.trim());
    }
    if (!projectPath(value)) {
      if (matches.childElementCount === 1) {
        entry.value = matches.firstChild.title;
        changed();
        return apply();
      }
      return warn(paired() ? t('Use a full folder path on the selected cloud host.') : t('Paste a full path or select a project from the list.'));
    }
    // Paired folders are checked only in the existing, explicit host review.
    // Do not dispatch an unconfirmed path to another machine.
    if (paired()) return save(value);
    return inspect(value);
  }

  async function inspect(value, compare = false) {
    const read = check = new AbortController();
    updateQuickStart();
    panel.setAttribute('aria-busy','true');
    use.textContent = t('Checking…');
    try {
      const result = await inspectLocalProject(value, read.signal);
      if (check !== read || !visible()) return;
      const prior = revision();
      if (prior?.path === value && (compare || prior.commit !== result.commit)) {
        // Show the exact replacement before changing the draft. A version
        // update never automatically resubmits or bypasses an approval.
        cancelCheck();
        candidate = {...result, path:value};
        use.textContent = t('Use latest');
        error.append(el('div','',t('The project changed. Review the latest commit before starting.')));
        const delta = el('div','project-versions');
        delta.append(workIcon('branch'),el('span','',result.branch || 'HEAD'),
          el('code','',prior.commit.slice(0,8)),workIcon('next'),el('code','',result.commit.slice(0,8)));
        error.append(delta);
        updateQuickStart();
        if (document.activeElement === document.body || panel.contains(document.activeElement)) use.focus({preventScroll:true});
        return;
      }
      save(value, '', result);
    } catch (err) {
      if (check !== read || !visible()) return;
      cancelCheck();
      warn(intakeFieldErrorCopy(err.code) || err.message);
    }
  }

  function render() {
    const value = entry.value.trim();
    const local = !remote && !paired();
    const path = projectPath(value);
    updateQuickStart();
    $('projectTitle').textContent = remote ? t('Remote project') : t('Choose project');
    $('projectBack').hidden = !remote;
    $('projectLocation').hidden = remote || !!fields.source.value;
    const label = agentHosts.label(agentHosts.selected());
    if ($('projectLocation').title !== label) {
      $('projectLocation').replaceChildren(workIcon(paired() || forwardedConsole ? 'cloudSend' : 'laptop'), el('span','',label));
      $('projectLocation').title = label;
    }
    entry.placeholder = remote ? t('Git URL or path on worker') : paired() ? t('Full path on this host')
      : t('Search or paste a path or Git URL');
    use.hidden = remote || !value;
    $('projectWorkerApply').hidden = !remote;
    if ($('projectPool').hidden === remote) entry.parentElement.querySelector('svg').replaceWith(workIcon(remote ? 'branch' : 'search'));
    $('projectPool').hidden = !remote;
    $('projectActions').hidden = remote;
    $('projectBrowse').hidden = !local || !mayBrowse;
    $('projectClone').hidden = !local;
    $('quickClearProject').hidden = !fields.source.value && !fields.placement.value;
    hint.textContent = remote ? t('Cloning requires a worker pool. For a paired host, use a folder already on that host.')
      : paired() ? t('This folder stays on the host. You can review the branch before sending.')
      : path && value !== fields.source.value ? t('Starts from the latest commit. Uncommitted changes stay in your checkout.') : '';
    matches.replaceChildren();
    if (!remote) {
      const query = value === fields.source.value ? '' : value;
      for (const repo of recentProjects(state.tasks, agentHosts.selected(), query)) {
        if (repo === value) continue;
        const row = el('button','ghost project-result');
        row.title = repo;
        row.type = 'button';
        const text = el('span');
        const name = repo.split(/[\\/]/).filter(Boolean).pop();
        text.append(el('strong','',name),el('small','',compactPathLabel(repo)));
        row.append(workIcon('folder'),text);
        if (repo === fields.source.value && !fields.placement.value) {
          row.append(workIcon('check'));
          row.setAttribute('aria-current','true');
        }
        row.onclick = () => { entry.value = repo; changed(); apply(); };
        matches.append(row);
      }
    }
    $('projectRecent').hidden = !matches.childElementCount;
    if (!remote && !path && value && !matches.childElementCount) {
      hint.textContent = paired() ? t('Use a full folder path on the selected cloud host.')
        : mayBrowse ? t('No recent match. Paste a full path or browse folders.') : t('Paste a full path or select a project from the list.');
    }
  }

  function changed() {
    cancelCheck();
    if (!remote && !paired() && isCloneSource(entry.value.trim())) {
      remote = fromURL = true;
    } else if (fromURL && !worker.value.trim() && !entry.value.trim()) {
      remote = fromURL = false;
    }
    render();
  }
  function prepare(pool = false, value = fields.source.value) {
    fromURL = false;
    remote = !paired() && (pool || !!fields.placement.value || isCloneSource(value));
    entry.value = pool && !fields.placement.value ? '' : value;
    worker.value = remote ? fields.placement.value : '';
    if (entry.value) {
      const initial = entry.value;
      if (!matchMedia('(pointer: coarse)').matches) entry.select();
      requestAnimationFrame(() => {
        if (visible() && entry.value === initial) entry.scrollLeft = entry.scrollWidth;
      });
    }
    cancelCheck();
    render();
    trigger.setAttribute('aria-expanded','true');
  }
  function dismissed() {
    cancelCheck();
    trigger.setAttribute('aria-expanded','false');
    // Native popovers close during pointer-up. Keep Start disabled through
    // that same click, then recompute from the committed project.
    requestAnimationFrame(updateQuickStart);
    matches.replaceChildren();
    entry.value = worker.value = '';
    $('projectLocation').replaceChildren();
    $('projectLocation').removeAttribute('title');
  }
  function show(pool = false) {
    if (!visible()) openQuickPanel(panel);
    if (pool) prepare(true);
    if (visible()) entry.focus({preventScroll:true});
  }

  function install() {
    entry.parentElement.prepend(workIcon('search'));
    $('projectClose').append(workIcon('close'));
    $('projectBack').append(workIcon('next'));
    for (const [id, icon] of [['projectBrowse','folder'],['projectClone','branch'],['gitStart','cloudSend'],['projectWorkerLink','server']]) {
      $(id).prepend(workIcon(icon));
      $(id).append(workIcon('next'));
    }
    $('projectClose').onclick = close;
    $('quickClearProject').onclick = () => save('');
    $('projectClone').onclick = () => { prepare(true); entry.focus(); };
    $('projectWorkerLink').onclick = () => show(true);
    $('projectBack').onclick = () => {
      remote = fromURL = false;
      entry.value = fields.placement.value ? '' : fields.source.value;
      worker.value = '';
      changed();
      entry.focus();
    };
    entry.oninput = changed;
    worker.oninput = () => { cancelCheck(); updateQuickStart(); };
    use.onclick = $('projectWorkerApply').onclick = apply;
    panel.onkeydown = event => {
      if (event.isComposing || event.keyCode === 229 || event.defaultPrevented) return;
      if (event.key === 'Enter' && [entry, worker].includes(event.target)) {
        event.preventDefault();
        if (!event.repeat) apply();
      }
      if (['ArrowDown','ArrowUp'].includes(event.key) && (event.target === entry || matches.contains(event.target))) {
        const items = [entry,...matches.children];
        if (items.length < 2) return;
        event.preventDefault();
        items[items.indexOf(event.target) + (event.key === 'ArrowDown' ? 1 : -1)]?.focus();
      }
    };
    entry.autofocus = !matchMedia('(pointer: coarse)').matches;
    $('projectBrowse').onclick = () => {
      const draft = entry.value;
      close();
      folders.open((path, head) => {
        if (path) return save(path, '', head);
        show();
        entry.value = draft;
        changed();
      });
    };
    for (const [id,input] of [['gitBrowse',$('gitPath')],['advancedBrowse',$('advancedPath')]]) {
      const b = $(id);
      b.prepend(workIcon('folder'));
      b.hidden = !mayBrowse;
      b.onclick = () => folders.open((path, head) => {
        if (!path) return b.focus();
        input.value = path;
        input.dispatchEvent(new Event('input',{bubbles:true}));
        if (id === 'gitBrowse') $('gitScan').click();
        else {
          rememberHead(input.form, head);
          input.focus();
        }
      }, id === 'gitBrowse');
    }
    const advanced = $('intakeForm').elements;
    for (const control of [advanced.repo, advanced.placement, advanced.clone_url]) {
      control.addEventListener('input', () => { rememberHead(control.form); refresh(); });
    }
    for (const form of [advanced.repo.form, fields.source.form]) {
      form.addEventListener('reset', () => {
        rememberHead(form);
        if (form.id === 'intakeForm') queueMicrotask(refresh);
      });
    }
  }

  function refresh() {
    const advanced = $('intakeForm').elements;
    const placement = advanced.placement.value.trim();
    const clone = advanced.clone_url.value.trim();
    $('advancedBrowse').hidden = !mayBrowse || paired() || !!(placement || clone);
    advanced.repo.placeholder = placement ? t('Full path on the worker') : paired() || forwardedConsole
      ? t('Full path on this host') : t('Full path to the project on this computer');
    // Collapsing advanced settings must never hide a change in execution location.
    const target = placement ? t('Remote target · {name}', {name:placement}) : clone ? t('Choose a remote worker') : '';
    const repository = projectURL(clone).split('/').filter(Boolean).pop();
    $('advancedWorkerSelection').textContent = repository ? target + ' · ' + repository : target;
    $('projectWorkerLink').hidden = paired();
  }
  function fieldError(message, placement, code) {
    show();
    const previous = revision();
    if (code === 'base_changed' && previous) return inspect(previous.path, true);
    warn(message, placement && remote ? worker : entry);
  }
  return {install, prepare, dismissed, editing, revision, rememberHead, show, fieldError, refresh, clear:() => save(''), reset:() => folders.reset()};
}
