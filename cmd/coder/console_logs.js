'use strict';

// This is an independent view of saved, public conversation events. Never
// synthesize a missing exchange from these entries, expose private blocks,
// or render an entire durable step (which can contain internal state).
function sessionLogEvents(branch, prompts) {
  const rows = [], approvals = new Map();
  const json = value => JSON.stringify(value, null, 2);
  for (const entry of branch) {
    let position = 0;
    const add = (title, icon, body) => {
      if (body) rows.push({ id:entry.id + '/' + position++, time:entry.time, title, icon, body });
    };
    const data = entry.data || {};
    if (entry.type === 'await' && approvalPrompt(data.prompt)) {
      approvals.set(data.key, data.prompt.tool);
      add(t('Approval requested'), 'shield', data.prompt.tool);
    }
    if (entry.type === 'resume' && approvals.has(data.key)) {
      const decision = data.value?.decision || data.value?.type;
      const labels = new Map([
        ['approve', t('Approved')], ['reject', t('Declined')], ['edit', t('Approved with edits')],
        ['respond', t('Replied without running')], ['approve-session', t('Allowed for this task')],
      ]);
      add(t('Approval decision'), 'shield', [approvals.get(data.key), labels.get(decision)].filter(Boolean).join(' · '));
      approvals.delete(data.key);
    }
    const msg = transcriptMessage(entry);
    if (!['assistant','user'].includes(msg?.role) || !Array.isArray(msg.content)) continue;
    const prompt = prompts.get(entry.id);
    const assistant = msg.role === 'assistant';
    const title = assistant ? t('Saved reply') : entry.type === 'injected' || prompt?.text === null ? t('Task input') : t('You');
    let usedPrompt = false;
    for (const block of msg.content) {
      if (block?.type === 'text') {
        const operator = !assistant && typeof prompt?.text === 'string';
        if (!operator || !usedPrompt) add(title, assistant ? 'output' : 'input', operator ? prompt.text : block.text);
        usedPrompt = true;
      } else if (block?.type === 'tool_use') {
        add(t('Tool request'), 'terminal', [block.tool_name, json(block.input)].filter(Boolean).join('\n'));
      } else if (block?.type === 'tool_result') {
        const result = Array.isArray(block.content) ? block.content.filter(item => item?.type === 'text').map(item => item.text).join('\n') : '';
        // The approved input can differ from the model's original request.
        // A policy block has no executed input.
        const actual = !block.source && block.input && typeof block.input === 'object'
          ? t('Executed input') + '\n' + json(block.input) + '\n\n' : '';
        add(t('Tool result'), block.is_error ? 'warning' : 'terminal', actual + (result || block.source || t('No text output')));
      }
    }
  }
  return rows.reverse();
}

// A reading aid for common provider shapes. Unknown fields always stay
// accessible as sent. In particular, raw copy never re-serializes JSON.
function logInputSections(raw) {
  let payload;
  try { payload = JSON.parse(raw); } catch (_) { return []; }
  if (!payload || Array.isArray(payload) || typeof payload !== 'object') return [];
  const parts = [];
  const names = new Map([
    ['system', t('System instructions')], ['developer', t('Developer instructions')], ['user', t('User input')],
    ['model', t('Model reply')], ['assistant', t('Model reply')], ['tool', t('Tool result')],
  ]);
  const add = (label, value, show) => {
    const text = typeof value === 'string' ? value : JSON.stringify(value, null, 2);
    if (text) parts.push({ label, text, show });
  };
  for (const key of ['system', 'instructions', 'systemInstruction']) {
    if (key in payload) {
      add(t('System instructions'), payload[key], false);
      delete payload[key];
    }
  }
  for (const key of ['messages', 'input', 'contents']) {
    const messages = payload[key];
    if (!Array.isArray(messages)) continue;
    const latestUser = messages.findLastIndex(msg => msg?.role === 'user');
    messages.forEach((msg, i) => {
      const role = typeof msg?.role === 'string' ? msg.role : key;
      let label = names.get(role) || role;
      let value = msg;
      if (Array.isArray(msg?.tool_calls)) {
        label = t('Tool request');
        // Decode the provider's JSON-in-JSON arguments only for reading.
        for (const call of msg.tool_calls) {
          if (typeof call?.function?.arguments !== 'string') continue;
          try { call.function.arguments = JSON.parse(call.function.arguments); } catch (_) {}
        }
      } else if (Object.keys(msg || {}).every(k => ['role', 'content'].includes(k))) {
        if (typeof msg?.content === 'string' && msg.content) value = msg.content;
        if (Array.isArray(msg?.content) && msg.content.length && msg.content.every(b => b?.type === 'text' && typeof b.text === 'string')) {
          value = msg.content.map(b => b.text).join('\n');
        }
      }
      add(label, value, i === latestUser || i >= messages.length-2 && !['system','developer'].includes(role));
    });
    delete payload[key];
  }
  if (Array.isArray(payload.tools)) {
    add(t('Tool definitions ({count})', {count:payload.tools.length}), payload.tools, false);
    delete payload.tools;
  }
  if (Object.keys(payload).length) add(t('Request parameters'), payload, parts.length === 0);
  return parts;
}

function createSessionLogs() {
  const trigger = $('openSessionLogs');
  trigger.prepend(workIcon('activity'));
  let current;
  const close = () => current?.dispose();
  function sync(detail) {
    trigger.hidden = !(detail?.task_id && detail.task_id === state.selected && detail.thread_id);
    if (current && (trigger.hidden || current.task !== detail.task_id || current.thread !== detail.thread_id)) close();
  }
  trigger.addEventListener('click', open);
  return { open, sync, close };

  function open() {
    const detail = state.selectedDetail;
    sync(detail);
    if (trigger.hidden || current) return;
    const task = detail.task_id, thread = detail.thread_id;
    const base = '/coder/v1/tasks/' + encodeURIComponent(task) + '/logs';
    const path = base + '?thread_id=' + encodeURIComponent(thread);
    const view = current = { task, thread, dispose };
    let calls = [], events = [], selected = '', bodies = null;
    let section = 'calls', direction = 'response', raw = false, first = true;
    let indexRequest, detailRequest, error = '', timer, recording = false, paused = false;
    let hits = [], hit = 0, displayed = '', follow = true;
    const dialog = el('dialog', 'session-logs');
    dialog.setAttribute('aria-labelledby', 'sessionLogTitle');

    function button(cls, label, action, icon, iconOnly = false) {
      const b = el('button', 'ghost ' + cls);
      b.type = 'button';
      if (icon) b.prepend(workIcon(icon));
      if (iconOnly) {
        b.setAttribute('aria-label', label);
        b.title = label;
      } else b.append(label);
      b.addEventListener('click', action);
      return b;
    }
    function pressed(node, on) {
      node.setAttribute('aria-pressed', String(on));
    }
    function alive() {
      return current === view && dialog.open && state.selected === task && !state.connection.signal.aborted;
    }
    // Disabling a focused control while saving moves keyboard focus to
    // the document. Restore it only if the reader hasn't moved elsewhere.
    function restoreFocus(target) {
      if (alive() && document.activeElement === document.body) target.focus({preventScroll:true});
    }
    function dispose() {
      if (current !== view) return;
      current = null;
      indexRequest?.abort();
      detailRequest?.abort();
      clearTimeout(timer);
      bodies = null;
      dialog.close();
      dialog.remove();
      if (state.selected === task && !trigger.hidden && document.body.dataset.view === 'tasks') {
        $('taskContextToggle').focus({preventScroll:true});
      }
    }

    const header = el('div', 'log-head');
    const name = el('div', 'log-name');
    const title = el('h2', '', t('Session logs'));
    title.id = 'sessionLogTitle';
    name.append(title, el('span', '', selectedTitle()));
    const reload = button('log-refresh', t('Refresh logs'), () => refresh(true), 'repeat', true);
    const dismiss = button('log-close', t('Close'), dispose, 'close', true);
    header.append(workIcon('activity'), name, reload, dismiss);

    const modes = el('div', 'log-modes');
    const modelTab = button('log-calls', t('Model calls'), () => changeSection('calls'));
    const eventsTab = button('log-events', t('Session events'), () => changeSection('events'));
    modes.append(modelTab, eventsTab);
    const list = el('div', 'log-list');
    const aside = el('div', 'log-index');
    aside.append(modes, list);

    const pane = el('div', 'log-detail');
    const meta = el('div', 'log-meta');
    const tools = el('div', 'log-tools');
    const output = button('log-output', t('Model output'), () => switchBody('response'), 'output');
    const input = button('log-input', t('Model input'), () => switchBody('request'), 'input');
    const toggle = button('log-raw', t('Raw'), () => { follow = false; raw = !raw; renderBody(); }, 'code');
    const find = button('log-find', t('Find in raw text'), () => search(), 'search', true);
    const copy = el('div', 'log-copy');
    tools.append(input, output, toggle, find, copy);
    const searchRow = el('div', 'log-search');
    const field = el('input');
    field.type = 'search';
    field.maxLength = 160;
    field.placeholder = t('Find in raw text');
    field.setAttribute('aria-label', field.placeholder);
    field.autocomplete = 'off';
    field.spellcheck = false;
    const position = el('span', 'log-hits');
    position.setAttribute('role', 'status');
    const prev = button('log-prev', t('Previous match'), () => move(-1), 'send', true);
    const next = button('log-next', t('Next match'), () => move(1), 'send', true);
    const endFind = button('log-end-find', t('Close search'), () => { resetSearch(); find.focus(); }, 'close', true);
    searchRow.append(field, position, prev, next, endFind);
    searchRow.hidden = true;
    const note = el('div', 'log-note');
    const content = el('div', 'log-body');
    content.tabIndex = 0;
    content.setAttribute('role', 'region');
    content.setAttribute('aria-label', t('Log details'));
    pane.append(meta, tools, searchRow, note, content);
    const main = el('div', 'log-main');
    main.append(aside, pane);

    const foot = el('div', 'log-footer');
    const status = el('span');
    status.setAttribute('role', 'status');
    const pause = button('log-pause', '', togglePause);
    pause.hidden = true;
    const remove = button('log-remove', t('Clear model logs'), () => confirmClear(true));
    const confirm = el('div', 'log-confirm');
    const cancel = button('log-cancel', t('Cancel'), () => confirmClear(false));
    const clear = button('log-clear', t('Confirm clear'), clearLogs);
    confirm.append(el('span', '', t('Delete saved model calls for this session? Messages and running tasks are unaffected.')), cancel, clear);
    confirm.hidden = true;
    foot.append(workIcon('shield'), status, pause, remove);
    dialog.append(header, main, foot, confirm);
    dialog.addEventListener('close', dispose);
    dialog.addEventListener('click', event => {
      if (event.target === dialog && event.clientX !== 0) {
        const rect = dialog.getBoundingClientRect();
        if (event.clientX < rect.left || event.clientX > rect.right || event.clientY < rect.top || event.clientY > rect.bottom) dispose();
      }
    });
    dialog.addEventListener('keydown', event => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'f' && displayed) {
        event.preventDefault();
        search();
      }
      if (event.key === 'Escape' && (!confirm.hidden || !searchRow.hidden)) {
        event.preventDefault();
        if (!confirm.hidden) confirmClear(false);
        else endFind.click();
      }
    });
    document.body.append(dialog);
    dialog.showModal();
    dismiss.focus();
    refresh(true);

    function stamp(when) {
      const date = new Date(when);
      if (!when || !Number.isFinite(date.getTime())) return '';
      return date.toLocaleString([], { month:'2-digit', day:'2-digit', hour:'2-digit', minute:'2-digit', second:'2-digit', hourCycle:'h23' });
    }
    function duration(ms) {
      return ms < 1000 ? ms + '\u00a0ms' : (ms/1000).toFixed(1) + '\u00a0s';
    }
    function callStatus(call) {
      return ({ received:t('Response received'), failed:t('Request failed'), interrupted:t('Interrupted'), retry:t('Retried') })[call.state] || t('Unknown');
    }
    function callLabel(call) {
      if (call.state !== 'received') return callStatus(call);
      if (call.tool) return t('Tool request') + ' · ' + call.tool;
      return ({
        tool_use:t('Tool request'), max_tokens:t('Output limit reached'),
        refusal:t('Model declined'), end_turn:t('Model reply'),
      })[call.stop_reason] || t('Model reply');
    }
    function volume(bytes) {
      return bytes < 1024 ? bytes + '\u00a0B' : bytes < 1048576 ? (bytes/1024).toFixed(1) + '\u00a0KiB' : (bytes/1048576).toFixed(1) + '\u00a0MiB';
    }
    function readEvents() {
      const record = state.transcripts.get(task);
      if (!record || record.threadID !== thread) return [];
      const { branch } = activeTranscriptBranch(record.items);
      return sessionLogEvents(branch, keyedOperatorPrompts(branch));
    }
    function rows() { return section === 'calls' ? calls : events; }
    function changeSection(which) {
      if (section === which) return;
      if (!confirm.hidden) confirmClear(false);
      section = which;
      follow = true;
      events = readEvents();
      drawIndex();
      choose(rows()[0]);
    }
    function drawIndex() {
      const models = section === 'calls';
      pressed(modelTab, models);
      pressed(eventsTab, !models);
      const items = rows();
      const focus = list.contains(document.activeElement) && document.activeElement.dataset.id;
      list.replaceChildren();
      for (const item of items) {
        const row = button('log-item', '', () => {
          follow = false;
          if (selected !== item.id || !displayed) choose(item);
        });
        row.dataset.id = item.id;
        const heading = el('span', 'log-item-heading');
        const icon = models ? (item.state !== 'received' ? 'warning' : item.tool ? 'terminal' : 'output') : item.icon;
        heading.append(workIcon(icon), el('span', '', models ? callLabel(item) : item.title));
        if (models) row.dataset.state = item.state;
        row.append(heading, el('span', 'log-item-sub', models
          ? stamp(item.started_at) + ' · ' + duration(item.duration_ms)
          : stamp(item.time)));
        row.append(el('span', 'log-excerpt', models ? item.model : item.body.slice(0,100)));
        row.title = models ? [item.provider, item.model, item.stop_reason].filter(Boolean).join(' · ') : item.title;
        list.append(row);
        if (focus === item.id) row.focus({preventScroll:true});
      }
      if (!items.length) list.append(el('span','log-empty', models ? t('No saved calls') : t('No events yet')));
      footer();
    }
    function savingStatus() {
      if (!recording) return t('Model logging is disabled on this service.');
      if (paused) return t('Model logging is paused for this session. Saved calls remain available.');
      return '';
    }
    function footer() {
      remove.hidden = !calls.length || section !== 'calls';
      pause.hidden = !recording || !!error || (section !== 'calls' && !paused);
      pause.textContent = paused ? t('Resume logging') : t('Pause logging');
      status.textContent = error || savingStatus() || (section === 'events'
        ? calls.length ? t('Recent messages, tool activity and approvals from this session.') : t('Only saved events are available. Continue the conversation to see new model calls.')
        : t('Up to 40 calls for 7 days, subject to storage limits. Review private content before sharing.'));
    }
    async function togglePause() {
      if (!alive() || pause.disabled || !recording) return;
      clearTimeout(timer);
      indexRequest?.abort();
      pause.disabled = remove.disabled = reload.disabled = true;
      try {
        const result = await api(base + '/pause', {method:'POST',body:{thread_id:thread,paused:!paused}});
        if (!alive()) return;
        if (result?.paused !== !paused) throw new Error();
        paused = result.paused;
        await refresh(true);
      } catch (_) {
        if (!alive()) return;
        error = t('Could not confirm the logging setting. Refresh to check.');
        footer();
        reload.disabled = false;
        reload.focus();
      } finally {
        pause.disabled = remove.disabled = false;
        restoreFocus(error ? reload : pause.hidden ? eventsTab : pause);
      }
    }
    function busy() {
      return ['queued','admitting','admitted','running','cancelling'].includes(state.statuses.get(task)?.status);
    }
    function scheduleRefresh() {
      clearTimeout(timer);
      timer = setTimeout(() => refresh(false), 2500);
    }
    function confirmClear(show) {
      if (clear.disabled) return;
      confirm.hidden = !show;
      foot.hidden = show;
      reload.disabled = show;
      if (show) {
        clearTimeout(timer);
        indexRequest?.abort();
      } else if (!error) scheduleRefresh();
      (show ? cancel : remove).focus();
    }
    async function clearLogs() {
      if (!alive() || clear.disabled || confirm.hidden) return;
      clear.disabled = cancel.disabled = eventsTab.disabled = true;
      try {
        await api(base + '/clear', {method:'POST',body:{thread_id:thread}});
        if (!alive()) return;
        confirm.hidden = true;
        foot.hidden = false;
        calls = [];
        follow = true;
        drawIndex();
        choose();
        reload.disabled = false;
        reload.focus();
        await refresh(true);
      } catch (_) {
        if (!alive()) return;
        error = t('Could not confirm deletion. Refresh the log to check.');
        clear.disabled = false;
        confirmClear(false);
        footer();
      } finally {
        clear.disabled = cancel.disabled = eventsTab.disabled = false;
      }
    }

    function placeholder(message) {
      displayed = '';
      content.replaceChildren(el('div', 'log-empty', message));
      meta.replaceChildren();
      tools.hidden = note.hidden = true;
      resetSearch();
    }
    async function refresh(manual) {
      if (!alive() || !confirm.hidden) return;
      const wasBusy = busy();
      const focusedRefresh = manual && document.activeElement === reload;
      clearTimeout(timer);
      indexRequest?.abort();
      const controller = indexRequest = new AbortController();
      if (manual) reload.disabled = true;
      if (first) {
        pressed(modelTab, true);
        pressed(eventsTab, false);
        remove.hidden = true;
        placeholder(t('Loading logs…'));
      }
      try {
        const index = await api(path, {signal:controller.signal});
        if (!alive() || controller.signal.aborted) return;
        const previous = rows();
        if (!Array.isArray(index?.calls)) throw new Error();
        calls = index.calls;
        recording = index.recording;
        paused = index.paused === true;
        error = '';
        if (section === 'events' || !calls.length) events = readEvents();
        if (first && !calls.length && events.length && !(recording && !paused && wasBusy)) section = 'events';
        const items = rows();
        const changed = items.length !== previous.length || items.some((item, i) => item.id !== previous[i].id);
        if (manual || first || changed) {
          const newest = first || !selected || (follow && searchRow.hidden && content.scrollTop === 0 && !list.contains(document.activeElement));
          const target = !newest && items.find(item => item.id === selected) || items[0];
          drawIndex();
          if (first || target?.id !== selected || (manual && !displayed)) choose(target);
          else markSelected();
        }
        footer();
      } catch (err) {
        if (!alive() || controller.signal.aborted) return;
        error = err.status === 409 ? t('The session changed. Reopen it to see current logs.') : t('Model logs unavailable. Refresh or check the agent version.');
        if (manual || first || err.status === 409) {
          calls = [];
          events = readEvents();
          section = events.length ? 'events' : 'calls';
          drawIndex();
          choose(rows()[0]);
        }
        footer();
      } finally {
        if (alive() && !controller.signal.aborted) {
          first = false;
          reload.disabled = false;
          if (focusedRefresh) restoreFocus(reload);
          // One trailing read covers a call ending while this GET was in flight.
          if (!error && (wasBusy || busy())) scheduleRefresh();
        }
      }
    }
    function markSelected() {
      for (const row of list.querySelectorAll('.log-item')) {
        const active = row.dataset.id === selected;
        row.setAttribute('aria-current', String(active));
        if (active) row.scrollIntoView({block:'nearest',inline:'nearest'});
      }
    }
    async function choose(item) {
      detailRequest?.abort();
      bodies = null;
      selected = item?.id || '';
      markSelected();
      if (!item) {
        placeholder(error || (section === 'calls' ? savingStatus() || t('Requests and responses appear after a model call ends. Older conversations may only have session events.') : t('No events yet')));
        return;
      }
      if (section === 'events') {
        renderBody();
        return;
      }
      const controller = detailRequest = new AbortController();
      placeholder(t('Loading logs…'));
      try {
        const data = await api(path+'&call_id='+encodeURIComponent(item.id), {signal:controller.signal});
        if (!alive() || controller.signal.aborted) return;
        if (typeof data?.request !== 'string' || typeof data?.response !== 'string') throw new Error();
        bodies = data;
        renderBody();
      } catch (err) {
        if (!alive() || controller.signal.aborted) return;
        placeholder(err.status === 404 ? t('This call expired or was cleared. Refresh to update the list.') : t('Could not load this call. Try refreshing.'));
      }
    }

    function switchBody(which) {
      if (direction === which) return;
      follow = false;
      direction = which;
      renderBody();
    }
    function renderBody() {
      const item = rows().find(row => row.id === selected);
      if (!item) return;
      const model = section === 'calls';
      if (model && !bodies) return;
      resetSearch();
      content.replaceChildren();
      content.scrollTop = 0;
      tools.hidden = false;
      const request = direction === 'request';
      input.hidden = output.hidden = toggle.hidden = !model;
      pressed(input, request);
      pressed(output, !request);
      meta.replaceChildren();
      const title = el('div','log-model');
      title.append(el('strong','',model ? [item.provider, item.model].filter(Boolean).join(' / ') : item.title));
      if (model) {
        const stateLabel = el('span','log-state', callStatus(item));
        stateLabel.dataset.state = item.state;
        stateLabel.title = item.stop_reason || '';
        title.append(stateLabel);
      }
      const facts = [stamp(model ? item.started_at : item.time)];
      if (model) {
        if (item.agent) facts.push(item.agent);
        if (item.attempt > 1) facts.push(t('Attempt {n}',{n:item.attempt}));
        if (item.http_status) facts.push('HTTP ' + item.http_status);
        facts.push(duration(item.duration_ms));
        const u = item.usage;
        if (u?.known) {
          const n = u.input_tokens + (u.cache_read_tokens || 0) + (u.cache_write_tokens || 0);
          facts.push(t('{input} in · {output} out (tokens)', { input:n.toLocaleString(), output:u.output_tokens.toLocaleString() }));
        }
        if (!u?.known) facts.push(t('{input} sent · {output} received', {input: volume(item.request_bytes), output: volume(item.response_bytes)}));
      }
      meta.append(title, el('div', 'log-facts', facts.filter(Boolean).join('  ·  ')));

      const source = model ? bodies[direction] : item.body;
      const sections = model && request && !raw ? logInputSections(source) : [];
      const showRaw = model && (raw || !(request ? sections.length : bodies.final));
      pressed(toggle, showRaw);
      const canRead = model && (request ? source && source !== '[redacted]' : bodies.final);
      toggle.disabled = !canRead;
      displayed = model && !request && !showRaw ? bodies.final : source;
      const warnings = [];
      if (model && item[direction+'_truncated']) warnings.push(t('The capture limit was reached. Some data was omitted.'));
      if (model && item[direction+'_filtered']) warnings.push(t('Private or unsupported fields were hidden.'));
      note.hidden = !warnings.length;
      note.textContent = warnings.join(' ');
      const label = model && (request || showRaw) ? t('Copy raw text') : t('Copy');
      copy.replaceChildren(copyButton(() => displayed, label, label, true));
      copy.hidden = !displayed || displayed === '[redacted]';
      find.disabled = copy.hidden;
      if (!displayed) {
        content.append(el('div','log-empty',request ? t('No request body captured') : t('No response body captured')));
      } else if (displayed === '[redacted]') {
        content.append(el('div','log-empty',t('Body withheld')));
      } else if (model && request && !showRaw) {
        for (const part of sections) {
          const group = el('details', 'log-group');
          group.open = part.show;
          const heading = el('summary');
          heading.append(workIcon('next'), el('strong', '', part.label));
          if (!part.show) heading.append(el('span', '', part.text.slice(0,140)));
          group.append(heading, el('pre','log-section-text',part.text));
          content.append(group);
        }
      } else {
        const pre = el('pre',showRaw ? 'log-source' : 'log-readable', displayed);
        content.append(pre);
      }
    }

    function resetSearch() {
      searchRow.hidden = true;
      field.value = '';
      const mark = content.querySelector('mark');
      if (mark) mark.parentElement.textContent = displayed;
      hits = [];
    }
    function search() {
      if (find.disabled || !displayed) return;
      follow = false;
      if (section === 'calls' && !raw) {
        raw = true;
        renderBody();
      }
      searchRow.hidden = false;
      if (!field.value) move(0);
      field.focus();
      field.select();
    }
    function move(by) {
      prev.disabled = next.disabled = hits.length < 2;
      const pre = content.querySelector('pre');
      if (!pre) return;
      if (!hits.length) {
        position.textContent = field.value ? t('No matches') : '';
        if (pre.querySelector('mark')) pre.textContent = displayed;
        return;
      }
      hit = (hit + hits.length + by) % hits.length;
      const from = hits[hit], to = from + field.value.length;
      const mark = el('mark', '', displayed.slice(from, to));
      pre.replaceChildren(displayed.slice(0, from), mark, displayed.slice(to));
      position.textContent = (hit + 1) + ' / ' + hits.length;
      mark.scrollIntoView({block:'center',inline:'nearest'});
    }
    field.addEventListener('input', () => {
      hits = messageReader.matches(displayed, field.value);
      hit = 0;
      move(0);
    });
    field.addEventListener('keydown', event => {
      if (event.key === 'Enter' && !event.isComposing) {
        event.preventDefault();
        move(event.shiftKey ? -1 : 1);
      }
    });
  }
}
