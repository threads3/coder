'use strict';

// The browser keeps counts, not copies of notes, outside the review dialog.
// A paired host, shared task or restored draft cannot inherit an opt-in.
function createSessionMemory() {
  const base = '/coder/v1/memories';
  const trigger = $('openSessionMemory');
  trigger.prepend(workIcon('memory'));
  trigger.onclick = () => open(state.selectedDetail);
  const drafts = new Map();
  let counts, taskCounts, current, selection = '', signature = '', target;
  let timer, sequence = 0, catalogSeq = 0;
  const supported = () => state.token && state.serviceInfo?.memory && (!teamMode || accountSpace);
  function eligible(d) {
    return supported() && d?.task_id && d.task_id === state.selected && d.thread_id &&
      d.session_backend === 'shared-sql' && !agentIDs.identity(d.task_id) && !d.remote &&
      !d.project_origin && !d.file_origin && !d.issue_url && !d.branch_source_task_id;
  }
  const path = d => d ? base + '?task_id=' + encodeURIComponent(d.task_id) + '&thread_id=' + encodeURIComponent(d.thread_id) : base;
  function button(label, action, icon, cls = 'ghost', iconOnly = false) {
    const b = el('button', cls);
    b.type = 'button';
    if (icon) b.append(workIcon(icon));
    if (iconOnly) {
      b.title = label;
      b.setAttribute('aria-label', label);
    } else b.append(label);
    b.onclick = action;
    return b;
  }
  function toggle(label, value, action) {
    const b = button('', action, '', 'ghost task-include');
    b.setAttribute('role', 'switch');
    b.setAttribute('aria-checked', String(value));
    b.setAttribute('aria-label', label);
    b.append(el('span'), el('i'));
    return b;
  }
  for (const form of [$('quickIntakeForm'), $('intakeForm')]) {
    const bar = el('div', 'task-preferences memory-draft span-two');
    bar.hidden = true;
    const manage = button('', () => open(), 'memory');
    const name = el('span');
    manage.append(name, workIcon('next'));
    manage.setAttribute('aria-haspopup','dialog');
    const item = {bar, manage, name, skip:false};
    item.include = toggle(t('Use memory for this task'), false, () => {
      item.skip = !item.skip;
      refresh();
    });
    bar.append(manage, item.include);
    const prompt = form.elements.prompt;
    (prompt.closest('label') || prompt).after(bar);
    drafts.set(form, item);
  }

  function refresh() {
    const next = agentHosts.selected();
    const busy = intakeSubmitting() || openingReceipt.active();
    for (const [form, item] of drafts) {
      if (next !== target && target !== undefined) item.skip = !!form.elements.prompt.value.trim();
      const show = supported() && !next && counts && !counts.paused &&
        (counts.saved || counts.automatic) && !form.elements.prompt.parentElement.hidden;
      if (item.bar.hidden === !!show) item.bar.hidden = !show;
      if (!show) continue;
      const name = counts.automatic ? t('Memory and suggestions') : t('Long-term memory');
      if (item.name.textContent !== name) item.name.textContent = name;
      if (item.include.getAttribute('aria-checked') !== String(!item.skip)) {
        item.include.setAttribute('aria-checked', String(!item.skip));
      }
      const status = item.skip ? t('Skipped for this task') : t('Use for this task');
      if (item.include.firstChild.textContent !== status) item.include.firstChild.textContent = status;
      if (item.include.disabled !== busy) item.include.disabled = item.manage.disabled = busy;
    }
    target = next;
  }
  function mode(form) {
    const item = drafts.get(form);
    if (!supported() || agentHosts.selected() || !item || item.skip || item.bar.hidden || counts?.paused) return '';
    return counts.automatic ? 'learn' : 'use';
  }
  function disconnect() {
    close();
    ++catalogSeq;
    counts = undefined;
    target = undefined;
    for (const item of drafts.values()) {
      item.skip = false;
      item.bar.hidden = true;
    }
  }
  async function connect() {
    if (!supported()) return disconnect();
    const id = ++catalogSeq;
    const summary = await api(base + '?summary=1', {target:'',priority:'low'}).catch(() => null);
    if (id !== catalogSeq || !supported()) return;
    counts = summary;
    refresh();
    sync(state.selectedDetail);
    reply($('transcriptList'));
  }
  function close() {
    current?.dispose();
    clearTimeout(timer);
    ++sequence;
    selection = signature = '';
    taskCounts = undefined;
    trigger.hidden = true;
  }
  function reply(box) {
    const actions = [...box.querySelectorAll('.reply-actions')].at(-1);
    if (!actions || !eligible(state.selectedDetail)) return;
    let b = actions.querySelector('.memory-action');
    if (!b) {
      b = button('', () => open(state.selectedDetail), 'memory', 'small-button ghost memory-action');
      b.setAttribute('aria-haspopup','dialog');
      b.append(el('span'));
      actions.append(b);
    }
    const pending = taskCounts?.pending || 0;
    const used = taskCounts?.session?.used?.length || 0;
    const text = pending ? t('{n} to review', {n:pending}) : used ? t('{n} memories used', {n:used}) : t('Memory');
    if (b.lastChild.textContent !== text) b.lastChild.textContent = text;
    b.classList.toggle('has-suggestions', !!pending);
  }
  function bookmark(role, id, input) {
    const detail = state.selectedDetail;
    if (!eligible(detail) || !input) return;
    // Copy only the user's draft, never the attachment index or a profile
    // appended by the composer. No model call and no write until Save.
    const text = input.split(/\n\n(?:Attached files copied into the workspace:|My preferences \(the task above takes priority in case of conflict\)|\u6211\u7684\u504f\u597d\uff08)/,1)[0].trim();
    if (!text || [...text].length>400) return;
    const label = t('Save this request as a memory');
    const b = button(label,() => open(detail,{id,text}),'memory','ghost mem-bookmark',true);
    b.setAttribute('aria-haspopup','dialog');
    role.prepend(b);
  }
  function sync(detail) {
    const next = eligible(detail) ? path(detail) : '';
    if (selection !== next) {
      if (current?.task) current.dispose();
      clearTimeout(timer);
      ++sequence;
      taskCounts = undefined;
      selection = next;
      signature = '';
    }
    trigger.hidden = !next;
    if (!next) return;
    const run = latestTaskRun(detail, state.runs.get(detail.task_id)?.items);
    const key = [detail.latest_run_id, run?.status, detail.operator_messages?.length].join('/');
    if (key === signature) return;
    signature = key;
    clearTimeout(timer);
    const id = ++sequence;
    async function check(step) {
      if (id !== sequence || !eligible(detail)) return;
      const result = await api(next + '&summary=1', {target:'', priority:'low'}).catch(() => null);
      if (id !== sequence || !result || !eligible(detail)) return;
      taskCounts = result;
      reply($('transcriptList'));
      // A completed run can precede its separate, opt-in model request.
      if (result.session?.learn && result.automatic && !result.paused &&
          (result.session.reflection === 'running' || step === 0) && step < 17) {
        timer = setTimeout(() => check(step+1), step === 0 ? 1400 : 4500);
      }
    }
    timer = setTimeout(() => check(0), 180);
  }

  return {connect, disconnect, open, close, sync, bookmark, reply, refresh, mode,
    mirror(from,to) { drafts.get(to).skip = drafts.get(from).skip; refresh(); },
    reset(form,restored = false) { drafts.get(form).skip = restored; refresh(); },
  };

  function open(detail, bookmark) {
    if (current || !supported() || (detail && !eligible(detail))) {
      if (!supported()) setMessage(t('Memory is unavailable in this space.'), false);
      return;
    }
    const task = detail?.task_id;
    const source = document.activeElement;
    const connection = state.connection;
    const view = current = {task, dispose};
    const dialog = el('dialog', 'memory-dialog');
    dialog.setAttribute('aria-labelledby','memoryTitle');
    const header = el('div','mem-head');
    const title = el('h2','',t('Memory and learning'));
    title.id = 'memoryTitle';
    const context = el('span','mem-caption',task ? selectedTitle() : t('Personal space'));
    context.title = context.textContent;
    const heading = el('div','mem-heading');
    heading.append(title,context);
    const reload = button(t('Refresh'), () => leave(() => load()), 'repeat', 'ghost', true);
    const dismiss = button(t('Close'), () => leave(dispose),'close','ghost',true);
    header.append(workIcon('memory'),heading,reload,dismiss);
    const content = el('div','mem-content');
    const status = el('div','mem-status');
    status.setAttribute('role','status');
    const footer = el('div','mem-footer');
    dialog.append(header,content,status,footer);
    document.body.append(dialog);
    dialog.showModal();
    dismiss.focus();
    let book, tab = '', query = '', busy = false, editing = false, dirty = false;
    let poll, lastButton, discardAction;
    const controller = new AbortController();
    const alive = () => current === view && state.connection === connection && dialog.open && (!task || state.selected === task);
    function dispose() {
      if (current !== view) return;
      current = undefined;
      controller.abort();
      clearTimeout(poll);
      dialog.close();
      dialog.remove();
      if (source === trigger) $('taskContextToggle').focus({preventScroll:true});
      else if (source?.isConnected && source.getClientRects().length) source.focus({preventScroll:true});
      else if (!task && !connection.signal.aborted) $('openSettings').focus({preventScroll:true});
    }
    function leave(action) {
      if (!dirty) return action();
      if (discardAction) return;
      discardAction = action;
      const stay = button(t('Keep editing'), () => { discardAction = null; notice(''); lastButton?.focus(); });
      lastButton = document.activeElement;
      notice(t('Discard unsaved changes?'),true);
      status.append(stay,button(t('Discard'), () => { dirty = false; discardAction = null; notice(''); action(); },'','ghost mem-danger'));
      stay.focus();
    }
    dialog.oncancel = e => {
      e.preventDefault();
      if (discardAction) { discardAction = null; notice(''); return; }
      leave(editing ? () => draw() : dispose);
    };
    function notice(text, error = false) {
      status.classList.toggle('is-error',error);
      status.textContent = text;
    }
    function message(e) {
      return ({
        memory_invalid:t('Check the title, advice and scope.'),
        memory_sensitive:t('Remove secrets, private paths and sensitive details.'),
        memory_changed:t('Memory or this conversation changed. Refresh before continuing.'),
        memory_busy:t('This turn has already been reviewed or is being reviewed.'),
        memory_conflict:t('A memory with this title or content already exists. Edit it or choose a different title.'),
        memory_source:t('No eligible request. Finish a turn first. Sensitive or long requests are skipped.'),
        memory_model:t('The model did not return a usable suggestion. You can add a memory manually.'),
        memory_full:t('Memory is full. Review pending suggestions or forget unused entries.'),
      })[e.code] || t('Memory is unavailable. Check the connection and try again.');
    }
    function lock(value) {
      busy = value;
      content.inert = footer.inert = reload.disabled = value;
      dialog.setAttribute('aria-busy',String(value));
    }
    async function load(change, success, nextTab) {
      if (!alive() || busy) return;
      clearTimeout(poll);
      lock(true);
      const previous = document.activeElement;
      const y = content.scrollTop;
      const wasEditing = editing;
      const reflection = change?.action === 'reflect';
      notice(reflection ? t('Reviewing the latest request…') : change ? t('Saving…') : t('Loading…'));
      try {
        const result = await api(path(detail), {target:'',signal:controller.signal,
          ...(change ? {method:'POST',body:{...change,base_revision:book.revision}} : {})});
        if (!alive()) return;
        book = result;
        book.items ||= [];
        book.suggestions ||= [];
        ++catalogSeq;
        counts = {saved:book.items.length,automatic:book.automatic,paused:book.paused};
        if (task) {
          taskCounts = {session:book.session,pending:suggestions().length};
          reply($('transcriptList'));
        }
        refresh();
        if (nextTab) tab = nextTab;
        if (!tab) tab = suggestions().length ? 'pending' : uses().length ? 'used' : 'saved';
        if (reflection) success = book.session?.reflection === 'empty'
          ? t('No new reusable preference found.') : t('Review suggestions before saving.');
        if (bookmark) {
          edit(undefined,undefined,bookmark);
          bookmark = undefined;
          return;
        }
        draw(success);
        if (change && !wasEditing && !nextTab) content.scrollTop = y;
        if (book.session?.reflection === 'running' && Date.now()-book.session.reflected_at<90000) {
          poll = setTimeout(() => { if (!editing && !dirty && !query && alive()) load(); }, 3500);
        }
      } catch (e) {
        if (alive()) notice(message(e),true);
      } finally {
        if (alive()) {
          lock(false);
          if (editing && !wasEditing && content.querySelector('.mem-editor')) {
            const title = content.querySelector('input[name=title]');
            title.focus({preventScroll:true});
            title.select();
          } else if (previous?.isConnected) previous.focus({preventScroll:true});
          else if (previous?.dataset?.mem) [...dialog.querySelectorAll('[data-mem]')].find(x => x.dataset.mem === previous.dataset.mem)?.focus({preventScroll:true});
        }
      }
    }
    function suggestions() {
      return book.suggestions.filter(s => !task || s.source.task === task);
    }
    function uses() { return book.session?.used || []; }
    const itemOf = id => book.items.find(m => m.id === id);
    const day = at => new Date(at).toLocaleDateString(document.documentElement.lang,{year:'numeric',month:'short',day:'numeric'});
    function projectName(p) {
      if (!p?.key) return t('Personal');
      const other = m => m.project.key && m.project.key !== p.key && m.project.name === p.name;
      const duplicate = book.items.some(other) || book.suggestions.some(other) || (book.session && other(book.session));
      return (p.name || 'Git') + (duplicate ? ' · '+p.key.slice(0,6) : '');
    }
    const tag = (label, tone = '') => el('span','mem-tag '+tone,label);
    const expired = m => !!m.expires && m.expires <= Date.now();
    function row(name, help, control) {
      const r = el('div','mem-setting');
      const words = el('div');
      words.append(el('strong','',name));
      if (help) words.append(el('p','',help));
      control.dataset.mem = name;
      r.append(words,control);
      return r;
    }
    function settings(on, automatic) {
      return load({action:'settings', enabled:on, automatic}, t('Memory settings saved.'));
    }
    function session(enabled, automatic) {
      return load({action:'session',enabled,automatic},t('Updated for the next message.'));
    }
    function draw(text = '') {
      editing = dirty = false;
      discardAction = null;
      content.replaceChildren();
      footer.replaceChildren();
      notice(text);
      content.scrollTop = 0;
      const prefs = el('div','mem-prefs');
      const s = book.session;
      if (task) {
        const label = t('Use memory in this conversation');
        if (book.paused) prefs.append(row(t('Memory is paused'), t('Resume in your personal settings.'),button(t('Settings'),() => { dispose(); open(); },'tune')));
        else {
          prefs.append(row(label,s.project?.key ? t('Personal and project notes · {project}',{project:projectName(s.project)}) : t('Only personal notes are eligible here.'),
            toggle(label,s.enabled,() => session(!s.enabled,false))));
          if (book.automatic && s.enabled) {
            const auto = t('Suggest after each turn');
            const control = toggle(auto,s.learn && !book.automatic_limited,() => session(true,!s.learn));
            control.disabled = !!book.automatic_limited;
            prefs.append(row(auto,book.automatic_limited ? t('Automatic suggestions are off for tasks with a budget.') :
              t('Up to one additional model call per completed turn.'), control));
          }
        }
      } else {
        const label = t('Use long-term memory');
        prefs.append(row(label,t('Use relevant notes in new tasks on this service. You can skip them per task.'),toggle(label,!book.paused,() => settings(book.paused))));
        const auto = t('Suggest after each turn');
        const toggleAuto = toggle(auto,book.automatic,() => settings(undefined,!book.automatic));
        toggleAuto.disabled = book.paused;
        prefs.append(row(auto,book.automatic_limited ? t('Automatic suggestions are off for tasks with a budget.') :
          t('New tasks can make one extra model call per completed turn. Nothing is saved as a rule without your review.'),toggleAuto));
        if (book.automatic_limited && !book.automatic) toggleAuto.disabled = true;
      }
      content.append(prefs);
      const saved = book.items.filter(m => !task || !m.project.key || m.project.key === s.project?.key);
      const pending = suggestions();
      const groups = [['saved',t('Saved memories'),saved.length],['pending',t('Review suggestions'),pending.length]];
      if (task) groups.push(['used',t('Used here'),uses().length]);
      const bar = el('div','mem-bar');
      const tabs = el('div','mem-tabs');
      tabs.setAttribute('role','group');
      tabs.setAttribute('aria-label',t('Memory'));
      for (const [id,name,count] of groups) {
        const btn = button(name,() => {
          query = '';
          tab = id;
          draw();
          content.querySelector('[aria-pressed="true"]').focus({preventScroll:true});
        });
        btn.dataset.mem = id;
        btn.setAttribute('aria-pressed',String(id===tab));
        if (count) btn.append(el('span','',count));
        tabs.append(btn);
      }
      bar.append(tabs);
      const list = el('div','mem-list');
      if (tab === 'saved') {
        bar.append(button(t('Add memory'),() => edit(), 'add','ghost mem-add'));
        content.append(bar);
        const field = el('input');
        field.type = 'search';
        field.autocomplete = 'off';
        field.placeholder = t('Find a note or project');
        field.setAttribute('aria-label',field.placeholder);
        field.value = query;
        field.oninput = () => { query = field.value; showSaved(); };
        if (saved.length>3 || query) {
          const search = el('div','mem-search');
          search.append(workIcon('search'),field);
          content.append(search);
        }
        function showSaved() {
          list.replaceChildren();
          for (const m of saved.sort((a,b) => b.updated-a.updated)) {
            const hay = [m.title,m.text,m.keywords,projectName(m.project)].join(' ').toLowerCase();
            if (!hay.includes(query.toLowerCase().trim())) continue;
            list.append(savedRow(m));
          }
          if (!list.childElementCount) list.append(query
            ? empty('search',t('No matching memories'),t('Try another title or keyword.'))
            : empty('memory',t('What should carry over?'),t('Try “For weekly reports, calculate the rate from totals.” Only confirmed notes can affect future answers.')));
        }
        showSaved();
      } else if (tab === 'pending') {
        content.append(bar);
        for (const note of pending) list.append(proposalRow(note));
        if (!pending.length) list.append(empty('spark',t('Nothing to review'),
          task ? t('After a correction or a verified task, ask coder to suggest a reusable note.') : t('You can request a suggestion in a conversation, or enable suggestions for new tasks.')));
      } else {
        content.append(bar);
        for (const hit of [...uses()].reverse()) {
          const item = itemOf(hit.id);
          if (item) list.append(usedRow(item,hit));
        }
        if (!list.childElementCount) list.append(empty('memory',t('No memories used yet'),t('This list only includes notes supplied to the model in this conversation.')));
      }
      content.append(list);
      if (task) {
        const manage = button(t('Manage all'), () => { dispose(); open(); }, 'tune');
        const active = state.selectedDetail?.task_id === task ? state.selectedDetail : detail;
        const recent = (active.operator_messages || []).filter(m => m.state === 'admitted').at(-1);
        const reviewed = recent && recent.id === s.reflected_message && ['ready','empty'].includes(s.reflection);
        const suggest = button(reviewed ? t('Turn reviewed') : t('Suggest from latest turn'), () => confirm(
          t('Review the latest request?'), t('One extra call to {model} will use the latest request, eligible notes and verified checks. Review any suggestions before applying them.',{model:active.model}),
          t('Generate suggestions'), () => load({action:'reflect',model:active.model,message:recent.id},'','pending')),'spark','ghost mem-add');
        const running = s.reflection==='running' && Date.now()-s.reflected_at<90000;
        suggest.disabled = book.paused || running || !!reviewed || !active.model || !recent;
        footer.append(manage,suggest);
        if (!text && s.learn && !book.paused) {
          if (running) notice(t('Reviewing the latest request…'));
          else if (s.reflection === 'failed') notice(t('Suggestion request failed. Your task is unaffected.'),true);
          else if (s.reflection === 'stale') notice(t('Skipped because the conversation or memory changed.'));
          else if (s.reflection === 'skipped') notice(t('Skipped this request to avoid saving sensitive or incomplete information.'));
        }
      } else {
        const hint = el('div','mem-privacy');
        hint.append(workIcon('shield'),el('span','',t('Selected notes go to the task model and may appear in logs. Never include secrets.')));
        const clear = button(t('Clear all'), () => confirm(t('Clear all memories?'),
          t('This removes saved notes, versions and suggestions, and pauses memory. Past messages and logs stay unchanged.'),
          t('Clear all'),() => { query=''; load({action:'clear'},t('Memory cleared and paused.'),'saved'); },true),'trash','ghost mem-danger');
        clear.disabled = !book.items.length && !pending.length;
        footer.append(hint,clear);
      }
    }
    function empty(icon,title,description) {
      const box = el('div','mem-empty');
      box.append(workIcon(icon),el('strong','',title),el('p','',description));
      return box;
    }
    function actions(...buttons) {
      const box = el('div','mem-actions');
      box.append(...buttons);
      return box;
    }
    function confirm(title, explanation, label, action, danger = false) {
      clearTimeout(poll);
      editing = true;
      notice('');
      content.replaceChildren(el('h3','',title),el('p','mem-explain',explanation));
      const cancel = button(t('Cancel'),() => draw());
      footer.replaceChildren(cancel,button(label,action,'',danger?'danger':'primary'));
      cancel.focus();
    }
    function sourceText(note) {
      const s = note.source;
      if (!s?.task) return null;
      const source = el('div','mem-evidence');
      const d = state.tasks.find(task => task.task_id === s.task);
      const caption = d ? taskLabel(d) : s.task;
      source.append(el('span','',s.task === task ? (s.quote ? t('Your request') : t('Added from this conversation')) : t('From {session}',{session:caption})));
      if (s.quote) source.append(el('blockquote','',s.quote));
      if (s.check) {
        const proof = el('div','mem-proof');
        proof.append(workIcon('passed'),el('span','',t('Verified check · {goal}',{goal:s.check})));
        source.append(proof);
      }
      return source;
    }
    function card(m,scope = m.project) {
      const c = el('article','mem-entry');
      const top = el('div','mem-line');
      top.append(el('h3','',m.title),tag(projectName(scope),scope?.key ? 'project':''));
      c.append(top,el('p','mem-text',m.text));
      if (m.keywords) c.append(el('div','mem-keywords',t('When matching · {terms}',{terms:m.keywords})));
      return c;
    }
    function savedRow(m) {
      const box = card(m);
      const title = box.firstChild;
      if (m.disabled) title.append(tag(t('Paused')));
      if (expired(m)) title.append(tag(t('Expired'),'warn'));
      const enabled = !m.disabled;
      if (!expired(m)) {
        const ctl = toggle(t('Use {name}',{name:m.title}),enabled,() => load({action:'activate',id:m.id,enabled:!enabled},t('Memory settings saved.')));
        ctl.dataset.mem = m.id;
        title.append(ctl);
      }
      const details = el('details','mem-details');
      const summary = el('summary');
      summary.append(workIcon('next'),el('span','',t('Source and history')));
      details.append(summary,el('p','',t('Updated {date} · v{version}',{date:day(m.updated),version:m.version})));
      details.append(sourceText(m) || el('p','',t('Added manually')));
      if (m.positive || m.negative) details.append(el('p','',t('{positive} helpful · {negative} not helpful',{positive:m.positive||0,negative:m.negative||0})));
      for (const version of m.history || []) {
        const block = el('div','mem-version');
        block.append(el('strong','',version.title+' · v'+version.version),el('span','',day(version.updated)),
          el('p','',version.text));
        if (version.keywords) block.append(el('p','',t('When matching · {terms}',{terms:version.keywords})));
        if (version.expires) block.append(el('p','',t('Expires {date}',{date:day(version.expires)})));
        const source = sourceText(version);
        if (source) block.append(source);
        block.append(button(t('Restore version'),() => confirm(t('Restore version {version}?',{version:version.version}),version.text,t('Restore version'),
          () => load({action:'restore',id:m.id,version:version.version},t('Previous version restored.'))),'undo'));
        details.append(block);
      }
      const controls = actions(button(t('Edit'),() => edit(m),'pencil'),
        button(t('Forget'),() => confirm(t('Forget “{name}”?',{name:m.title}),
          t('This also removes previous versions. Existing messages and logs stay unchanged.'),t('Forget'),
          () => load({action:'forget',id:m.id},t('Memory forgotten.')),true),'trash','ghost mem-danger'));
      if (m.expires && !expired(m)) controls.prepend(el('span','mem-date',t('Expires {date}',{date:day(m.expires)})));
      const foot = el('div','mem-row-footer');
      foot.append(details,controls);
      box.append(foot);
      return box;
    }
    function proposalRow(m) {
      const previous = itemOf(m.replaces);
      const stale = !!m.replaces && previous?.version !== m.base;
      const box = card(m);
      const origin = sourceText(m);
      if (origin) box.append(origin);
      if (previous) box.append(el('p','mem-before',t('Currently saved · {text}',{text:previous.text})));
      if (stale) box.append(el('p','mem-warn',t('The saved version has changed. Discard this outdated suggestion.')));
      const accept = button(t('Review and save'),() => edit(undefined,m),'check','ghost mem-add');
      accept.disabled = stale;
      box.append(actions(accept,button(t('Dismiss suggestion'),() => load({action:'dismiss',suggestion:m.id},t('Suggestion dismissed.')))));
      return box;
    }
    function usedRow(m,u) {
      const latest = u.version === m.version;
      const version = latest ? m : m.history?.find(v => v.version === u.version);
      const box = version ? card(version,m.project) : el('article','mem-entry');
      box.append(el('span','mem-date', t('Sent {date} · v{version}',{date:day(u.at),version:u.version})));
      if (!latest) {
        box.append(el('p','mem-keywords',t('An older version was used.')));
        return box;
      }
      function vote(value,label) {
        const on = u.feedback === value;
        const b = button(label,() => load({action:'feedback',id:m.id,version:u.version,feedback:on?0:value},
          !on && value<0 ? t('This version will be skipped in this conversation.') : t('Feedback updated.')));
        b.dataset.mem = u.id+value;
        b.setAttribute('aria-pressed',String(on));
        return b;
      }
      box.append(actions(vote(1,t('Helpful')),vote(-1,t('Not helpful')),button(t('Edit'),() => edit(m),'pencil')));
      return box;
    }
    function edit(existing, suggestion, input) {
      clearTimeout(poll);
      editing = true;
      dirty = false;
      notice('');
      const previous = existing || itemOf(suggestion?.replaces);
      const project = suggestion?.project || existing?.project || book.session?.project;
      const value = suggestion || existing || (input ? {
        title:[...input.text.split(/[\n.!?,\u3002\uff01\uff1f\uff0c]/,1)[0]].slice(0,24).join('').trim(),
        text:input.text,
      } : {});
      const form = el('form','mem-editor');
      const name = existing ? t('Edit memory') : suggestion ? t('Review and save') : t('Add memory');
      form.append(el('h3','',name));
      if (suggestion) form.append(sourceText(suggestion));
      function field(label,key,limit,placeholder,multi = false) {
        const group = el('label','mem-field');
        const input = el(multi ? 'textarea' : 'input');
        input.name = key;
        input.dir = 'auto';
        input.required = key!=='keywords';
        input.maxLength = limit;
        input.autocomplete = 'off';
        input.value = value[key] || '';
        input.placeholder = placeholder;
        if (multi) input.rows = 4;
        group.append(el('span','',label),input);
        form.append(group);
        return input;
      }
      const title = field(t('Title'),'title',60,t('Weekly report format'));
      const advice = field(t('What to remember'),'text',400,t('For weekly reports, calculate the rate from totals.'),true);
      const terms = field(t('Keywords (optional)'),'keywords',100,t('Match any topic, separated by commas. Blank means general use.'));
      function choice(label,options,initial,select) {
        const group = el('fieldset','mem-choice');
        group.append(el('legend','',label));
        for (const [key,text] of options) {
          const b = button(text,() => {
            for (const item of group.querySelectorAll('button')) item.setAttribute('aria-pressed',String(item===b));
            dirty = true;
            select(key);
          });
          b.setAttribute('aria-pressed',String(key===initial));
          group.append(b);
        }
        form.append(group);
      }
      const override = !!(suggestion && previous && !previous.project.key && project?.key);
      let local = !!project?.key;
      const original = el('div','mem-before');
      function scope(key) {
        local = key;
        if (!previous) return;
        original.replaceChildren(el('strong','',override && local ? t('Override for this project only') : t('Update the existing memory')),
          el('p','',previous.text));
      }
      if ((!previous || override) && project?.key) {
        choice(t('Applies to'),[[true,t('Project · {name}',{name:projectName(project)})],[false,t('Personal')]],local,scope);
      } else form.append(el('p','mem-fixed',t('Applies to · {name}',{name:projectName(previous?.project)})));
      if (previous) { scope(local); form.append(original); }
      let days = previous?.expires && !override ? undefined : 0;
      const options = [[0,t('No expiry')],[30,t('30 days')],[90,t('90 days')],[365,t('1 year')]];
      if (days===undefined) options.unshift([undefined,t('Keep {date}',{date:day(previous.expires)})]);
      choice(t('Expires'),options,days,key => { days = key; });
      form.addEventListener('input',() => { dirty = true; });
      form.onsubmit = e => {
        e.preventDefault();
        if (busy || discardAction) return;
        const replacing = previous && !(override && local);
        query = '';
        load({action:'save',message:input?.id,id:replacing ? previous.id : undefined,suggestion:suggestion?.id,project:local,days,
          title:title.value.trim(),text:advice.value.trim(),keywords:terms.value.trim()}, task && !book.session.enabled && !book.paused ? t('Saved. Memory is off for this conversation.') : t('Memory saved.'),'saved');
      };
      content.replaceChildren(form);
      content.scrollTop = 0;
      footer.replaceChildren(el('span','mem-caution',t('Keep secrets out. Your current request always takes priority.')),
        actions(button(t('Cancel'),() => leave(() => draw())),button(t('Save memory'),() => form.requestSubmit(),'','primary')));
      (title.value && !input ? advice : title).focus({preventScroll:true});
      if (input) title.select();
    }
    load();
  }
}
