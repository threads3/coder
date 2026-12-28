'use strict';

// A closed list of presentation and input choices. No prompt text, server
// options, permission grants or credentials belong to the preferences store.
function createConsolePreferences(host, team) {
  const choices = {
    theme: team ? ['system', 'dark', 'light'] : ['dark', 'light', 'system'],
    language: ['auto', 'zh-CN', 'en'],
    textSize: ['standard', 'small', 'large'],
    wide: ['off', 'on'],
    sendKey: ['enter', 'modifier'],
    capture: ['on', 'off'],
    streaming: ['on', 'off'],
    activity: ['off', 'on'],
    timestamps: ['on', 'off'],
    examples: ['on', 'off'],
    templates: ['on', 'off'],
    cloud: ['on', 'off'],
    models: ['on', 'off'],
    question: ['on', 'off'],
    sidebar: ['expanded', 'collapsed'],
  };
  const names = Object.keys(choices);
  const values = Object.create(null);
  const profile = 'coder-team-ui';
  let suffix = '';
  // This hint only selects the language for static markup before sign-in
  // resolves. The session response is authoritative before any edits.
  if (team) {
    try { suffix = ':' + (host.sessionStorage.getItem(profile) || 'guest'); }
    catch (_) { suffix = ':guest'; }
  }
  const key = name => 'coder-console-' + name + suffix;
  function read(name) {
    let value;
    try { value = host.localStorage.getItem(key(name)); } catch (_) {}
    values[name] = choices[name].includes(value) ? value : choices[name][0];
  }
  names.forEach(read);
  return {
    get: name => values[name],
    enabled: name => values[name] === 'on',
    default: name => choices[name][0],
    key,
    account(id) {
      if (!team) return;
      suffix = ':' + id;
      host.sessionStorage.setItem(profile, id);
      names.forEach(read);
    },
    save(changes) {
      const fields = Object.keys(changes);
      if (!fields.every(name => Object.hasOwn(choices, name) && choices[name].includes(changes[name]))) return false;
      const previous = new Map();
      try {
        const storage = host.localStorage;
        for (const name of fields) {
          const k = key(name);
          const old = storage.getItem(k);
          const next = changes[name] === choices[name][0] ? null : changes[name];
          if (old === next) continue;
          if (next === null) storage.removeItem(k);
          else storage.setItem(k, next);
          previous.set(k, old);
        }
      } catch (_) {
        // A section reset touches several legacy keys. Restore the original
        // values on failure and reflect what actually survived in the store.
        for (const [k, value] of previous) {
          try {
            if (value === null) host.localStorage.removeItem(k);
            else host.localStorage.setItem(k, value);
          } catch (_) {}
        }
        fields.forEach(read);
        return false;
      }
      Object.assign(values, changes);
      return true;
    },
    sync(storageKey) {
      const changed = [];
      for (const name of names) {
        if (storageKey !== null && key(name) !== storageKey) continue;
        const previous = values[name];
        read(name);
        if (previous !== values[name]) changed.push(name);
      }
      return changed;
    },
  };
}

const consolePrefs = createConsolePreferences(window, document.body.dataset.team === 'true');

function sendsMessage(event, mode = consolePrefs.get('sendKey')) {
  return event.key === 'Enter' && !event.shiftKey && !event.altKey && !event.defaultPrevented &&
    !event.isComposing && event.keyCode !== 229 && (mode === 'enter' || !!event.ctrlKey || !!event.metaKey);
}

function sendShortcut() {
  if (consolePrefs.get('sendKey') === 'enter') return 'Enter';
  return /Mac|iPhone|iPad/.test(navigator.platform) ? '⌘ Enter' : 'Ctrl+Enter';
}

function sendShortcutHint() {
  return consolePrefs.get('sendKey') === 'enter'
    ? t('Enter sends · Shift+Enter inserts a newline')
    : t('{key} sends · Enter inserts a newline', { key:sendShortcut() });
}

// Install after sign-in so team roles and available management surfaces are
// already known. Only presentation defaults live here; existing dialogs still
// own approval, provider, account and device changes.
function installSettings() {
  const dialog = $('settingsDialog');
  const opener = $('openSettings');
  const tabs = $('settingsTabs');
  const content = $('settingsContent');
  const message = $('settingsStatus');
  const reset = $('settingsReset');
  const confirmBox = $('settingsConfirm');
  const mobile = matchMedia('(max-width: 650px)');
  const system = matchMedia('(prefers-color-scheme: light)');
  const mac = /Mac|iPhone|iPad/.test(navigator.platform);
  const canWrite = !teamMode || browserLogin.canCreate();
  const hasHosts = !teamMode && !forwardedConsole;
  const sections = new Map();
  const controls = new Map();
  const searchable = [];
  let active;
  let alertTimer;
  let returnFocus;
  const storageNote = teamMode ? t('Saved in this browser for your account') : t('Saved in this browser');
  // Match quick search. The shortcut is announced via aria-keyshortcuts.
  opener.querySelector('kbd').dataset.key = mac ? '⌘ ,' : 'Ctrl ,';

  function section(id, title, icon, shortTitle = title) {
    const tab = el('button', 'ghost');
    tab.type = 'button';
    tab.id = 'settingsTab-' + id;
    tab.setAttribute('role', 'tab');
    tab.append(workIcon(icon), el('span', 'settings-tab-title', title), el('span', 'settings-tab-short', shortTitle));
    tab.onclick = () => select(id);
    tabs.append(tab);
    const panel = el('section', 'settings-section');
    panel.id = 'settingsPanel-' + id;
    panel.setAttribute('role', 'tabpanel');
    panel.setAttribute('aria-labelledby', tab.id);
    tab.setAttribute('aria-controls', panel.id);
    panel.append(el('h3', '', title));
    content.append(panel);
    const item = {id, title, tab, panel, keys:[]};
    sections.set(id, item);
    return item;
  }
  function row(section, name, title, description, control) {
    const isSwitch = control.type === 'checkbox';
    const item = el(isSwitch ? 'label' : 'div', 'settings-row');
    if (isSwitch) item.classList.add('settings-toggle');
    const copy = el('span', 'settings-copy');
    const heading = el('span', '', title);
    heading.id = 'settingsLabel-' + name;
    copy.append(heading);
    control.setAttribute('aria-labelledby', heading.id);
    if (description) {
      const help = el('span', 'settings-description', description);
      help.id = 'settingsHelp-' + name;
      copy.append(help);
      control.setAttribute('aria-describedby', help.id);
    }
    item.append(copy, control);
    section.panel.append(item);
    section.keys.push(name);
    searchable.push({section, title, control});
    return item;
  }
  function toggle(section, name, title, description) {
    const input = el('input', 'settings-switch');
    input.type = 'checkbox';
    input.id = 'settings-' + name;
    input.setAttribute('role', 'switch');
    input.onchange = () => commit({[name]:input.checked ? 'on' : 'off'});
    controls.set(name, () => { input.checked = consolePrefs.enabled(name); });
    row(section, name, title, description, input);
  }
  function choice(section, name, title, description, options) {
    const group = el('div', 'settings-choices');
    group.setAttribute('role', 'radiogroup');
    for (const [value, label] of Object.entries(options)) {
      const option = el('label');
      const input = el('input');
      input.type = 'radio';
      input.name = 'settings-' + name;
      input.value = value;
      input.onchange = () => { if (input.checked) commit({[name]:value}); };
      option.append(input);
      if (name === 'theme') {
        const preview = el('span', 'settings-theme-preview ' + value);
        preview.setAttribute('aria-hidden', 'true');
        preview.append(el('i'), el('i'));
        option.append(preview);
      }
      option.append(el('span', 'settings-option', label));
      group.append(option);
    }
    controls.set(name, () => {
      for (const field of group.querySelectorAll('input')) field.checked = field.value === consolePrefs.get(name);
    });
    const item = row(section, name, title, description, group);
    if (name === 'theme') item.classList.add('settings-theme');
  }
  function destination(section, name, icon, title, detail, open) {
    const button = el('button', 'settings-destination ghost');
    button.type = 'button';
    button.id = 'settings-' + name;
    const text = el('span', 'settings-copy');
    text.append(el('span', '', title), el('span', 'settings-description', detail));
    button.append(workIcon(icon), text, workIcon('next'));
    button.onclick = () => { dialog.close(); open(); };
    section.panel.append(button);
  }

  const appearance = section('appearance', t('Appearance'), 'page');
  choice(appearance, 'theme', t('Theme'), '', {light:t('Light'), dark:t('Dark'), system:t('System')});
  const language = el('select');
  language.id = 'settings-language';
  language.append(new Option(t('Browser default'), 'auto'), new Option('简体中文', 'zh-CN'), new Option('English', 'en'));
  language.onchange = () => commit({language:language.value});
  row(appearance, 'language', t('Interface language'), t('Changing the language reloads this page.'), language);
  const applyLanguage = el('button', 'ghost settings-apply', t('Reload to apply'));
  applyLanguage.type = 'button';
  applyLanguage.onclick = () => {
    if (window.coderI18n.allowChange(language.value)) location.reload();
  };
  $('settingsHelp-language').after(applyLanguage);
  controls.set('language', () => {
    language.value = consolePrefs.get('language');
    const pending = window.coderI18n.resolve(language.value) !== document.documentElement.lang;
    const temporary = !teamMode && !state.desktop && !browserLogin.remembered();
    const note = pending ? t('Language changed in another tab.') : t('Changing the language reloads this page.');
    $('settingsHelp-language').textContent = note + (temporary ? ' ' + t('Reloading this window requires signing in again.') : '');
    applyLanguage.hidden = !pending;
  });
  choice(appearance, 'textSize', t('Message text size'), t('Preview how a reply will look.'), {
    small:t('Small'), standard:t('Standard'), large:t('Large'),
  });
  toggle(appearance, 'wide', t('Wide conversations'), t('Give replies and tables more space on wide screens.'));

  const chat = section('conversation', t('Conversation'), 'conversation', t('Chat'));
  if (canWrite) {
    choice(chat, 'sendKey', t('Send with'), t('Applies to new tasks and follow-ups.'), {
      enter:'Enter', modifier:mac ? '⌘ Enter' : 'Ctrl+Enter',
    });
    toggle(chat, 'capture', t('Type to compose'), t('Start typing in a conversation to focus the message box.'));
  }
  toggle(chat, 'streaming', t('Show replies as they arrive'), t('Turn off to show only the final reply. Task progress stays visible.'));
  toggle(chat, 'activity', t('Expand task activity'), t('Show the list of steps. Individual inputs and outputs stay collapsed.'));
  toggle(chat, 'timestamps', t('Message timestamps'), t('Show the time beside each sender.'));

  if (canWrite) {
    const features = section('features', t('Shortcuts'), 'tiles');
    features.panel.append(el('p', 'settings-intro', t('Hiding a shortcut does not change access or stop running tasks.')));
    toggle(features, 'examples', t('Home examples'), t('Show suggested tasks below the new task box.'));
    toggle(features, 'templates', t('Task templates'), t('Show in the sidebar. Templates are also available in Quick search.'));
    if (hasHosts) toggle(features, 'cloud', t('Cloud hosts'), t('Show the host manager in the sidebar.'));
    if (!teamMode) toggle(features, 'models', t('Default model'), t('Show the current model in the sidebar.'));
    toggle(features, 'question', t('Ask only'), t('Show the separate question button in conversations.'));
  }

  const services = section('services', teamMode ? t('Team and account') : t('Services and access'), 'shield',
    teamMode ? t('My account') : t('Services'));
  if (teamMode) {
    destination(services, 'account', 'account', t('My account'), t('View your role and manage sign-in.'), () => browserLogin.settings());
    if (document.body.dataset.teamRole === 'admin') {
      destination(services, 'members', 'members', t('Members'), t('Invite people and manage their roles.'), () => browserLogin.settings('members'));
      destination(services, 'events', 'activity', t('Activity log'), t('Check recent sign-ins and team changes.'), () => browserLogin.settings('events'));
    }
    services.panel.append(el('p', 'settings-intro', t('The server operator manages the team model and available projects.')));
  } else {
    destination(services, 'manageModels', 'layers', t('Model settings'), t('Choose a default model and configure providers.'), () => setView('models'));
    if (hasHosts) destination(services, 'manageCloud', 'server', t('Cloud hosts'), t('Manage connections to your own hosts.'), () => document.querySelector('[data-cloud-open]').click());
    if (browserLogin.hasDevices()) {
      destination(services, 'security', 'shield', t('Security and permissions'), t('Review browser access and saved task permissions.'), browserLogin.settings);
    }
  }

  function status(error = false, saved = false) {
    clearTimeout(alertTimer);
    message.classList.toggle('error', error);
    message.replaceChildren(workIcon(error ? 'warning' : saved ? 'passed' : 'laptop'),
      el('span', '', error ? t('Unable to save preferences. Check your browser storage.') : saved ? t('Preferences saved') : storageNote));
    if (saved) alertTimer = setTimeout(() => status(), 2000);
  }
  function confirming(yes) {
    confirmBox.hidden = !yes;
    message.hidden = yes || !active.keys.length;
    reset.hidden = yes || !active.keys.length;
    if (yes) $('settingsCancel').focus();
  }
  function select(id) {
    active = sections.get(id);
    for (const item of sections.values()) {
      item.tab.setAttribute('aria-selected', String(item === active));
      item.tab.tabIndex = item === active ? 0 : -1;
      item.panel.hidden = item !== active;
    }
    confirming(false);
    status();
    content.scrollTop = 0;
    active.tab.scrollIntoView({block:'nearest', inline:'nearest'});
  }

  function update(keys) {
    for (const name of keys) {
      controls.get(name)?.();
      if (name === 'theme') applyTheme(consolePrefs.get(name));
      if (name === 'sidebar') applySidebarState(consolePrefs.get(name) === 'collapsed');
      if (name === 'textSize') document.documentElement.dataset.textSize = consolePrefs.get(name);
      if (name === 'sendKey') {
        $('quickSubmit').title = $('quickPrompt').title = sendShortcutHint();
        for (const control of [$('quickSubmit'), $('revisionSubmit')]) {
          control.setAttribute('aria-keyshortcuts', consolePrefs.get(name) === 'modifier' ? 'Control+Enter Meta+Enter' : 'Enter');
        }
        if (state.selectedDetail) updateRevisionControls();
      }
      if (name === 'wide') document.body.classList.toggle('pref-wide', consolePrefs.enabled(name));
      if (['timestamps','examples','templates','cloud','models','question','streaming'].includes(name)) {
        document.body.classList.toggle('pref-hide-' + name, !consolePrefs.enabled(name));
      }
      if (name === 'activity') {
        // An explicit new default replaces previous group choices, never the
        // state of individual diagnostic records or approval controls.
        for (const key of state.toolDisclosure.keys()) if (key.includes(':activity:')) state.toolDisclosure.delete(key);
        for (const group of $('transcriptList').querySelectorAll('.transcript-activity-group')) group.open = consolePrefs.enabled(name);
      }
      if (name === 'streaming' && state.transcriptStream?.reply?.preview) {
        renderLiveReply(state.transcripts.get(state.selected));
        updateRunHeadline(state.runs.get(state.selected) || {items:[]});
      }
    }
    if (state.selected) {
      updateMobileComposerInset();
      updateScrollToBottomButton();
    }
  }

  function commit(changes) {
    const keys = Object.keys(changes);
    if (changes.language && !window.coderI18n.allowChange(changes.language)) {
      controls.get('language')();
      return;
    }
    const reload = changes.language && window.coderI18n.resolve(changes.language) !== document.documentElement.lang;
    // Do not claim a save if the browser denies storage or runs out of space.
    const before = keys.map(name => consolePrefs.get(name));
    const ok = consolePrefs.save(changes);
    update(keys.filter((name, index) => before[index] !== consolePrefs.get(name)));
    if (!ok) for (const name of keys) controls.get(name)?.();
    if (reload && ok) return location.reload();
    status(!ok, ok);
    if (!ok && !dialog.open) setMessage(t('Unable to save preferences. Check your browser storage.'));
  }

  function open(match) {
    if (!state.token || document.querySelector('dialog[open], [aria-modal=true]:not(.hidden):not(#navigation)')) return;
    showNavigation(false);
    closeQuickPanels();
    returnFocus = document.activeElement;
    controls.get('language')();
    dialog.showModal();
    select(match?.section.id || 'appearance');
    const field = match?.control;
    const target = field?.querySelector('input:checked') || field || active.tab;
    target.focus({preventScroll:true});
    if (field) target.scrollIntoView({block:'nearest'});
  }
  opener.onclick = () => open();
  $('settingsClose').onclick = () => dialog.close();
  reset.onclick = () => confirming(true);
  $('settingsCancel').onclick = () => { confirming(false); reset.focus(); };
  $('settingsRestore').onclick = () => {
    confirming(false);
    reset.focus();
    commit(Object.fromEntries(active.keys.map(name => [name, consolePrefs.default(name)])));
  };
  dialog.addEventListener('cancel', event => {
    if (!confirmBox.hidden) {
      event.preventDefault();
      $('settingsCancel').click();
    }
  });
  dialog.addEventListener('close', () => {
    clearTimeout(alertTimer);
    if (state.token && document.activeElement === document.body && !document.querySelector('dialog[open]')) {
      (returnFocus?.isConnected && returnFocus.offsetWidth ? returnFocus : phoneLayout.matches ? $('openNavigation') : opener).focus({preventScroll:true});
    }
  });
  dialog.addEventListener('click', event => {
    if (event.target !== dialog) return;
    const r = dialog.getBoundingClientRect();
    if (event.clientX < r.left || event.clientX > r.right || event.clientY < r.top || event.clientY > r.bottom) dialog.close();
  });
  const orientation = () => tabs.setAttribute('aria-orientation', mobile.matches ? 'horizontal' : 'vertical');
  orientation();
  mobile.addEventListener('change', orientation);
  tabs.addEventListener('keydown', event => {
    if (event.altKey || event.metaKey || event.ctrlKey || event.isComposing) return;
    const all = [...sections.keys()];
    const index = [...tabs.children].indexOf(active.tab);
    const next = {ArrowDown:index+1, ArrowRight:index+1, ArrowUp:index-1, ArrowLeft:index-1, Home:0, End:all.length-1}[event.key];
    if (typeof next !== 'number') return;
    event.preventDefault();
    select(all[(next + all.length) % all.length]);
    active.tab.focus();
  });
  document.addEventListener('keydown', event => {
    if (!state.token || event.defaultPrevented || event.isComposing || event.altKey || event.shiftKey ||
        !(event.metaKey || event.ctrlKey) || event.key !== ',' || document.querySelector('dialog[open]')) return;
    event.preventDefault();
    if (!event.repeat) open();
  });
  $('themeToggle').onclick = () => commit({theme:document.documentElement.dataset.theme === 'light' ? 'dark' : 'light'});
  $('sidebarCollapseToggle').onclick = () => commit({sidebar:consolePrefs.get('sidebar') === 'collapsed' ? 'expanded' : 'collapsed'});
  system.addEventListener('change', () => {
    if (consolePrefs.get('theme') === 'system') applyTheme('system');
  });
  window.addEventListener('storage', event => {
    // Never reload a tab with work in progress in response to another tab.
    const keys = consolePrefs.sync(event.key);
    if (keys.length) update(keys);
  });
  update([...controls.keys(), 'sidebar']);
  // Index only labels the current role can actually configure. Jump to the
  // control without activating it or widening the empty launcher list.
  return function findSetting(query) {
    if (query.length < 2) return;
    const match = searchable.find(entry => entry.title.toLowerCase().includes(query));
    if (match) return {detail:match.section.title + ' · ' + match.title, open:() => open(match)};
  };
}
