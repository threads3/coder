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
    const item = {bar, manage, name, skip:false, skipLearn:false};
    item.include = toggle(t('Use memory for this task'), false, () => {
      item.skip = !item.skip;
      refresh();
    });
    item.learn = toggle(t('Suggest memories for this task'), false, () => {
      item.skipLearn = !item.skipLearn;
      refresh();
    });
    item.learn.firstChild.textContent = t('Suggest');
    item.learn.title = t('Up to one additional model call per completed turn.');
    bar.append(manage, item.include, item.learn);
    const prompt = form.elements.prompt;
    (prompt.closest('label') || prompt).after(bar);
    drafts.set(form, item);
  }

  function refresh() {
    const next = agentHosts.selected();
    const busy = intakeSubmitting() || openingReceipt.active();
    const learn = counts?.automatic && !counts.automatic_limited;
    for (const [form, item] of drafts) {
      if (next !== target && target !== undefined) item.skip = item.skipLearn = !!form.elements.prompt.value.trim();
      const show = supported() && !next && counts && !counts.paused &&
        (counts.saved || learn) && !form.elements.prompt.parentElement.hidden;
      if (item.bar.hidden === !!show) item.bar.hidden = !show;
      if (!show) continue;
      const name = t('Long-term memory');
      if (item.name.textContent !== name) item.name.textContent = name;
      if (item.include.getAttribute('aria-checked') !== String(!item.skip)) {
        item.include.setAttribute('aria-checked', String(!item.skip));
      }
      item.learn.hidden = !learn;
      item.learn.disabled = busy;
      if (item.learn.getAttribute('aria-checked') !== String(!item.skipLearn)) {
        item.learn.setAttribute('aria-checked', String(!item.skipLearn));
      }
      const status = learn ? t('Recall') : item.skip ? t('Skipped for this task') : t('Use for this task');
      if (item.include.firstChild.textContent !== status) item.include.firstChild.textContent = status;
      if (item.include.disabled !== busy) item.include.disabled = item.manage.disabled = busy;
    }
    target = next;
  }
  function mode(form) {
    const item = drafts.get(form);
    if (!supported() || agentHosts.selected() || !item || item.bar.hidden || counts?.paused) return '';
    if (counts.automatic && !counts.automatic_limited && !item.skipLearn) return item.skip ? 'suggest' : 'learn';
    return item.skip ? '' : 'use';
  }
  function disconnect() {
    close();
    ++catalogSeq;
    counts = undefined;
    target = undefined;
    for (const item of drafts.values()) {
      item.skip = item.skipLearn = false;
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
  function requestText(input) {
    return (input || '').split(/\n\n(?:Attached files copied into the workspace:|My preferences \(the task above takes priority in case of conflict\)|\u6211\u7684\u504f\u597d\uff08)/,1)[0].trim();
  }
  function bookmark(role, id, input) {
    const detail = state.selectedDetail;
    if (!eligible(detail) || !input) return;
    // Copy only the user's draft, never the attachment index or a profile
    // appended by the composer. No model call and no write until Save.
    const text = requestText(input);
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
    mirror(from,to) {
      drafts.get(to).skip = drafts.get(from).skip;
      drafts.get(to).skipLearn = drafts.get(from).skipLearn;
      refresh();
    },
    reset(form,restored = false) { drafts.get(form).skip = drafts.get(form).skipLearn = restored; refresh(); },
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
    let book, tab = '', query = '', filter = 'all', busy = false, editing = false, dirty = false;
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
        memory_keywords:t('Separate keywords with commas. Close each quoted phrase.'),
        memory_sensitive:t('Remove secrets, private paths and sensitive details.'),
        memory_changed:t('Memory or this conversation changed. Refresh before continuing.'),
        memory_busy:t('This turn has already been reviewed or is being reviewed.'),
        memory_conflict:t('A memory with this title or content already exists. Edit it or choose a different title.'),
        memory_source:t('No eligible request. Finish a turn first. Sensitive or long requests are skipped.'),
        memory_proof:t('No verified check is available for this turn. Complete a check or edit the procedure manually.'),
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
      notice(reflection ? t('Reviewing this task…') : change ? t('Saving…') : t('Loading…'));
      try {
        const result = await api(path(detail), {target:'',signal:controller.signal,
          ...(change ? {method:'POST',body:{...change,base_revision:book.revision}} : {})});
        if (!alive()) return;
        book = result;
        book.items ||= [];
        book.suggestions ||= [];
        ++catalogSeq;
        counts = {saved:book.items.length,automatic:book.automatic,paused:book.paused,
          automatic_limited:task ? counts?.automatic_limited : book.automatic_limited};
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
        if (book.session?.reflection === 'running' && Date.now()-book.session.reflected_at<120000) {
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
      return book.suggestions.filter(s => !task || s.source.task === task || s.also_seen?.includes(task));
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
    function reviewReason(m) {
      if (expired(m)) return t('Expired');
      if (m.disabled) return '';
      if ((m.negative || 0) > (m.positive || 0)) return t('More negative feedback');
      if (Date.now() - (m.last_used || m.updated) > 90*86400000) return t('Unused for 90 days');
      return '';
    }
    function preferred(m) {
      const ref = book.session?.priority;
      return ref?.id === m.id && ref.version === m.version;
    }
    function canPrioritize(m) {
      if (book.paused || !book.session?.enabled || m.disabled || expired(m)) return false;
      if (uses().some(u => u.id === m.id && u.version === m.version && u.feedback < 0)) return false;
      const subject = v => v.title.toLowerCase().replace(/\s/g,'');
      return !!m.project.key || !book.items.some(other => other.project.key &&
        other.project.key === book.session.project?.key && !other.disabled && !expired(other) && subject(other) === subject(m));
    }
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
            toggle(label,s.enabled,() => session(!s.enabled,s.learn))));
          if (book.automatic) {
            const auto = t('Suggest after each turn');
            const control = toggle(auto,s.learn && !book.automatic_limited,() => session(s.enabled,!s.learn));
            control.disabled = !!book.automatic_limited;
            prefs.append(row(auto,book.automatic_limited ? t('Automatic suggestions are off for tasks with a budget.') :
              s.enabled ? t('Up to one additional model call per completed turn.') :
                t('Up to one extra call per turn. Saved notes stay out of the request.'), control));
          }
        }
      } else {
        const label = t('Long-term memory');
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
      const review = task ? reviewOptions() : null;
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
        const filters = el('div','mem-filters');
        const methods = saved.filter(m => m.when).length;
        const outdated = saved.filter(reviewReason).length;
        if ((!methods && filter === 'methods') || (!outdated && filter === 'review')) filter = 'all';
        if (methods || outdated) {
          filters.setAttribute('role','group');
          filters.setAttribute('aria-label',t('Filter memories'));
          for (const [key,label,count] of [['all',t('All'),saved.length],['methods',t('Procedures'),methods],['review',t('Check relevance'),outdated]]) {
            if (!count) continue;
            const option = button(label,() => {
              filter = key;
              for (const item of filters.children) item.setAttribute('aria-pressed',String(item===option));
              showSaved();
            });
            option.setAttribute('aria-pressed',String(key===filter));
            option.append(el('span','',count));
            filters.append(option);
          }
          content.append(filters);
        }
        function showSaved() {
          list.replaceChildren();
          for (const m of saved.sort((a,b) => Number(preferred(b))-Number(preferred(a)) || b.updated-a.updated)) {
            if (filter === 'methods' && !m.when || filter === 'review' && !reviewReason(m)) continue;
            const hay = [m.title,m.when,m.text,m.verify,m.keywords,projectName(m.project)].join(' ').toLowerCase();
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
        for (const note of pending) list.append(proposalRow(note,review));
        if (!pending.length) list.append(empty('spark',t('Nothing to review'),
          task ? t('After a correction or a verified task, ask coder to suggest a reusable note.') : t('You can request a suggestion in a conversation, or enable suggestions for new tasks.')));
      } else {
        content.append(bar);
        for (const hit of [...uses()].reverse()) {
          const item = itemOf(hit.id);
          if (item) list.append(usedRow(item,hit,review));
        }
        if (!list.childElementCount) list.append(empty('memory',t('No memories used yet'),t('This list only includes notes supplied to the model in this conversation.')));
      }
      content.append(list);
      if (task) {
        const manage = button(t('Manage all'), () => { dispose(); open(); }, 'tune');
        const {earlier,reviewed,blocked,running} = review;
        const finished = reviewed && (!earlier.length || s.reviewed_with_context);
        const suggest = button(finished ? t('Turn reviewed') : t('Review this task'),
          () => reviewTurn(review),'spark','ghost mem-add');
        suggest.disabled = blocked || !!finished;
        footer.append(manage,suggest);
        if (!text && s.learn && !book.paused) {
          if (running) notice(t('Reviewing this task…'));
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
    function reviewOptions() {
      const active = state.selectedDetail?.task_id === task ? state.selectedDetail : detail;
      const admitted = (active.operator_messages || []).filter(m => m.state === 'admitted' && m.thread === active.thread_id);
      const recent = admitted.at(-1);
      const earlier = (admitted.length>5 ? [admitted[0],...admitted.slice(-4)] : admitted).slice(0,-1)
        .map(m => ({id:m.id,text:requestText(m.operator_prompt)})).filter(m => m.text && [...m.text].length<=600);
      const s = book.session;
      const reviewed = recent && recent.id === s.reflected_message && ['ready','empty'].includes(s.reflection);
      const running = s.reflection==='running' && Date.now()-s.reflected_at<120000;
      const blocked = book.paused || running || !active.model || !recent;
      const methods = blocked || (reviewed && s.reviewed_with_context) ? [] : book.items.filter(m =>
        m.when && canPrioritize(m) && uses().some(u => u.id === m.id && u.version === m.version));
      const drafts = suggestions().filter(m => m.when && !m.replaces && !m.also_seen?.length &&
        m.source.task === task && m.source.message === recent?.id);
      return {model:active.model,recent,earlier,reviewed,running,blocked,methods,drafts};
    }
    function reviewTurn({model,recent,earlier,reviewed},method,draft) {
      const explanation = method ? t('One extra call to {model} will use only this procedure, selected requests and checks verified this turn. You review changes before saving.',{model}) :
        book.session.enabled
        ? t('One extra call to {model} will use the requests below, relevant memories and verified checks from this turn. You decide what to save.',{model})
        : t('One extra call to {model} will use the requests below and verified checks from this turn. Your saved memories are excluded.',{model});
      const selected = new Set();
      const improve = method && {id:method.id,version:method.version};
      confirm(method ? t('Improve procedure') : t('Review this task'),explanation,t('Generate suggestions'),() =>
        load({action:'reflect',model,message:recent.id,earlier:[...selected],improve,suggestion:draft?.id},'','pending'));
      if (method) {
        content.append(card(method));
        if (draft) content.append(el('p','mem-keywords',t('A new revision will replace this pending suggestion only if an improvement is found.')));
      }
      content.scrollTop = 0;
      const submit = footer.querySelector('.primary');
      const current = el('section','mem-current');
      current.append(el('strong','',t('Latest request · included')),el('p','mem-text',requestText(recent.operator_prompt)));
      content.append(current);
      const needsContext = !!reviewed && !method;
      submit.disabled = needsContext;
      if (earlier.length) {
        const choices = el('fieldset','mem-requests');
        choices.append(el('legend','',needsContext ? t('Already reviewed. Select earlier context to review again.') : t('Include earlier requests (optional)')),
          el('p','mem-keywords',t('Only checked messages will be added. Choose from the first request and three recent ones, up to 600 characters each.')));
        for (const row of earlier) {
          const label = el('label');
          const input = el('input');
          input.type = 'checkbox';
          input.onchange = () => {
            if (input.checked) selected.add(row.id);
            else selected.delete(row.id);
            submit.disabled = needsContext && !selected.size;
          };
          label.append(input,el('span','mem-text',row.text));
          choices.append(label);
        }
        content.append(choices);
      }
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
        proof.append(workIcon('passed'),el('span','',s.retried ? t('Verified after retry · {goal}',{goal:s.check}) : t('Verified check · {goal}',{goal:s.check})));
        source.append(proof);
      }
      return source;
    }
    // Highlight only literal differences, without parsing model text as markup.
    function revisedText(tag,value,before) {
      const body = el(tag,'mem-text',value);
      if (!before || value === before) return body;
      const from = [...before], to = [...value];
      let left = 0, right = 0;
      const n = Math.min(from.length,to.length);
      while (left<n && from[left]===to[left]) left++;
      while (right<n-left && from.at(-right-1)===to.at(-right-1)) right++;
      if (left + right < to.length) {
        body.replaceChildren(to.slice(0,left).join(''),el('mark','',to.slice(left,to.length-right).join('')),
          to.slice(to.length-right).join(''));
      }
      return body;
    }
    function memoryBody(m,previous) {
      if (!m.when) return revisedText('p',m.text,previous?.text);
      const steps = el('dl','mem-procedure');
      for (const [label,key] of [[t('When to use'),'when'],[t('Steps'),'text'],[t('How to verify'),'verify']]) {
        steps.append(el('dt','',label),revisedText('dd',m[key],previous?.[key]));
      }
      return steps;
    }
    function describe(m) {
      const terms = m.keywords && t('When matching · {terms}',{terms:m.keywords});
      return [m.when,m.text,m.verify,terms].filter(Boolean).join('\n');
    }
    function activity(m) {
      return el('p','mem-keywords',m.sessions && m.last_used ?
        t('Sent in {count} conversations · Last sent {date}',{count:m.sessions,date:day(m.last_used)}) :
        t('No recorded use for this version'));
    }
    function card(m,scope = m.project) {
      const c = el('article','mem-entry');
      const top = el('div','mem-line');
      top.append(el('h3','',m.title),tag(projectName(scope),scope?.key ? 'project':''));
      if (m.when) top.append(tag(t('Procedure'),'method'));
      if (m.replaces) top.append(tag(t('Proposed revision'),'project'));
      c.append(top,memoryBody(m,itemOf(m.replaces)));
      if (m.keywords) c.append(el('div','mem-keywords',t('When matching · {terms}',{terms:m.keywords})));
      return c;
    }
    function savedRow(m) {
      const box = card(m);
      const title = box.firstChild;
      if (m.disabled) title.append(tag(t('Paused')));
      const reason = reviewReason(m);
      if (reason) title.append(tag(reason,'warn'));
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
      details.append(activity(m),sourceText(m) || el('p','',t('Added manually')));
      if (m.positive || m.negative) details.append(el('p','',t('{positive} helpful · {negative} not helpful',{positive:m.positive||0,negative:m.negative||0})));
      for (const version of m.history || []) {
        const block = el('div','mem-version');
        block.append(el('strong','',version.title+' · v'+version.version),el('span','',day(version.updated)),
          memoryBody(version),activity(version));
        if (version.keywords) block.append(el('p','',t('When matching · {terms}',{terms:version.keywords})));
        if (version.expires) block.append(el('p','',t('Expires {date}',{date:day(version.expires)})));
        const source = sourceText(version);
        if (source) block.append(source);
        block.append(button(t('Restore version'),() => confirm(t('Restore version {version}?',{version:version.version}),describe(version),t('Restore version'),
          () => load({action:'restore',id:m.id,version:version.version},t('Previous version restored.'))),'undo'));
        details.append(block);
      }
      const controls = actions(button(t('Edit'),() => edit(m),'pencil'),
        button(t('Forget'),() => confirm(t('Forget “{name}”?',{name:m.title}),
          t('This also removes previous versions. Existing messages and logs stay unchanged.'),t('Forget'),
          () => load({action:'forget',id:m.id},t('Memory forgotten.')),true),'trash','ghost mem-danger'));
      if (canPrioritize(m)) {
        const on = preferred(m);
        const pin = button(on ? t('Prioritized') : t('Prioritize here'),() =>
          load({action:'priority',id:m.id,version:m.version,enabled:!on},
            on ? t('Priority removed.') : t('This version takes priority here, starting with the next request.')));
        pin.setAttribute('aria-pressed',String(on));
        pin.title = t('Choose one version for this conversation, even without a topic match. Editing it clears the selection.');
        pin.dataset.mem = 'priority-'+m.id;
        controls.prepend(pin);
      }
      if (m.expires && !expired(m)) controls.prepend(el('span','mem-date',t('Expires {date}',{date:day(m.expires)})));
      const foot = el('div','mem-row-footer');
      foot.append(details,controls);
      box.append(foot);
      return box;
    }
    function proposalRow(m,review) {
      const previous = itemOf(m.replaces);
      const stale = !!m.replaces && previous?.version !== m.base;
      const box = card(m);
      const origin = sourceText(m);
      if (m.also_seen?.length) box.append(el('span','mem-keywords',t('Same suggestion in {count} tasks',{count:m.also_seen.length+1})));
      if (origin) box.append(origin);
      if (previous) {
        const compare = el('details','mem-details');
        const summary = el('summary');
        summary.append(workIcon('next'),el('span','',t('Compare with saved version {version}',{version:previous.version})));
        compare.append(summary,memoryBody(previous));
        if (previous.keywords) compare.append(el('p','',t('When matching · {terms}',{terms:previous.keywords})));
        box.append(compare);
      }
      if (stale) box.append(el('p','mem-warn',t('The saved version has changed. Discard this outdated suggestion.')));
      const accept = button(t('Review and save'),() => edit(undefined,m),'check','ghost mem-add');
      accept.disabled = stale;
      const controls = actions(accept);
      if (review?.methods.length === 1 && review.drafts.includes(m)) {
        controls.append(button(t('Improve procedure'),() => reviewTurn(review,review.methods[0],m)));
      }
      controls.append(button(t('Dismiss suggestion'),() => load({action:'dismiss',suggestion:m.id},t('Suggestion dismissed.'))));
      box.append(controls);
      return box;
    }
    function usedRow(m,u,review) {
      const latest = u.version === m.version;
      const version = latest ? m : m.history?.find(v => v.version === u.version);
      const box = version ? card(version,m.project) : el('article','mem-entry');
      box.append(el('span','mem-date', t('Sent {date} · v{version}',{date:day(u.at),version:u.version})));
      const why = {selected:t('Selected for this conversation'),default:t('General preference'),
        situation:t('Situation matched'),keywords:t('Keyword matched'),followup:t('Follow-up on the previous topic')}[u.reason];
      if (why) box.append(el('span','mem-keywords',t('First sent because · {reason}',{reason:why})));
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
      const controls = actions(vote(1,t('Helpful')),vote(-1,t('Not helpful')));
      if (review.methods.includes(m)) {
        controls.append(button(t('Improve procedure'),() => reviewTurn(review,m)));
      }
      controls.append(button(t('Edit'),() => edit(m),'pencil'));
      box.append(controls);
      return box;
    }
    const keywordText = field => field.value.trim().replace(/[\r\n\t]+/g,' ');
    // Preview just the draft topic, independent of saved records and session history.
    function matchPreview(form, terms, when, advice) {
      const box = el('details','mem-details mem-preview');
      const summary = el('summary');
      summary.append(workIcon('next'),el('span','',t('Test a match')));
      const row = el('div','mem-preview-row');
      const label = el('label','mem-field');
      const sample = el('textarea');
      sample.rows = 1;
      sample.setAttribute('aria-label',t('Example request'));
      sample.dir = 'auto';
      sample.autocomplete = 'off';
      sample.maxLength = 500;
      sample.placeholder = t('Try a future request');
      const result = el('p');
      result.setAttribute('role','status');
      const test = button(t('Test'),preview,'','ghost mem-add');
      let seq = 0;
      function reset() {
        ++seq;
        result.textContent = '';
        result.classList.remove('is-error');
        test.disabled = !sample.value.trim();
      }
      async function preview() {
        if (test.disabled || busy || !alive() || discardAction) return;
        if (!when.disabled && !when.reportValidity()) return;
        const request = ++seq;
        const current = () => request === seq && alive() && form.isConnected;
        test.disabled = true;
        result.classList.remove('is-error');
        result.textContent = t('Testing…');
        const keywords = keywordText(terms);
        try {
          const {match} = await api(path(detail), {target:'', signal:controller.signal, method:'POST',
            body:{action:'preview', sample:sample.value.trim(), keywords,
              when:when.disabled ? '' : when.value.trim(), text:when.disabled ? '' : advice.value.trim()}});
          if (!current()) return;
          result.textContent = ({
            keywords:t('Matches a keyword. Selection also depends on scope and ranking.'),
            situation:t('Matches the situation. Selection also depends on scope and ranking.'),
            default:t('General preference. Applies to any topic within its scope.'),
          })[match] || (keywords ? t('No keyword matches. Try another term or add a synonym.') :
            t('No situation match. Try a more specific situation or add keywords.'));
        } catch (e) {
          if (!current()) return;
          result.classList.add('is-error');
          result.textContent = message(e);
        } finally {
          if (current()) test.disabled = false;
        }
      }
      sample.onkeydown = e => {
        if (e.key !== 'Enter' || e.isComposing) return;
        e.preventDefault();
        preview();
      };
      sample.oninput = e => { e.stopPropagation(); reset(); };
      for (const input of [terms,when,advice]) input.addEventListener('input',reset);
      label.append(sample);
      row.append(label,test);
      box.append(summary,el('p','',t('Use double quotes for phrases, e.g. “release notes”.')),
        row,result,el('p','',t('Only checks this topic on the current service. No model call or saved example.')));
      form.append(box);
      reset();
      return reset;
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
      let procedure = !!value.when;
      choice(t('Memory type'),[[false,t('Preference')],[true,t('Procedure')]],procedure,showType);
      const title = field(t('Title'),'title',60,t('Weekly report format'));
      const when = field(t('When to use'),'when',120,t('Comparing weekly ticket resolution rates'));
      const advice = field(t('What to remember'),'text',400,t('For weekly reports, calculate the rate from totals.'),true);
      const verify = field(t('How to verify'),'verify',180,t('Recalculate from the source totals and compare both results.'),true);
      verify.rows = 2;
      const terms = field(t('Keywords (optional)'),'keywords',100,'',true);
      terms.rows = 1;
      const resetPreview = matchPreview(form,terms,when,advice);
      function showType(method) {
        resetPreview();
        procedure = method;
        for (const field of [when,verify]) {
          field.parentElement.hidden = field.disabled = !method;
          field.required = method;
        }
        advice.previousElementSibling.textContent = method ? t('Steps') : t('What to remember');
        terms.placeholder = method ? t('Blank matches the situation. Keywords narrow the scope.') :
          t('Match any topic, separated by commas. Blank means general use.');
      }
      showType(procedure);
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
          memoryBody(previous));
        if (previous.keywords) original.append(el('p','',t('When matching · {terms}',{terms:previous.keywords})));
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
        filter = 'all';
        load({action:'save',message:input?.id,id:replacing ? previous.id : undefined,suggestion:suggestion?.id,project:local,days,
          when:procedure ? when.value.trim() : '', verify:procedure ? verify.value.trim() : '',
          title:title.value.trim(),text:advice.value.trim(),keywords:keywordText(terms)}, task && !book.session.enabled && !book.paused ? t('Saved. Memory is off for this conversation.') : t('Memory saved.'),'saved');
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
