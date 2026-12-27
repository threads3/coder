'use strict';

// Installation-qualified IDs keep identically named local and cloud tasks
// separate. Never infer a project link from a repository or a branch name.
function gitProjectParent(row, local) {
  const o = row?.project_origin;
  if (!/^[0-9a-f]{64}$/.test(local) || o?.service_id !== local ||
      !/^[0-9a-f]{32}$/.test(o.key) || !/^[0-9a-f]{64}$/.test(o.sha256) ||
      !/^[0-9a-f]{64}~task-[a-z0-9]+$/.test(row.task_id) || row.task_id.startsWith(local + '~')) return null;
  if (!o.task_id && !o.turn) return '';
  return /^task-[a-z0-9]+$/.test(o.task_id) && typeof o.turn === 'string' && o.turn ? o.task_id : null;
}

// Preserve literal patch text for copying. Line numbers are presentational
// and only appear on actual hunk rows. A source line beginning with +++ or
// --- must never be treated as optional file metadata inside a hunk.
function gitReviewLines() {
  let left, right;
  return (row,line) => {
    const match = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/.exec(line);
    if (match) {
      left = Number(match[1]);
      right = Number(match[2]);
    } else if (left === undefined) {
      if (/^(index |--- |\+\+\+ )/.test(line)) row.classList.add('git-meta-line');
    } else if (/^[ +-]/.test(line)) {
      const before = line[0] === '+' ? '' : String(left++);
      const after = line[0] === '-' ? '' : String(right++);
      row.dataset.lines = before.padStart(4) + ' ' + after.padStart(4);
    }
  };
}

// Text from either agent is always rendered as text, never as markup,
// links or a new operator message. The same card previews what travels
// and identifies the context of a historical turn after reconnecting.
function gitNoteSections(data) {
  return [
    ['goal', t('Original goal'), data.goal ? [data.goal] : []],
    ['brief', t('Saved requirements'), data.brief ? [data.brief] : []],
    ['local_requirements', t('Current local requirements'), data.local_requirements ? [data.local_requirements] : []],
    ['requests', t('Recent instructions'), data.requests || []],
    ['plan', t('Last saved plan'), data.plan || []],
    ['checks', t('Checks on the source version'), data.checks || []],
    ['files', t('Changed files · {count}',{count:data.changed || 0}), data.files || []],
    ['progress', t('Reported progress'), data.progress || []],
  ].filter(([, , values]) => values.length);
}

// Preserve all visible text, including addresses and code. Only decorate
// inline emphasis and code in replies. No HTML, images or live links.
function gitReplyText(text) {
  const body = el('span','git-reply');
  let pos = 0;
  for (const match of text.matchAll(/\*\*([^*\n]{1,160})\*\*|`([^`\n]{1,320})`/g)) {
    body.append(text.slice(pos,match.index),el(match[1] ? 'strong':'code','',match[1] || match[2]));
    pos = match.index + match[0].length;
  }
  body.append(text.slice(pos));
  return body;
}

function gitContextCard(note, options = {}) {
  const data = note.context;
  const sections = gitNoteSections(data);
  const details = el('details','git-note');
  const head = el('summary');
  const title = options.title || (note.from === 'cloud' ? t('Context from the cloud') : t('Context from this computer'));
  const caption = el('span','git-note-caption');
  const count = el('span','git-note-count');
  const body = el('div','git-note-body');
  const pick = options.omit;
  const all = pick && sections.length > 1 ? el('button','ghost git-note-toggle') : null;
  const titleText = el('strong','',title);
  const label = el('span','git-note-label');
  label.append(titleText,caption);
  head.append(workIcon(note.from === 'cloud' ? 'cloudBack':'list'),label,count,workIcon('next'));
  details.append(head,body);
  function paint() {
    const chosen = sections.filter(([key]) => !pick?.has(key));
    const summary = chosen.find(([key]) => key === (note.from === 'cloud' ? 'progress':'goal')) || chosen[0];
    const latest = summary?.[2].at(-1);
    caption.textContent = typeof latest === 'string' ? latest.replace(/\*\*|`/g,'').trim() : latest ? summary[1] : t('No history included');
    if (all) all.textContent = chosen.length === sections.length ? t('Deselect all') : t('Select all');
    count.textContent = pick ? t('{n} of {total} included',{n:chosen.length,total:sections.length}) : '';
  }
  if (pick && sections.length) {
    const controls = el('div','git-note-controls');
    controls.append(el('span','git-note-tip',t('Uncheck sections to leave them out. Review private details before sending.')));
    if (all) {
      all.type = 'button';
      all.onclick = () => {
        const checked = sections.some(([key]) => pick.has(key));
        for (const input of body.querySelectorAll('input[type=checkbox]')) {
          input.checked = checked;
          input.onchange();
        }
      };
      controls.append(all);
    }
    body.append(controls);
  }
  const statuses = {passed:t('Passed at source'),failed:t('Failed'),stale:t('Needs recheck'),pending:t('Pending'),blocked:t('Blocked')};
  const planLabels = {pending:t('To do'),in_progress:t('In progress'),completed:t('Completed')};
  const planIcons = {pending:'pending',in_progress:'activity',completed:'passed'};
  for (const [key, name, values] of sections) {
    const row = el('div','git-note-section');
    const heading = el(pick ? 'label':'strong','git-note-name',name);
    if (pick) {
      const check = el('input');
      check.type = 'checkbox';
      check.checked = !pick.has(key);
      check.value = key;
      const toggle = () => {
        if (check.checked) pick.delete(key); else pick.add(key);
        row.classList.toggle('excluded', !check.checked);
        paint();
      };
      check.onchange = toggle;
      row.classList.toggle('excluded',!check.checked);
      heading.prepend(check);
    }
    row.append(heading);
    if (key === 'checks') {
      row.append(el('div','git-note-tip',t('Source results are for reference. The receiving agent must check the current version.')));
    }
    if (key === 'progress') {
      row.classList.add('git-reports');
      row.append(el('div','git-note-tip',t('Previous replies are reports from the agent. Recheck the actual files and tests.')));
    }
    for (const [index, value] of values.entries()) {
      const line = el('div','git-note-line');
      if (key === 'checks' || key === 'plan') {
        const labels = key === 'checks' ? statuses : planLabels;
        const status = Object.hasOwn(labels,value.status) ? value.status : 'pending';
        const icon = key === 'checks' ? status : planIcons[status];
        const badge = el('span','git-note-check ' + icon,labels[status]);
        badge.prepend(workIcon(icon));
        line.append(badge,el('span','',value.goal));
      } else if (key === 'files') {
        const marks = {added:'+',deleted:'−',modified:'M'};
        const mark = el('span','git-note-change',marks[value.status] || '·');
        mark.title = t(value.status);
        line.append(mark,el('code','',value.path));
      } else if (key === 'progress') {
        const reply = gitReplyText(value);
        const source = data.progress_from?.[index];
        const label = source === 'cloud' ? t('Cloud agent') : source === 'local' ? t('Local agent') : '';
        const order = values.length < 2 ? '' : index ? t('Latest reply') : t('Earlier reply');
        if (label || order) reply.prepend(el('span','git-reply-from',[label,order].filter(Boolean).join(' · ')));
        line.append(reply);
      } else line.textContent = value;
      row.append(line);
    }
    body.append(row);
  }
  if (note.kept) body.append(el('div','git-note-tip',t('Kept {count} local files.',{count:note.kept})));
  if (note.combined) body.append(el('div','git-note-tip',t('Combined edits in {count} files.',{count:note.combined})));
  if (data.masked) body.append(el('div','git-note-tip',t('Some sensitive text or local paths were masked.')));
  if (data.shortened) body.append(el('div','git-note-tip',t('Long history or file lists have been shortened.')));
  paint();
  return details;
}


function createGitProject() {
  const dialog = $('gitDialog');
  const action = $('gitAction');
  const host = $('gitHost');
  const input = $('gitPath');
  const prompt = $('gitPrompt');
  const retry = $('gitRetry');
  const summary = $('gitSummary');
  const review = $('gitReview');
  const context = $('gitContext');
  const promptLabel = $('gitInstructions').querySelector('label');
  const download = $('gitDownload');
  const status = $('gitStatus');
  const path = '/coder/v1/git-handoffs/';
  let active;
  const current = item => dialog.open && active === item && (state.selected || '') === item.id &&
    item.connection === state.connection;
  const post = (route, body, signal) => api(path + route, {method:'POST', body, signal});

  // A checkpoint can be visible before the worker releases its lock or
  // marks the run done. Retry only read-only previews, never a send or merge.
  async function preview(route, body, signal) {
    const waits = [200, 450, 900, 1500, 2400];
    for (let i = 0; ; i++) {
      try { return await post(route,body,signal); }
      catch (err) {
        if (signal.aborted || err.code !== 'git_busy' || i >= waits.length) throw err;
        notice(t('Waiting for the saved version…'));
        await new Promise(resolve => setTimeout(resolve,waits[i]));
        signal.throwIfAborted();
      }
    }
  }

  function links(detail) {
    if (!detail || forwardedConsole) return [];
    const local = agentHosts.serviceID();
    const parent = gitProjectParent(detail, local);
    const results = [];
    for (const row of state.tasks) {
      const original = parent && parent === row.task_id;
      if (!original && gitProjectParent(row,local) !== detail.task_id) continue;
      results.push({id:row.task_id, title:taskLabel(row), project:true, host: original
        ? t('Local task') : t('Cloud task · {host}',{host:agentHosts.location(row.task_id)})});
    }
    return results;
  }

  function addAction(container, detail, turn) {
    if (!turn || forwardedConsole || detail?.remote || detail?.empty_workspace || detail?.in_place ||
        turn !== filePreview.versions(detail)[0]?.boundary_entry) return;
    const cloud = !!agentIDs.identity(detail.task_id);
    if (cloud ? gitProjectParent(detail,agentHosts.serviceID()) === null : !!detail.project_origin) return;
    const b = el('button', 'secondary small-button git-project-action', cloud ? t('Bring back for review') : t('Continue in the cloud'));
    b.type = 'button';
    b.setAttribute('aria-haspopup','dialog');
    b.prepend(workIcon(cloud ? 'cloudBack' : 'cloudSend'));
    b.onclick = () => {
      if (state.selected !== detail.task_id || !b.isConnected) return;
      open(state.selectedDetail,turn);
    };
    container.append(b);
  }

  function notice(text = '', error = false) {
    status.textContent = text;
    status.classList.toggle('error', error);
  }

  function errorText(err) {
    switch (err.code) {
      case 'git_repo': return t('Use the root folder of a local Git project with at least one commit.');
      case 'git_limit': return t('Use up to 10,000 files, 64 MiB total and 16 MiB per file.');
      case 'git_path': return t('Check for links, submodules, ignored destinations, restricted files or incompatible names. No files were applied.');
      case 'git_busy': return t('Wait for a saved reply and resolve pending approvals or background work first.');
      case 'git_origin': return t('Open this task on the computer that sent the project.');
      case 'git_changed': return t('The checkout or saved version changed, or this review expired. Check again.');
      case 'git_verify': return t('The merge result is uncertain. Check git status and git diff in your project before continuing.');
      case 'git_conflict': return t('The patch could not be applied cleanly. Review the local changes and check again.');
      case 'git_input': case 'git_seed_failed': case 'intake_failed': return t('Check the instructions and host storage. The local project is unchanged.');
      case 'agent_intake_paused': return t('The host has paused new paired tasks. Existing sessions are available.');
      case 'model_configuration': case 'handoff_model_changed': return t('Check the default model on the cloud host and review again.');
      default: return agentHosts.message(err);
    }
  }

  function update() {
    const item = active;
    if (!item) return;
    const busy = !!item.busy;
    action.disabled = busy || !item.plan || (item.back && !item.resume
      ? (item.plan.conflicts ? item.decisions?.size !== item.plan.conflicts : !item.plan.changes?.length && !item.plan.kept?.length && !item.plan.context)
      : !prompt.value.trim() || prompt.value.length > prompt.maxLength || (!item.resume && !item.selection));
    context.inert = busy;
    review.inert = busy;
    for (const field of [input,prompt,$('gitScan'),$('gitUsePrompt'),download,retry]) field.disabled = busy;
    host.disabled = busy || host.options.length < 2;
    $('gitFiles').inert = busy;
    $('gitBack').textContent = item.done || busy ? t('Close') : t('Cancel');
  }

  function reset() {
    active?.read?.abort();
    clearTimeout(active?.timer);
    active = null;
    input.value = prompt.value = '';
    host.replaceChildren();
    summary.replaceChildren();
    context.replaceChildren();
    context.hidden = true;
    promptLabel.textContent = t('What should the cloud agent do next?');
    review.replaceChildren();
    review.classList.remove('git-success');
    $('gitHostInfo').textContent = '';
    for (const el of [$('gitExtras'),$('gitContents')]) {
      el.open = false;
      el.querySelector('div').replaceChildren();
    }
    for (const el of [retry,download,summary,review,$('gitFiles')]) el.hidden = true;
    action.disabled = true;
    action.hidden = false;
    notice();
  }

  function open(detail, turn, folder) {
    if (dialog.open || forwardedConsole) return;
    const id = detail?.task_id || '';
    if (fileHandoff.pending(id)) {
      $(id ? 'handoffNotice' : 'gitHomeNotice').querySelector('button')?.focus();
      return;
    }
    const remote = agentIDs.identity(id);
    const peers = agentHosts.peers().sort((a,b) => Number(b.online) - Number(a.online));
    if (!remote && !peers.length) return agentHosts.open(true);
    reset();
    const back = !!remote;
    const item = active = {id, turn, back, remote, connection:state.connection, extra:new Set(), omit:new Set()};
    $('gitHeading').textContent = back ? t('Review changes on this computer') : t('Continue a local project in the cloud');
    $('gitOut').hidden = $('gitInstructions').hidden = back;
    $('gitFolder').hidden = !!id;
    dialog.classList.toggle('git-return',back);
    action.replaceChildren(workIcon(back ? 'gitMerge' : 'cloudSend'),back ? t('Merge into local files') : t('Send and start task'));
    if (back) {
      item.request = {key:detail.project_origin.key,destination_id:remote,task_id:agentIDs.original(remote,id),turn};
      if (agentHosts.get(remote)?.info?.git_context && state.serviceInfo?.git_context) item.request.with_context = true;
    } else {
      host.replaceChildren(...peers.map(p => new Option(p.name + ' · ' + p.id.slice(0,8),p.id)));
      if (peers.some(p => p.id === agentHosts.selected())) host.value = agentHosts.selected();
      input.value = !id && !agentHosts.selected() && !$('quickPlacement').value ? folder ?? $('quickSource').value.trim() : '';
      if (isCloneSource(input.value)) input.value = '';
      prompt.value = !id ? $('quickPrompt').value : '';
      const messages = id ? taskOperatorMessages(detail).filter(m => m.kind !== 'steer' && m.state === 'admitted') : [];
      item.last = [detail?.brief?.text,messages.at(-1)?.operator_prompt].filter(Boolean).join('\n\n');
      $('gitUsePrompt').hidden = true;
      $('gitScope').textContent = t('Only the project files, selected context and your next request are sent. Check for secrets in the code and text.');
      if (!id) {
        item.unchanged = openingReceipt.snapshot($('quickIntakeForm'));
        if (quickAttachments().length || state.missingAttachments?.length) {
          $('gitScope').append(' ',t('Attachments on the home page are not included.'));
        }
      }
    }
    update();
    dialog.showModal();
    $('gitScroll').scrollTop = 0;
    if (back) loadReturn(item);
    else {
      (id || input.value ? prompt : input).focus();
      prompt.scrollTop = 0;
      prepare(item);
    }
  }

  function renderSummary(plan, subtitle) {
    const icon = el('span','git-symbol');
    icon.append(workIcon('branch'));
    const name = el('strong','',plan.root.split(/[\\/]/).pop());
    const branch = el('code','',plan.branch + ' · ' + plan.head.slice(0,8));
    branch.title = plan.head;
    const title = el('div','git-line');
    title.append(name,branch);
    const info = el('div');
    info.append(title,el('div','git-caption',subtitle));
    summary.replaceChildren(icon,info);
    summary.title = plan.root;
    summary.hidden = false;
  }

  // A large project should not mount thousands of DOM rows on every scan.
  function paged(box, names, build) {
    const list = el('div','git-file-list');
    let count = 0;
    function paint(filter = '') {
      const shown = filter ? names.filter(n => n.toLowerCase().includes(filter.toLowerCase())) : names;
      count += 80;
      list.replaceChildren(...shown.slice(0,count).map(build));
      if (count < shown.length) {
        const more = el('button','ghost',t('Show more files'));
        more.type = 'button';
        more.onclick = () => paint(filter);
        list.append(more);
      }
      if (!shown.length) list.append(el('small','',t('No matching files')));
    }
    box.replaceChildren();
    if (names.length > 10) {
      const search = el('input');
      search.type = 'search';
      search.placeholder = t('Filter files');
      search.setAttribute('aria-label',search.placeholder);
      search.oninput = () => {count = 0; paint(search.value);};
      box.append(search);
    }
    box.append(list);
    paint();
  }

  function renderManifest(item, plan) {
    const changes = new Map((plan.changes || []).map(e => [e.path,e]));
    const choices = plan.untracked || [];
    const size = plan.size > 1048576 ? (plan.size / 1048576).toFixed(1) + ' MiB' : Math.ceil(plan.size / 1024) + ' KiB';
    renderSummary(plan,t('{count} files · {size} · {changes} changes',{count:plan.count,size,changes:changes.size}));
    const extra = $('gitExtras');
    extra.hidden = !choices.length;
    extra.querySelector('summary').textContent = t('Untracked files · {selected} of {count} selected',{selected:item.extra.size,count:choices.length});
    // Preserve scroll, keyboard focus and quick successive checkbox edits.
    if (JSON.stringify(choices) !== item.choices) {
      item.choices = JSON.stringify(choices);
      extra.open = choices.length > 0 && choices.length <= 4;
      paged(extra.querySelector('div'),choices,name => {
        const row = el('label','git-choice');
        const check = el('input');
        check.type = 'checkbox';
        check.checked = item.extra.has(name);
        check.onchange = () => {
          if (check.checked) item.extra.add(name); else item.extra.delete(name);
          invalidate(item);
          item.timer = setTimeout(() => prepare(item),180);
        };
        row.append(check,el('span','',name));
        return row;
      });
    }
    const all = $('gitContents');
    all.querySelector('summary').textContent = t('Review included files and deletions');
    paged(all.querySelector('div'),[...changes.keys(),...plan.files.filter(n => !changes.has(n))],name => {
      const row = el('div','git-line');
      const change = changes.get(name);
      row.append(el('span','',name));
      if (change) row.append(el('span','diff-file-status '+change.status,t(change.status)));
      return row;
    });
    const note = el('p','git-caption',t('File names can reveal private information. Only select files this host should receive.'));
    if (plan.omitted) note.textContent = t('{count} protected or unsupported files excluded.',{count:plan.omitted}) + ' ' + note.textContent;
    all.querySelector('div').prepend(note);
    all.querySelector('div').append(el('code','git-hash','SHA-256 '+plan.sha256));
    $('gitFiles').hidden = false;
  }

  function invalidate(item) {
    context.hidden = true;
    item.read?.abort();
    item.plan = null;
    clearTimeout(item.timer);
    retry.hidden = true;
    notice();
    update();
  }

  async function prepare(item) {
    if (!item || item.busy || !current(item)) return;
    invalidate(item);
    const peer = agentHosts.get(host.value);
    const info = peer?.info;
    $('gitHostInfo').textContent = '';
    if (!peer?.online || !info.has_workers || info.paired_intake_paused || info.model_setup_required || !info.default_model) {
      retry.hidden = false;
      return notice(agentHosts.status(peer),true);
    }
    if (!info.git_handoff || !state.serviceInfo?.git_handoff) {
      retry.hidden = false;
      return notice(t('Update Coder on both machines to transfer Git projects.'),true);
    }
    $('gitHostInfo').textContent = t('{model} · Ask each time · New workspace',{model:info.default_model});
    if (!item.id && !input.value.trim()) return;
    const source = item.id ? {task_id:item.id,turn:item.turn} : {repo:input.value.trim(),untracked:[...item.extra]};
    const selection = {...source,model:info.default_model,destination_id:peer.id};
    if (info.git_context && state.serviceInfo.git_context) selection.with_context = true;
    $('gitUsePrompt').hidden = !!selection.with_context || !item.last;
    if (!selection.with_context) $('gitHostInfo').textContent += ' · ' + t('Files only. Update both services to include task history.');
    const {signal} = item.read = new AbortController();
    notice(t('Checking local files…'));
    try {
      const plan = await preview('prepare',selection,signal);
      if (!current(item) || signal.aborted) return;
      renderManifest(item,plan);
      if (plan.context) {
        context.replaceChildren(gitContextCard({from:'local',context:plan.context},{title:t('Context to send'),omit:item.omit}));
        context.hidden = false;
        if (item.id && !item.suggested && !prompt.value) {
          prompt.value = t('Check existing progress, finish any outstanding work and verify the result. If the task is complete, only report your findings.');
          item.suggested = true;
        }
      }
      item.plan = plan;
      item.selection = selection;
      notice(prompt.value.length > prompt.maxLength ? t('Shorten the instructions before sending.') :
        plan.omitted ? t('{count} protected or unsupported files excluded.',{count:plan.omitted}) : '');
      update();
    } catch (err) {
      if (signal.aborted || !current(item)) return;
      retry.hidden = false;
      summary.hidden = $('gitFiles').hidden = true;
      item.extra.clear();
      delete item.choices;
      notice(errorText(err),true);
    }
  }

  async function send(item) {
    const {selection,plan,id} = item;
    const target = selection.destination_id;
    const peer = agentHosts.get(target);
    if (!peer?.online || peer.info?.default_model !== selection.model || peer.info?.paired_intake_paused ||
        target !== host.value || plan.proof.expires * 1000 <= Date.now()) return prepare(item);
    const record = fileHandoff.trackProject(id,target,plan.proof.key);
    if (!record) return;
    item.busy = true;
    update();
    notice(t('Sending the reviewed project…'));
    const text = prompt.value.trim();
    try {
      const result = await post('send',{...selection,prompt:text,proof:plan.proof,omit:selection.with_context ? [...item.omit] : undefined});
      const created = agentIDs.project(target,'/coder/v1/tasks/intake',result);
      if (created?.task_id && created.operator_message_id) {
        if (!current(item)) return record.found(created);
        record.clear();
        if (!id && item.unchanged() && !agentHosts.selected() && !quickAttachments().length &&
            !state.missingAttachments?.length && $('quickPrompt').value.trim() === text &&
            !$('quickPlacement').value && (!$('quickSource').value || $('quickSource').value.trim() === selection.repo)) clearIntakeDrafts($('quickIntakeForm'));
        dialog.close();
        openCreatedTask(created.task_id);
        return;
      }
    } catch (err) {
      if ([400,403,404,409].includes(err.status)) {
        record.clear();
        if (!current(item)) return;
        item.busy = false;
        invalidate(item);
        retry.hidden = false;
        return notice(errorText(err),true);
      }
    }
    // A lost admission response is not a reason to create a duplicate.
    if (current(item)) dialog.close();
    await record.check();
  }

  function success(item, result) {
    item.done = true;
    item.busy = false;
    action.hidden = retry.hidden = download.hidden = summary.hidden = true;
    const title = el('h3','',result.count ? t('Merged into local files') : result.kept_count ? t('Kept the local version') : t('Cloud progress saved'));
    title.prepend(workIcon('passed'));
    const folder = el('code','git-root',result.root);
    const note = t('{count} files · {branch} · {time}',{count:result.count,branch:result.branch,
      time:new Date(result.merged_at).toLocaleString(document.documentElement.lang)});
    review.classList.add('git-success');
    review.replaceChildren(title,folder,el('p','',note),el('p','',t('The staging area and commits are unchanged. Run your tests here before committing.')));
    if (result.kept_count) review.append(el('p','',t('Kept {count} local files.',{count:result.kept_count})));
    if (result.context) {
      const next = el('button','git-next',result.source_task ? t('Continue in the original chat') : t('Continue on this computer'));
      next.type='button';
      next.prepend(workIcon('reply'));
      next.onclick=()=>startResume(item.request);
      review.append(el('p','',t('Review the local workspace and next instruction before sending.')),next);
      if (!result.source_task) refreshServiceInfo().catch(()=>{});
    }
    review.hidden = false;
    context.hidden = true;
    notice();
    update();
    $('gitScroll').scrollTop = 0;
    (review.querySelector('.git-next') || $('gitBack')).focus();
  }

  function resolveFiles(item, conflicts) {
    const box = el('div','git-resolution');
    const title = el('strong','',t('Choose a version for each conflict'));
    const help = el('p','',t('Compare local (−) and cloud (+) below. Each choice applies to the entire file. Preview the result before merging.'));
    const list = el('div');
    const files = new Map(conflicts.map(f => [f.path,f]));
    item.decisions = new Map();
    paged(list,[...files.keys()],name => {
      const file = files.get(name);
      const row = el('fieldset','git-resolution-row');
      const legend = el('legend','',name);
      row.append(legend);
      const options = [
        ['local',file.status === 'added' ? t('Keep absent') : t('Keep local')],
        ['cloud',file.status === 'deleted' ? t('Delete locally') : t('Use cloud version')]
      ];
      for (const [value,text] of options) {
        const label = el('label');
        const radio = el('input');
        radio.type = 'radio';
        radio.name = 'git-conflict-'+name;
        radio.value = value;
        radio.checked = item.decisions.get(name) === value;
        radio.onchange = () => {
          if (!current(item) || item.busy || !radio.checked) return;
          item.decisions.set(name,value);
          update();
        };
        label.append(radio,text);
        row.append(label);
      }
      return row;
    });
    box.append(title,help,list);
    review.append(box);
  }

  function present(item, plan) {
    if (plan.status === 'merged') return success(item,plan);
    if (plan.context) {
      context.replaceChildren(gitContextCard({from:'cloud',context:plan.context}));
      context.hidden = false;
    }
    const entries = plan.changes || [];
    const kept = plan.kept || [];
    const replaced = entries.filter(f => f.replace);
    const merged = entries.filter(f => f.merged);
    const conflicts = entries.filter(f => f.conflict);
    renderSummary(plan,plan.root);
    const headline = el('strong','',t('{host} · {count} files to review',{host:agentHosts.label(item.remote),count:entries.length}));
    const title = el('div','git-line git-review-title');
    title.append(headline);
    review.classList.remove('git-with-meta');
    if (entries.length) {
      const toggle = el('button','ghost',t('Git headers'));
      toggle.type = 'button';
      toggle.setAttribute('aria-pressed','false');
      toggle.onclick = () => toggle.setAttribute('aria-pressed',String(review.classList.toggle('git-with-meta')));
      title.append(toggle);
    }
    const explanation = el('p','',plan.from_task ? t('Review both the local task and cloud changes. After merging, you can sync the original chat.') :
      t('Only new changes are shown. Merging updates working files without staging, committing or pushing.'));
    review.replaceChildren(title,explanation);
    if (plan.saved_at && entries.length) {
      title.append(el('span','git-caption',t('Saved {time}',{time:new Date(plan.saved_at).toLocaleString(document.documentElement.lang)})));
    }
    function alertFiles(paths, message, warn) {
      if (!paths.length) return;
      const box = el('div',warn ? 'git-warning' : 'git-auto');
      box.append(workIcon(warn ? 'warning':'gitMerge'),el('span','',message),el('code','',paths.join(', ')));
      review.append(box);
    }
    if (conflicts.length && !plan.truncated) resolveFiles(item,conflicts);
    const binaries = entries.filter(f => f.binary);
    if (binaries.length) alertFiles(binaries.map(f => f.path),t('Binary files changed. Check the files separately before merging.'),true);
    if (item.resolved) {
      const change = el('button','ghost git-reselect',t('Change choices'));
      change.type = 'button';
      change.onclick = () => loadReturn(item);
      review.append(change);
      alertFiles(kept,t('These files will stay as they are on this computer.'),false);
      alertFiles(replaced.map(f => f.path),t('The cloud version will replace the entire local file, including any local edits.'),true);
    }
    alertFiles(merged.map(f => f.path),t('Local and cloud edits combined automatically. Review these files before merging.'),false);
    if (!entries.length && !kept.length) {
      review.replaceChildren(el('p','',plan.context ? t('No file changes. Save the cloud progress to continue locally.') : t('No changes to bring back. Your local project already has this version.')));
    } else if (entries.length) {
      if (plan.truncated) review.append(el('p','git-warning',t('Partial preview. Download the full patch for review before applying it manually.')));
      if (!renderPatchArtifact(review,plan.diff,'git')) review.append(el('pre','git-raw',plan.diff));
    }
    action.hidden = !entries.length && !kept.length && !plan.context || !!plan.truncated;
    action.replaceChildren(workIcon(conflicts.length ? 'list' : 'gitMerge'),
      conflicts.length ? t('Preview merge') : entries.length ? t('Merge into local files') : kept.length ? t('Keep local version') : t('Save progress'));
    download.hidden = !entries.length;
    download.textContent = plan.conflicts ? t('Download incoming patch') : t('Download patch');
    review.hidden = false;
    retry.hidden = true;
    notice();
    item.plan = plan;
    $('gitScroll').scrollTop = 0;
    update();
  }

  async function loadReturn(item, choices) {
    if (!current(item) || item.busy) return;
    const body = choices ? {...item.request,choices,proof:item.plan.proof} : item.request;
    item.resolved = choices;
    invalidate(item);
    action.hidden = false;
    download.hidden = summary.hidden = review.hidden = true;
    review.classList.remove('git-success');
    const {signal} = item.read = new AbortController();
    notice(t('Comparing the saved cloud version with local files…'));
    try {
      const plan = await preview('review', body, signal);
      if (signal.aborted || !current(item)) return;
      present(item,plan);
    } catch (err) {
      if (signal.aborted || !current(item)) return;
      retry.hidden = false;
      notice(errorText(err),true);
    }
  }

  async function apply(item, route) {
    if (!item.plan || item.busy) return;
    item.busy = true;
    update();
    notice(route === 'merge' ? t('Checking both versions and merging…') : t('Preparing patch…'));
    try {
      const result = await post(route,{...item.request,choices:item.resolved,proof:item.plan.proof});
      if (!current(item)) return;
      if (result.status === 'merged') return success(item,result);
      if (route !== 'patch' || !result.patch) throw new Error();
      const bytes = Uint8Array.from(atob(result.patch), c => c.charCodeAt(0));
      downloadBlob(new Blob([bytes],{type:'application/octet-stream'}),'coder-'+item.request.task_id+'.patch');
      notice();
    } catch (err) {
      if (!current(item)) return;
      item.plan = null;
      retry.hidden = false;
      download.hidden = true;
      notice(route === 'merge' && (!err.status || err.status >= 500)
        ? t('Merge receipt unavailable. Check again before making any changes.') : errorText(err),true);
    } finally {
      item.busy = false;
      if (current(item)) update();
    }
  }

  const dismissed = new Set();
  function reminder() {
    const home = !state.selected;
    const row = home ? state.serviceInfo : state.selectedDetail?.task_id === state.selected ? state.selectedDetail : null;
    const ref = row?.project_return;
    const panel = $(home ? 'gitHomeReturn' : 'gitTaskReturn');
    $(home ? 'gitTaskReturn' : 'gitHomeReturn').hidden = true;
    const key = ref && [ref.key,ref.turn].join('/');
    if (!state.token || !key || forwardedConsole || agentIDs.identity(state.selected) || dismissed.has(key)) {
      panel.hidden = true;
      return;
    }
    if (panel.dataset.key !== key) {
      const {key:receipt,task_id,turn,destination_id} = ref;
      const next = el('button','ghost',home ? t('Continue locally') : t('Sync and continue'));
      next.type = 'button';
      next.onclick = () => startResume({key:receipt,task_id,turn,destination_id});
      const close = el('button','ghost');
      close.type = 'button';
      close.append(workIcon('close'));
      close.setAttribute('aria-label',t('Dismiss reminder'));
      close.onclick = () => {
        dismissed.add(key);
        panel.hidden = true;
      };
      const info = el('div');
      info.append(el('strong','',t('Cloud progress is ready')),el('span','',home ? ref.project : t('This conversation still has its earlier files.')));
      panel.replaceChildren(workIcon('cloudBack'),info,next,close);
      panel.dataset.key = key;
    }
    panel.hidden = false;
  }

  function startResume(request) {
    reset();
    const item = active = {
      id:state.selected || '', connection:state.connection, resume:true, request, omit:new Set(),
    };
    dialog.classList.add('git-return');
    $('gitOut').hidden = $('gitUsePrompt').hidden = true;
    $('gitHeading').textContent = t('Continue on this computer');
    promptLabel.textContent = t('What should the local agent do next?');
    prompt.value = t('Pick up from the cloud progress. Recheck the merged files locally and finish any outstanding work. If nothing remains, report the verification result.');
    $('gitScope').textContent = t('Only the task workspace will be updated. The project folder and earlier saved versions stay unchanged.');
    if (!dialog.open) dialog.showModal();
    prepareResume(item);
  }

  function resumeReceived(item,result) {
    if (!result?.task_id || !result.operator_message_id) return false;
    dismissed.add([item.request.key,item.request.turn].join('/'));
    if (current(item)) {
      dialog.close();
      reminder();
      openCreatedTask(result.task_id);
    }
    return true;
  }

  async function prepareResume(item) {
    if (!current(item) || item.busy) return;
    invalidate(item);
    review.classList.remove('git-success');
    review.hidden = summary.hidden = action.hidden = $('gitInstructions').hidden = true;
    const {signal} = item.read = new AbortController();
    notice(t('Checking the local workspace and saved receipt…'));
    try {
      const plan = await preview('resume-preview',item.request,signal);
      if (signal.aborted || !current(item) || resumeReceived(item,plan)) return;
      if (!plan.note || !plan.proof) throw new Error();
      const same = !!plan.target;
      $('gitHeading').textContent = same ? t('Continue in the original chat') : t('Start a local continuation');
      renderSummary(plan,t('{count} files · {model} · {mode}',{count:plan.count,model:plan.model,mode:approvalModeLabel(plan.approval_mode)}));
      context.replaceChildren(gitContextCard(plan.note,{title:t('Context for the local agent'),omit:item.omit}));
      if (same) context.append(el('div','git-note-tip',t('Selections only affect this handoff. Earlier chat messages remain available.')));
      const changes = plan.changes || [];
      review.replaceChildren(el('p','',same ? t('Your original chat and saved versions will remain. Sending syncs the current project into its separate workspace.') :
        t('Sending creates a local chat with the merged project. The earlier conversation stays separate.')));
      if (changes.length) {
        const edits = el('details','git-resume-files');
        edits.append(el('summary','',t('Review {count} workspace changes',{count:changes.length})));
        if (plan.diff) {
          if (!renderPatchArtifact(edits,plan.diff,'git')) edits.append(el('pre','git-raw',plan.diff));
        } else {
          const list = el('div');
          paged(list,changes,row => {
            const change = el('div','git-line');
            change.append(el('code','',row.path),el('span','diff-file-status '+row.status,t(row.status)));
            return change;
          });
          edits.append(list);
        }
        review.append(edits);
      }
      item.plan = plan;
      context.hidden = review.hidden = action.hidden = $('gitInstructions').hidden = false;
      action.replaceChildren(workIcon('send'),same ? t('Send in original chat') : t('Start locally'));
      notice();
      update();
      $('gitScroll').scrollTop = 0;
      prompt.focus({preventScroll:true});
      prompt.select();
    } catch (err) {
      if (signal.aborted || !current(item)) return;
      if (err.code === 'git_source_changed') {
        const separate = el('button','secondary',t('Review as a new local task'));
        separate.type = 'button';
        separate.onclick = () => {
          item.request = {...item.request, separate:true};
          prepareResume(item);
        };
        review.replaceChildren(el('p','',t('The original task has changed or is busy. It has not been overwritten. You can retry or continue in a new local chat.')),separate);
        review.hidden = false;
        notice();
      } else notice(err.code ? errorText(err) : t('Local continuation not confirmed. Check the receipt again.'),true);
      retry.hidden = false;
      update();
    }
  }

  async function submitResume(item) {
    if (item.busy || !item.plan || !current(item)) return;
    item.busy = true;
    const request = {...item.request, proof:item.plan.proof, prompt:prompt.value.trim(), omit:[...item.omit]};
    notice(t('Updating the task workspace and sending…'));
    update();
    try {
      const result = await post('resume',request);
      if (resumeReceived(item,result)) return;
      throw new Error();
    } catch (err) {
      if (!current(item)) return;
      item.busy = false;
      item.plan = null;
      action.hidden = true;
      retry.hidden = false;
      notice(!err.code || err.code === 'git_verify' ? t('Local continuation not confirmed. Check the receipt again.') : errorText(err),true);
      update();
    }
  }

  for (const button of [$('gitStart'),$('gitStartAgent')]) {
    if (button.id === 'gitStartAgent') button.prepend(workIcon('cloudSend'));
    else button.hidden = forwardedConsole;
    button.onclick = () => {
      const path = $('projectEntry').value.trim();
      const folder = button.id === 'gitStart' ? (projectPath(path) ? path : '') : undefined;
      closeQuickPanels();
      open(null, null, folder);
    };
  }
  input.oninput = () => {
    invalidate(active);
    active.extra.clear();
    delete active.choices;
    summary.hidden = $('gitFiles').hidden = true;
  };
  input.onkeydown = e => {
    if (e.key === 'Enter' && !e.isComposing) { e.preventDefault(); prepare(active); }
  };
  input.onchange = () => {
    const item = active;
    if (!item || !input.value.trim() || item.plan || item.read && !item.read.signal.aborted) return;
    item.timer = setTimeout(() => prepare(item),150);
  };
  $('gitScan').onclick = () => prepare(active);
  host.onchange = () => prepare(active);
  prompt.oninput = () => {
    if (active?.plan) notice(prompt.value.length > prompt.maxLength ? t('Shorten the instructions before sending.') : '');
    update();
  };
  $('gitUsePrompt').onclick = () => {
    const text = [prompt.value.trim(),active.last].filter(Boolean).join('\n\n');
    if (text.length > prompt.maxLength) return notice(t('Shorten the instructions before sending.'),true);
    prompt.value = text;
    $('gitUsePrompt').hidden = true;
    prompt.focus();
    update();
  };
  action.onclick = () => {
    if (!active || action.disabled || action.hidden || !current(active)) return;
    if (active.resume) submitResume(active);
    else if (!active.back) send(active);
    else if (active.plan.conflicts) loadReturn(active,Object.fromEntries(active.decisions));
    else apply(active,'merge');
  };
  download.onclick = () => apply(active,'patch');
  retry.onclick = async () => {
    const item = active;
    if (!item || item.busy) return;
    retry.disabled = true;
    if (item.resume) return prepareResume(item);
    try {
      await Promise.all([agentHosts.refresh(true),refreshServiceInfo()]);
      if (!current(item)) return;
      if (item.back) loadReturn(item);
      else prepare(item);
    } catch (err) {
      if (current(item)) notice(errorText(err),true);
    } finally {retry.disabled = false;}
  };
  $('gitClose').append(workIcon('close'));
  $('gitClose').onclick = $('gitBack').onclick = () => dialog.close();
  dialog.addEventListener('close',() => {if (!dialog.open) reset();});
  return {links, addAction, reminder, switchTask(){if(dialog.open) dialog.close(); reminder();}};
}
