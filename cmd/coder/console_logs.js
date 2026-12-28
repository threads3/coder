'use strict';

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
    let section = 'calls', direction = 'final', raw = false, first = true;
    let indexRequest, detailRequest, error = '', timer, recording = false, paused = false;
    let displayed = '', follow = true, hit = 0, hits = null, detailKey = '';
    const readings = new Map();
    const sections = { calls:{}, events:{} };
    const narrow = matchMedia('(max-width: 760px)');
    const clock = new Intl.DateTimeFormat([], {
      month:'2-digit', day:'2-digit', hour:'2-digit', minute:'2-digit', second:'2-digit', hourCycle:'h23',
    });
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
      unmark();
      indexRequest?.abort();
      detailRequest?.abort();
      clearTimeout(timer);
      narrow.removeEventListener('change', updateWidth);
      resize.disconnect();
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
    const taskTitle = el('span', '', selectedTitle());
    taskTitle.title = taskTitle.textContent;
    name.append(title, taskTitle);
    const reload = button('log-refresh', t('Refresh logs'), () => refresh(true), 'repeat', true);
    const dismiss = button('log-close', t('Close'), dispose, 'close', true);
    const expand = button('log-expand', t('Enlarge logs'), () => {
      const full = dialog.classList.toggle('log-full');
      expand.replaceChildren(workIcon(full ? 'shrink' : 'expand'));
      expand.title = full ? t('Restore window') : t('Enlarge logs');
      expand.setAttribute('aria-label', expand.title);
    }, 'expand', true);
    const logo = el('span', 'log-brand');
    logo.append(workIcon('activity'));
    header.append(logo, name, reload, expand, dismiss);

    const modes = el('div', 'log-modes');
    const modelTab = button('log-calls', t('Model calls'), () => changeSection('calls'));
    const eventsTab = button('log-events', t('Session events'), () => changeSection('events'));
    const callCount = el('span', 'log-count');
    modelTab.append(callCount);
    modes.append(modelTab, eventsTab);
    const pick = button('log-pick', '', () => setPicker(!pickerOpen()), 'list');
    pick.setAttribute('aria-controls', 'logBrowser');
    const browser = el('div', 'log-browser');
    browser.id = 'logBrowser';
    const filterBox = el('div', 'log-filter');
    const filter = el('input');
    filter.type = 'search';
    filter.maxLength = 100;
    filter.autocomplete = 'off';
    filter.spellcheck = false;
    filter.addEventListener('input', () => {
      follow = false;
      sections[section].filter = filter.value;
      drawIndex();
    });
    filter.addEventListener('keydown', event => {
      if (event.isComposing || !['Enter','ArrowDown'].includes(event.key)) return;
      event.preventDefault();
      const first = list.querySelector('button');
      first?.focus();
      if (event.key === 'Enter' || !pickerOpen()) first?.click();
    });
    const shortcut = el('kbd', '', '/');
    shortcut.setAttribute('aria-hidden', 'true');
    filter.setAttribute('aria-keyshortcuts', '/');
    filterBox.append(workIcon('search'), filter, shortcut);
    const list = el('div', 'log-list');
    const aside = el('div', 'log-index');
    list.addEventListener('keydown', navigate);
    list.addEventListener('wheel', () => { follow = false; }, {passive:true});
    browser.append(filterBox, list);
    aside.append(modes, pick, browser);

    const pane = el('div', 'log-detail');
    const meta = el('div', 'log-meta');
    const tools = el('div', 'log-tools');
    const output = button('log-output', t('Model output'), () => switchBody('final'), 'output');
    const input = button('log-input', t('Model input'), () => switchBody('request'), 'input');
    const toggle = button('log-raw', t('Raw'), () => {
      follow = false;
      raw = !raw;
      renderBody();
    }, 'code');
    const find = button('log-find', t('Find in this view'), () => search(), 'search', true);
    const copy = el('div', 'log-copy');
    const tabs = el('div', 'log-tabs');
    tabs.append(input, output);
    tools.append(tabs, toggle, find, copy);
    const searchRow = el('div', 'log-search');
    const field = el('input');
    field.type = 'search';
    field.maxLength = 160;
    field.placeholder = t('Find in this view');
    field.setAttribute('aria-label', field.placeholder);
    field.autocomplete = 'off';
    field.spellcheck = false;
    const position = el('span', 'log-hits');
    position.setAttribute('role', 'status');
    const prev = button('log-prev', t('Previous match'), () => move(-1), 'send', true);
    const next = button('log-next', t('Next match'), () => move(1), 'send', true);
    const endFind = button('log-end-find', t('Close search'), () => { resetSearch(); find.focus(); }, 'close', true);
    searchRow.append(workIcon('search'), field, position, prev, next, endFind);
    searchRow.hidden = true;
    const note = el('div', 'log-note');
    const content = el('div', 'log-body');
    content.tabIndex = 0;
    content.setAttribute('role', 'region');
    content.setAttribute('aria-label', t('Log details'));
    content.addEventListener('pointerdown', () => { follow = false; });
    content.addEventListener('keydown', () => { follow = false; });
    pane.append(meta, tools, searchRow, content);
    // Reflow can move the active hit by hundreds of lines on rotation or
    // when maximizing the dialog. Do not disturb normal reading on resize.
    let lastWidth = 0;
    const resize = new ResizeObserver(() => {
      const width = content.clientWidth;
      if (width && width !== lastWidth && hits?.count) move(0);
      if (width) lastWidth = width;
    });
    resize.observe(content);
    const main = el('div', 'log-main');
    main.append(aside, pane);

    const foot = el('div', 'log-footer');
    const info = button('log-info', t('Log policy'), () => {
      info.setAttribute('aria-expanded', String(foot.classList.toggle('log-show-info')));
    }, 'shield');
    info.setAttribute('aria-expanded', 'false');
    info.setAttribute('aria-controls', 'logPolicy');
    const status = el('span');
    status.id = 'logPolicy';
    status.setAttribute('role', 'status');
    const pause = button('log-pause', '', togglePause);
    pause.hidden = true;
    const remove = button('log-remove', t('Clear model logs'), () => confirmClear(true), 'trash');
    const confirm = el('div', 'log-confirm');
    const cancel = button('log-cancel', t('Cancel'), () => confirmClear(false));
    const clear = button('log-clear', t('Confirm clear'), clearLogs);
    const confirmation = el('span', '', t('Delete saved model calls for this session? Messages and running tasks are unaffected.'));
    confirmation.id = 'logClearMessage';
    cancel.setAttribute('aria-describedby', confirmation.id);
    clear.setAttribute('aria-describedby', confirmation.id);
    confirm.append(workIcon('warning'), confirmation, cancel, clear);
    confirm.hidden = true;
    remove.title = t('Clear model logs');
    remove.setAttribute('aria-label', remove.title);
    foot.append(workIcon('shield'), status, info, pause, remove);
    dialog.append(header, main, foot, confirm);
    dialog.addEventListener('close', dispose);
    dialog.addEventListener('click', event => {
      if (event.target === dialog && event.clientX !== 0) {
        const rect = dialog.getBoundingClientRect();
        if (event.clientX < rect.left || event.clientX > rect.right || event.clientY < rect.top || event.clientY > rect.bottom) dispose();
      }
    });
    dialog.addEventListener('keydown', event => {
      // Keep conversation shortcuts and the global launcher behind the modal.
      event.stopPropagation();
      if (event.isComposing) return;
      const command = event.metaKey || event.ctrlKey;
      const key = event.key.toLowerCase();
      if ((key === '/' && !command && event.target.tagName !== 'INPUT' || command && key === 'k' ||
           pickerOpen() && command && key === 'f') && !filterBox.hidden && confirm.hidden) {
        event.preventDefault();
        if (narrow.matches) setPicker(true, false);
        filter.focus();
        filter.select();
        return;
      }
      if (event.key === 'Escape' && !confirm.hidden) {
        event.preventDefault();
        confirmClear(false);
        return;
      }
      if (event.key === 'Escape' && browser.contains(event.target) && filter.value) {
        event.preventDefault();
        filter.value = '';
        filter.dispatchEvent(new Event('input'));
        filter.focus();
        return;
      }
      if (pickerOpen()) {
        if (event.key === 'Escape') {
          event.preventDefault();
          setPicker(false);
        }
        return;
      }
      if (command && key === 'f' && displayed) {
        event.preventDefault();
        search();
      }
      if (event.key === 'Escape' && !searchRow.hidden) {
        event.preventDefault();
        endFind.click();
      }
    });
    document.body.append(dialog);
    narrow.addEventListener('change', updateWidth);
    updateWidth();
    dialog.showModal();
    dismiss.focus();
    refresh(true);

    function stamp(when) {
      const date = new Date(when);
      if (!when || !Number.isFinite(date.getTime())) return '';
      return clock.format(date);
    }
    function duration(ms) {
      return ms < 1000 ? ms + '\u00a0ms' : (ms/1000).toFixed(1) + '\u00a0s';
    }
    function limited(call) {
      return call.state === 'received' && ['max_tokens','refusal'].includes(call.stop_reason);
    }
    function callStatus(call) {
      if (limited(call)) return call.stop_reason === 'refusal' ? t('Model declined') : t('Output limit reached');
      return ({ received:t('Response received'), failed:t('Request failed'), interrupted:t('Interrupted'), retry:t('Retried') })[call.state] || t('Unknown');
    }
    function callLabel(call) {
      if (call.state !== 'received' || limited(call)) return callStatus(call);
      if (call.tool) return t('Tool request') + ' · ' + call.tool;
      return call.stop_reason === 'tool_use' ? t('Tool request') : t('Model reply');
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
    function pickerOpen() {
      return narrow.matches && pick.getAttribute('aria-expanded') === 'true';
    }
    function updateWidth() {
      const moveFocus = narrow.matches && browser.contains(document.activeElement);
      setPicker(false, false);
      if (moveFocus) pick.focus();
    }
    function setPicker(show, focus = true) {
      pick.hidden = !narrow.matches;
      pick.setAttribute('aria-expanded', String(show));
      browser.hidden = narrow.matches && !show;
      pane.hidden = show;
      dialog.classList.toggle('log-choosing', show);
      if (show) markSelected();
      if (focus && narrow.matches) {
        (show ? list.querySelector('[aria-current=true]') || filter : pick).focus({ preventScroll:true });
      }
    }
    function changeSection(which) {
      if (section === which || clear.disabled) return;
      if (!confirm.hidden) confirmClear(false);
      section = which;
      follow = false;
      filter.value = sections[which].filter || '';
      if (which === 'events') events = readEvents();
      drawIndex();
      choose(rows().find(item => item.id === sections[which].id) || rows()[0]);
    }
    function navigate(event) {
      if (event.altKey || event.metaKey || event.ctrlKey) return;
      const options = [...list.querySelectorAll('button')];
      const at = options.indexOf(event.target);
      if (at < 0) return;
      const to = new Map([['Home',0], ['End',options.length-1], ['ArrowDown',at+1], ['ArrowUp',at-1]]).get(event.key);
      if (to === undefined) return;
      event.preventDefault();
      const target = options[to];
      if (!target) return;
      target.focus();
      if (!pickerOpen()) target.click();
    }
    function drawIndex() {
      const models = section === 'calls';
      pressed(modelTab, models);
      pressed(eventsTab, !models);
      callCount.textContent = String(calls.length);
      const items = rows();
      filterBox.hidden = !items.length;
      filter.placeholder = models ? t('Filter by model, tool or status') : t('Filter session events');
      filter.setAttribute('aria-label', filter.placeholder);
      const term = filter.value.trim().toLowerCase();
      const focus = list.contains(document.activeElement) && document.activeElement.dataset.id;
      const multiple = models && items.some(r => r.model !== items[0].model);
      const fragment = document.createDocumentFragment();
      let refocus;
      items.forEach((item,i) => {
        const title = models ? callLabel(item) : item.title;
        const time = stamp(models ? item.started_at : item.time);
        const number = '#' + (items.length - i);
        if (term) {
          const match = models ? [title,number,time,item.model,item.provider,item.agent,item.tool,callStatus(item),
            item.stop_reason,item.state,item.http_status && 'HTTP ' + item.http_status] : [title, time, item.tool, item.notice, item.body];
          if (!match.some(value => value && String(value).toLowerCase().includes(term))) return;
        }
        const row = button('log-item', '', () => {
          follow = false;
          if (pickerOpen()) setPicker(false);
          if (selected !== item.id || !displayed) choose(item);
        });
        row.dataset.id = item.id;
        const icon = models ? (item.state !== 'received' || limited(item) ? 'warning' : item.tool ? 'terminal' : 'output') : item.icon;
        const symbol = el('span', 'log-icon');
        symbol.append(workIcon(icon));
        row.dataset.kind = icon;
        if (models) row.dataset.state = item.state;
        const heading = el('span', 'log-item-heading', title);
        const side = el('span', 'log-item-sub', models ? duration(item.duration_ms) : time.slice(-8));
        const excerpt = models ? [number, time, multiple && item.model].filter(Boolean).join('  ·  ') : item.preview || logPreview(item.body);
        row.append(symbol, heading, side, el('span', 'log-excerpt', excerpt));
        row.title = models ? [item.provider, item.model, item.http_status && 'HTTP ' + item.http_status, item.stop_reason].filter(Boolean).join(' · ') : time;
        fragment.append(row);
        if (focus === item.id) refocus = row;
      });
      if (!fragment.childElementCount) {
        const message = items.length ? t('No matches') : models ? t('No saved calls') : t('No events yet');
        const empty = el('div','log-empty',message);
        if (items.length) empty.append(button('log-reset-filter', t('Clear filter'), () => {
          filter.value = '';
          filter.dispatchEvent(new Event('input'));
          filter.focus();
        }));
        fragment.append(empty);
      }
      list.replaceChildren(fragment);
      markSelected(false);
      refocus?.focus({preventScroll:true});
      footer();
    }
    function savingStatus() {
      if (!recording) return t('Model logging is disabled on this service.');
      if (paused) return t('Model logging is paused for this session. Saved calls remain available.');
      return '';
    }
    function footer() {
      remove.hidden = !calls.length || section !== 'calls' || !!error;
      pause.hidden = !recording || !!error || (section !== 'calls' && !paused);
      foot.dataset.tone = error ? 'error' : paused || !recording ? 'paused' : '';
      info.hidden = section !== 'calls' || !!error || paused || !recording || !calls.length;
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
        if (pickerOpen()) setPicker(false, false);
        clearTimeout(timer);
        indexRequest?.abort();
      } else if (!error) scheduleRefresh();
      (show ? cancel : remove).focus();
    }
    async function clearLogs() {
      if (!alive() || clear.disabled || confirm.hidden) return;
      clear.disabled = cancel.disabled = eventsTab.disabled = true;
      try {
        const result = await api(base + '/clear', {method:'POST',body:{thread_id:thread}});
        if (!alive()) return;
        if (result?.cleared !== true) throw new Error();
        confirm.hidden = true;
        foot.hidden = false;
        calls = [];
        filter.value = '';
        sections.calls = {};
        detailKey = '';
        readings.clear();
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
        reload.focus();
      } finally {
        clear.disabled = cancel.disabled = eventsTab.disabled = false;
      }
    }

    function placeholder(message, item, {retry = false, pending = false} = {}) {
      detailKey = displayed = '';
      pane.classList.toggle('log-event-pane', section === 'events');
      if (pending) {
        // Keep the toolbar and query in place when stepping through calls.
        unmark();
        hits = null;
        position.textContent = '';
        copy.hidden = true;
        tabs.hidden = toggle.hidden = false;
        pressed(input, direction === 'request');
        pressed(output, direction === 'final');
        input.disabled = output.disabled = find.disabled = toggle.disabled = true;
        prev.disabled = next.disabled = true;
      } else resetSearch();
      const empty = el('div', 'log-empty');
      empty.append(workIcon(retry ? 'warning' : 'activity'), el('div', '', message));
      if (retry && item) empty.append(button('log-retry', t('Retry'), () => choose(item)));
      content.replaceChildren(empty);
      meta.replaceChildren();
      if (item) showMeta(item);
      tools.hidden = !pending;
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
        filterBox.hidden = remove.hidden = true;
        pick.disabled = true;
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
          const newest = first || !selected || (follow && !pickerOpen() && searchRow.hidden && content.scrollTop === 0 && !list.contains(document.activeElement));
          const target = !newest && items.find(item => item.id === selected) || items[0];
          drawIndex();
          if (first || target?.id !== selected || (manual && !displayed)) choose(target);
          else markSelected(false);
        }
        footer();
      } catch (err) {
        if (!alive() || controller.signal.aborted) return;
        error = err.status === 409 ? t('The session changed. Reopen it to see current logs.') : t('Model logs unavailable. Refresh or check the agent version.');
        if (first || err.status === 409 || err.status === 404 || err.status === 403 || err.status === 401) {
          calls = [];
          events = readEvents();
          section = events.length && err.status !== 409 ? 'events' : 'calls';
          filter.value = sections[section].filter || '';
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
    function markSelected(reveal = true) {
      let activeRow;
      for (const row of list.querySelectorAll('.log-item')) {
        const active = row.dataset.id === selected;
        row.setAttribute('aria-current', String(active));
        row.tabIndex = active ? 0 : -1;
        if (active) activeRow = row;
      }
      if (activeRow && reveal) activeRow.scrollIntoView({block:'nearest',inline:'nearest'});
      const firstRow = list.querySelector('.log-item');
      if (!activeRow && firstRow) firstRow.tabIndex = 0;
      const item = rows().find(row => row.id === selected);
      const models = section === 'calls';
      const short = item && (models ? callLabel(item) : item.title);
      pick.replaceChildren(workIcon('list'), el('span', '', short || (models ? t('No saved calls') : t('No events yet'))));
      if (item) pick.append(el('span', 'log-item-sub', [rows().length-rows().indexOf(item), rows().length].join(' / ')));
      pick.append(workIcon('next'));
      pick.disabled = !rows().length;
      if (pick.disabled && pickerOpen()) setPicker(false, false);
    }

    // Keep only UI state, never a second copy of the body or an offscreen DOM.
    function remember() {
      if (!detailKey) return;
      readings.set(detailKey, {
        offset:content.scrollTop, expanded:[...content.querySelectorAll('.log-group')].map(group => group.open),
        formatted:content.querySelector('.log-format')?.getAttribute('aria-pressed') === 'true',
      });
      detailKey = '';
    }
    async function choose(item) {
      remember();
      detailRequest?.abort();
      bodies = null;
      selected = sections[section].id = item?.id || '';
      markSelected();
      if (!item) {
        placeholder(error || (section === 'calls' ? savingStatus() || t('Requests and responses appear after a model call ends. Older conversations may only have session events.') : t('No events yet')));
        return;
      }
      if (section === 'events') {
        resetSearch();
        renderBody();
        return;
      }
      const controller = detailRequest = new AbortController();
      placeholder(t('Loading logs…'), item, {pending:true});
      try {
        const data = await api(path+'&view=final&call_id='+encodeURIComponent(item.id), {signal:controller.signal});
        if (!alive() || controller.signal.aborted) return;
        bodies = logCallBodies(data);
        renderBody();
      } catch (err) {
        if (!alive() || controller.signal.aborted) return;
        placeholder(err.status === 404 ? t('This call expired or was cleared. Refresh to update the list.') : t('Could not load this call. Try refreshing.'), item, {retry:err.status !== 404});
      }
    }

    function switchBody(which) {
      if (direction === which) return;
      follow = false;
      direction = which;
      renderBody();
    }
    function showMeta(item) {
      const model = section === 'calls';
      const title = el('div','log-model');
      const heading = el('strong','', model ? item.model || item.provider : item.title);
      heading.title = heading.textContent;
      title.append(heading);
      if (model && item.model && item.provider && item.model !== item.provider) title.append(el('span','log-provider',item.provider));
      const facts = el('div','log-facts');
      function fact(value, icon) {
        if (!value) return;
        const part = el('span','',value);
        if (icon) part.prepend(workIcon(icon));
        facts.append(part);
      }
      fact(stamp(model ? item.started_at : item.time));
      if (model) {
        const stateLabel = el('span', 'log-state', callStatus(item));
        stateLabel.dataset.state = limited(item) ? 'limited' : item.state;
        stateLabel.title = item.stop_reason || '';
        stateLabel.prepend(workIcon(stateLabel.dataset.state === 'received' ? 'passed' : 'warning'));
        title.append(stateLabel);
        if (item.agent) fact(item.agent);
        if (item.attempt > 1) fact(t('Attempt {n}',{n:item.attempt}));
        fact(duration(item.duration_ms), 'pending');
        if (item.http_status) fact('HTTP ' + item.http_status);
        const u = item.usage;
        if (u?.known) {
          const n = (u.input_tokens || 0) + (u.cache_read_tokens || 0) + (u.cache_write_tokens || 0);
          fact(t('{input} in · {output} out (tokens)', { input:n.toLocaleString(), output:(u.output_tokens || 0).toLocaleString() }));
        } else {
          fact(t('{input} sent · {output} received', {input: volume(item.request_bytes), output: volume(item.response_bytes)}));
        }
        // The wire capture can reach its byte cap long before the full
        // reply is assembled. The final text has its own independent limit.
        const request = direction === 'request';
        const truncated = request ? item.request_truncated : bodies && !bodies.final && item.response_truncated;
        const filtered = request ? item.request_filtered : item.response_filtered;
        const notices = [];
        if (truncated) notices.push(t('The capture limit was reached. Some data was omitted.'));
        if (filtered) notices.push(t('Private or unsupported fields were hidden.'));
        note.hidden = !notices.length;
        note.classList.toggle('log-truncated', !!truncated);
        note.title = notices.join(' ');
        note.replaceChildren(workIcon(truncated ? 'warning' : 'shield'), el('span','', [
          truncated && t('Truncated'), filtered && t('Some fields hidden'),
        ].filter(Boolean).join(' · ')));
        facts.append(note);
      }
      if (!model && item.tool) title.append(el('code', 'log-tool-name', item.tool));
      if (!model && item.notice) {
        const notice = el('span', item.icon === 'warning' ? 'log-hint log-caution' : 'log-hint', item.notice);
        title.append(notice);
      }
      meta.replaceChildren(title, facts);
      pane.classList.toggle('log-event-pane', !model);
    }

    function showGroups(parts, saved) {
      // Share one syntax-coloring budget across the entire context.
      const budget = {remaining:2200};
      const groups = logReadingGroups(parts).map(part => logGroup(part, budget));
      const bar = el('div', 'log-caption');
      const all = button('log-toggle-groups', '', () => {
        const open = !groups.some(g => g.open);
        for (const g of groups) g.open = open;
        update();
      });
      function update() {
        const next = groups.some(g => g.open) ? t('Collapse all') : t('Expand all');
        if (all.textContent !== next) all.textContent = next;
      }
      bar.append(el('span', '', t('Request context')), all);
      groups.forEach((group,i) => {
        if (saved?.expanded[i] !== undefined) group.open = saved.expanded[i];
        group.addEventListener('toggle', update);
      });
      update();
      content.append(bar, ...groups);
    }
    function showSource(source, saved) {
      const pre = el('pre', 'log-source log-search-text');
      const bar = el('div','log-caption');
      const json = indentedLogJSON(source);
      const type = direction === 'final' ? t('Final output') : /^\s*[{[]/.test(source) ? 'JSON' : t('Raw');
      bar.append(el('span','',type + '  ·  ' + volume(new Blob([source]).size)));
      let formatted = !!(json && saved?.formatted);
      const format = button('log-format', t('Indent JSON'), () => {
        formatted = !formatted;
        paint();
        content.scrollTop = 0;
        if (!searchRow.hidden) updateSearch();
      });
      if (json && json !== source) bar.append(format);
      function paint() {
        pressed(format, formatted);
        if (direction === 'final' && !json) {
          pre.textContent = source;
          return;
        }
        pre.replaceChildren();
        logCode(pre, formatted ? json : source);
      }
      paint();
      content.append(bar, pre);
    }
    function renderBody() {
      const item = rows().find(row => row.id === selected);
      const model = section === 'calls';
      if (!item || (model && !bodies)) return;
      remember();
      unmark();
      content.replaceChildren();
      tools.hidden = false;
      input.disabled = output.disabled = false;
      const request = direction === 'request';
      tabs.hidden = toggle.hidden = !model;
      pressed(input, request);
      pressed(output, !request);
      showMeta(item);
      displayed = model ? bodies[direction] : item.body;
      const available = !!displayed && displayed !== '[redacted]';
      const parts = model && request && !raw && available ? logInputSections(displayed) : [];
      const sourceOnly = request && !raw && !parts.length;
      const showRaw = model && available && (raw || sourceOnly);
      pressed(toggle, showRaw);
      toggle.disabled = !available || sourceOnly;
      const label = model && (request || showRaw) ? t('Copy raw text') : t('Copy');
      const copyAction = copyButton(() => displayed, label, label, true);
      copyAction.title = label;
      copy.replaceChildren(copyAction);
      copy.hidden = !available;
      find.disabled = copy.hidden;
      if (copy.hidden) resetSearch();
      detailKey = JSON.stringify([section, selected, model && direction, showRaw]);
      const saved = readings.get(detailKey);
      if (!displayed) {
        const empty = el('div','log-empty',request && model ? t('No request body captured') : t('No complete output was recorded for this call.'));
        if (model && bodies[request ? 'final' : 'request']) {
          empty.append(button('log-other', request ? t('View model output') : t('View model input'), () => {
            (request ? output : input).click();
            (request ? output : input).focus();
          }));
        }
        content.append(empty);
      } else if (displayed === '[redacted]') {
        content.append(el('div','log-empty',t('Body withheld')));
      } else if (!model && item.blocks?.length) {
        for (const block of item.blocks) {
          const command = logCommand(block.tool, block.text);
          content.append(logPartBlock(command || block.text, block.label, true));
        }
      } else if (showRaw) {
        showSource(displayed, saved);
      } else if (model && request) {
        showGroups(parts, saved);
      } else {
        const tool = model && logOutputTool(item.tool, displayed);
        if (tool) {
          if (tool.lead) content.append(logProse(tool.lead));
          content.append(logPartBlock(logCommand(tool.tool, tool.content) || tool.content, t('Tool request') + ' · ' + tool.tool, true));
        } else if (model ? item.tool : item.icon !== 'output') {
          content.append(el('pre','log-readable log-plain log-search-text', displayed));
        } else {
          content.append(logProse(displayed));
        }
      }
      content.scrollTop = saved?.offset || 0;
      if (!searchRow.hidden) updateSearch();
    }

    function unmark() {
      globalThis.CSS?.highlights?.delete(logHighlight);
      for (const mark of content.querySelectorAll('mark')) {
        const parent = mark.parentElement;
        mark.replaceWith(mark.textContent);
        parent.normalize();
      }
    }
    function resetSearch() {
      searchRow.hidden = true;
      pressed(find, false);
      field.value = '';
      unmark();
      hits = null;
    }
    function search() {
      if (find.disabled || !displayed) return;
      follow = false;
      if (searchRow.hidden) {
        searchRow.hidden = false;
        pressed(find, true);
        updateSearch();
      }
      field.focus();
      field.select();
    }
    function move(by) {
      unmark();
      const total = hits?.count || 0;
      prev.disabled = next.disabled = total < 2;
      if (!total) {
        position.textContent = field.value ? t('No matches') : '';
        return;
      }
      hit = (hit + total + by) % total;
      hits.reveal(hit);
      position.textContent = (hit + 1) + ' / ' + total;
    }
    function updateSearch() {
      unmark();
      hits = logMatches(content, field.value);
      hit = 0;
      move(0);
    }
    field.addEventListener('input', updateSearch);
    field.addEventListener('keydown', event => {
      if (event.key === 'Enter' && !event.isComposing) {
        event.preventDefault();
        move(event.shiftKey ? -1 : 1);
      }
    });
  }
}
