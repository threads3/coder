'use strict';

// A closed list of presentation and input choices. No prompt text, server
// options, permission grants or credentials belong to the preferences store.
function createConsolePreferences(host, team) {
  const mounted = typeof mountedSpaceID === 'string' && !!mountedSpaceID;
  const choices = {
    theme: team && !mounted ? ['system', 'dark', 'light'] : ['dark', 'light', 'system'],
    language: ['auto', 'zh-CN', 'en'],
    textSize: ['standard', 'small', 'large'],
    wide: ['off', 'on'],
    sendKey: ['enter', 'modifier', 'smart'],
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
  const profile = typeof spaceStorageKey === 'function' ? spaceStorageKey('coder-team-ui', mountedSpaceID) : 'coder-team-ui';
  let suffix = '';
  // This hint only selects the language for static markup before sign-in
  // resolves. The session response is authoritative before any edits.
  if (team) {
    try { suffix = ':' + (host.sessionStorage.getItem(profile) || 'guest'); }
    catch (_) { suffix = ':guest'; }
  }
  const key = name => {
    const base = 'coder-console-' + name + suffix;
    if (typeof spaceStorageKey !== 'function') return base;
    // Present one account consistently. Its task instructions and input
    // defaults remain private to the space where they were configured.
    return name === 'theme' || name === 'language' ? spaceStorageKey(base, mountedSpaceID) : spaceStorageKey(base);
  };
  function read(name) {
    let value;
    try {
      value = host.localStorage.getItem(key(name));
      // Inherit only the device's presentation on first use. Accounts
      // can override it without writing into the operator's preferences.
      if (mounted && !value && (name === 'theme' || name === 'language')) {
        value = host.localStorage.getItem('coder-console-' + name);
      }
    } catch (_) {}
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
          const next = changes[name] === choices[name][0] && !(mounted && (name === 'theme' || name === 'language')) ? null : changes[name];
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
  if (event.key !== 'Enter' || event.shiftKey || event.altKey || event.defaultPrevented ||
      event.isComposing || event.keyCode === 229) return false;
  if (event.ctrlKey || event.metaKey || mode === 'enter') return true;
  return mode === 'smart' && !/[\r\n]/.test(event.currentTarget.value);
}

function modifierShortcut() {
  return /Mac|iPhone|iPad/.test(navigator.platform) ? '⌘ Enter' : 'Ctrl+Enter';
}

function sendShortcut(input) {
  const mode = consolePrefs.get('sendKey');
  const multiline = input.value.includes('\n');
  return mode === 'enter' || (mode === 'smart' && !multiline) ? 'Enter' : modifierShortcut();
}

function sendShortcutHint(input) {
  return sendShortcut(input) === 'Enter'
    ? t('Enter sends · Shift+Enter inserts a newline')
    : t('{key} sends · Enter inserts a newline', {key:modifierShortcut()});
}

function updateSendShortcut(input, submit, hint = '') {
  const keys = sendShortcut(input) === 'Enter' ? 'Enter' : 'Control+Enter Meta+Enter';
  const title = hint || sendShortcutHint(input);
  if (submit.getAttribute('aria-keyshortcuts') !== keys) submit.setAttribute('aria-keyshortcuts', keys);
  if (input.title !== title) input.title = title;
  if (submit.id === 'quickSubmit' && submit.title !== title) submit.title = title;
}

function matchSettings(entries, query) {
  const phrase = query.trim().toLowerCase();
  const terms = phrase.split(/\s+/);
  const matches = entries.filter(item => terms.every(term => item.search.includes(term)));
  if (!phrase) return matches;
  function priority(item) {
    const title = item.title.toLowerCase();
    if (title === phrase) return 0;
    if (title.startsWith(phrase)) return 1;
    if (title.includes(phrase)) return 2;
    return 3;
  }
  return matches.sort((a, b) => priority(a) - priority(b));
}

// Report only the service defaults. Task selections and trusted-project
// permissions are resolved separately by the intake form.
function showSettingsDefaults(info) {
  const summary = $('settingsDefaults');
  if (!summary) return;
  const model = $('settingsDefaultModel');
  const permissions = $('settingsDefaultApproval');
  const name = info?.model_setup_required ? t('Model unavailable') : info?.default_model || t('Not reported');
  const mode = info?.default_approval_mode;
  const approval = ['ask','auto','plan','yolo'].includes(mode) ? approvalModeLabel(mode) : t('Not reported');
  if (model.textContent !== name) model.textContent = name;
  if (permissions.textContent !== approval) permissions.textContent = approval;
  permissions.classList.toggle('high-access', mode === 'yolo');
}

// Install after sign-in so team roles and available management surfaces are
// known. Existing dialogs still own approval, provider and account changes.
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
  const search = $('settingsSearch');
  const clear = $('settingsClear');
  const modified = $('settingsChanged');
  const matches = $('settingsMatches');
  const results = $('settingsResults');
  const profileKey = forwardedConsole ? null : consolePrefs.key('personalization-v1');
  const profile = canWrite ? createTaskProfile(window, profileKey) : null;
  const storeFor = name => profile?.has(name) ? profile : consolePrefs;
  let instructionEditor;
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
    tab.title = title;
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
    const item = {id, title, icon, tab, panel, keys:[]};
    sections.set(id, item);
    return item;
  }
  function register(section, name, title, detail, control, labels) {
    const words = [title, detail, section.title, ...(labels || [])];
    const entry = {section, name, title, control, search:words.join(' ').toLowerCase()};
    searchable.push(entry);
    return entry;
  }
  function row(section, name, title, description, control, labels) {
    const isSwitch = control.type === 'checkbox';
    const item = el('div', 'settings-row');
    if (isSwitch) item.classList.add('settings-toggle');
    const copy = el('div', 'settings-copy');
    const line = el('div', 'settings-label');
    const heading = el(control.id ? 'label' : 'span', '', title);
    heading.id = 'settingsLabel-' + name;
    if (control.id) heading.htmlFor = control.id;
    const undo = el('button', 'ghost settings-undo');
    undo.type = 'button';
    undo.id = 'settingsUndo-' + name;
    undo.title = t('Reset {name}', {name:title});
    undo.setAttribute('aria-label', undo.title);
    undo.append(workIcon('undo'));
    line.append(heading, undo);
    copy.append(line);
    control.setAttribute('aria-labelledby', heading.id);
    if (description) {
      const help = el('span', 'settings-description', description);
      help.id = 'settingsHelp-' + name;
      copy.append(help);
      control.setAttribute('aria-describedby', help.id);
    }
    if (isSwitch) item.onclick = event => {
      if (!event.target.closest('input, label, button')) control.click();
    };
    item.append(copy, control);
    section.panel.append(item);
    section.keys.push(name);
    const entry = register(section, name, title, description, control, labels);
    entry.undo = undo;
    undo.onclick = () => {
      const apply = () => {
        if (!commit({[name]:storeFor(name).default(name)})) return;
        if (name === 'instructions') instructionEditor.discard();
        focusField(entry);
      };
      if (name !== 'instructions') return apply();
      const question = instructionEditor.dirty()
        ? t('Clear saved instructions and discard unsaved changes?') : t('Remove your saved instructions?');
      confirmAction(question, t('Remove'), apply, undo);
    };
    return item;
  }
  function toggle(section, name, title, description) {
    const input = el('input', 'settings-switch');
    input.type = 'checkbox';
    input.id = 'settings-' + name;
    input.setAttribute('role', 'switch');
    input.onchange = () => commit({[name]:input.checked ? 'on' : 'off'});
    controls.set(name, () => { input.checked = storeFor(name).get(name) === 'on'; });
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
      for (const field of group.querySelectorAll('input')) field.checked = field.value === storeFor(name).get(name);
    });
    const item = row(section, name, title, description, group, Object.values(options));
    if (name === 'theme') item.classList.add('settings-theme');
  }
  function destination(section, name, icon, title, detail, open) {
    const button = el('button', 'settings-destination ghost');
    button.type = 'button';
    button.id = 'settings-' + name;
    const text = el('span', 'settings-copy');
    text.append(el('span', '', title), el('span', 'settings-description', detail));
    button.append(workIcon(icon), text, workIcon('next'));
    button.onclick = () => leave(() => { dialog.close(); open(); });
    register(section, name, title, detail, button);
    section.panel.append(button);
  }

  const appearance = section('appearance', t('Appearance'), 'page', t('Look'));
  choice(appearance, 'theme', t('Theme'), '', {light:t('Light'), dark:t('Dark'), system:t('System')});
  const language = el('select');
  language.id = 'settings-language';
  language.append(new Option(t('Browser default'), 'auto'), new Option('简体中文', 'zh-CN'), new Option('English', 'en'));
  language.onchange = () => commit({language:language.value});
  row(appearance, 'language', t('Interface language'), t('Changing the language reloads this page.'), language,
    [...language.options].map(option => option.text));
  const applyLanguage = el('button', 'ghost settings-apply', t('Reload to apply'));
  applyLanguage.type = 'button';
  applyLanguage.onclick = () => leave(() => {
    if (window.coderI18n.allowChange(language.value)) location.reload();
  });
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
      enter:'Enter', smart:t('Smart'), modifier:modifierShortcut(),
    });
    toggle(chat, 'capture', t('Type to compose'), t('Start typing in a conversation to focus the message box.'));
  }
  toggle(chat, 'streaming', t('Show replies as they arrive'), t('Turn off to show only the final reply. Task progress stays visible.'));
  toggle(chat, 'activity', t('Expand task activity'), t('Show the list of steps. Individual inputs and outputs stay collapsed.'));
  toggle(chat, 'timestamps', t('Message timestamps'), t('Show the time beside each sender.'));

  if (canWrite) {
    const personal = section('personal', t('Personalization'), 'tune', t('Style'));
    personal.panel.append(el('p', 'settings-intro', t('Preview or skip these preferences on a new task. Existing conversations keep their own instructions.')));
    choice(personal, 'replyLanguage', t('Reply language'), t('Independent of the interface language.'), {
      auto:t('Match task'), 'zh-CN':'简体中文', en:'English',
    });
    choice(personal, 'replyDetail', t('Reply detail'), '', {
      auto:t('Adaptive'), concise:t('Concise'), detailed:t('Detailed'),
    });
    const note = el('textarea');
    note.id = 'settings-instructions';
    note.rows = 3;
    note.dir = 'auto';
    note.spellcheck = false;
    note.autocomplete = 'off';
    note.maxLength = instructionLimit;
    note.placeholder = t('For example, when editing code, list changed files and how you tested them.');
    const editor = row(personal, 'instructions', t('Custom instructions'),
      t('Included text becomes part of the first message and may appear in logs. Keep secrets out.'), note);
    editor.classList.add('settings-editor');
    instructionEditor = installInstructionEditor(note, editor, profile, commit, confirmAction);
    controls.set('instructions', instructionEditor.sync);
    if (!forwardedConsole) {
      toggle(personal, 'autoInclude', t('Include by default'), teamMode
        ? t('Preselect these preferences for new text tasks in this team.')
        : t('Preselect for new local tasks. Cloud hosts always require a separate choice.'));
    }
    if (!teamMode || accountSpace) {
      destination(personal, 'memory', 'memory', t('Memory and learning'),
        t('Review suggestions and manage preferences and project practices across conversations.'), () => sessionMemory.open());
    }
    const intake = installTaskPreferences(profile, () => open(searchable.find(entry => entry.name === 'instructions')));
    let signedIn = false;
    taskPreferences = {
      ...intake,
      connect(connected) {
        if (signedIn === connected) return;
        signedIn = connected;
        const changed = profile.sync(connected);
        if (!connected) instructionEditor.discard();
        update(changed);
      },
    };

    const features = section('features', t('Shortcuts'), 'tiles', t('Menu'));
    features.panel.append(el('p', 'settings-intro', t('Hiding a shortcut does not change access or stop running tasks.')));
    toggle(features, 'examples', t('Home examples'), t('Show suggested tasks below the new task box.'));
    toggle(features, 'templates', t('Task templates'), t('Show in the sidebar. Templates are also available in Quick search.'));
    if (hasHosts) toggle(features, 'cloud', t('Cloud hosts'), t('Show the host manager in the sidebar.'));
    if (!teamMode) toggle(features, 'models', t('Default model'), t('Show the current model in the sidebar.'));
    toggle(features, 'question', t('Ask only'), t('Show the separate question button in conversations.'));
  }

  const services = section('services', teamMode ? t('Team and account') : t('Services and access'), 'shield',
    teamMode ? t('Account') : t('Access'));
  const summary = el('div', 'settings-defaults');
  const scope = teamMode ? t('Team defaults') : forwardedConsole ? t('SSH host defaults') : t('Current service defaults');
  summary.id = 'settingsDefaults';
  summary.tabIndex = -1;
  summary.setAttribute('role', 'group');
  summary.setAttribute('aria-label', scope);
  summary.append(el('h4', '', scope));
  const model = el('strong');
  model.id = 'settingsDefaultModel';
  const approval = el('strong');
  approval.id = 'settingsDefaultApproval';
  const values = el('dl');
  for (const [label, field] of [[t('Default model'), model], [t('Default approval'), approval]]) {
    const value = el('dd');
    value.append(field);
    values.append(el('dt', '', label), value);
  }
  summary.append(values);
  if (!teamMode) summary.append(el('p', 'settings-description', t('A task or saved project permission may override these defaults.')));
  services.panel.append(summary);
  register(services, 'defaults', scope, t('Default approval'), summary, [t('Default model')]);
  if (coderAccount?.available()) {
    destination(services, 'coderAccount', 'account', t('Coder account'), t('Sign in or manage linked accounts, devices and spaces.'), () => coderAccount.open());
  }
  if (teamMode) {
    destination(services, 'account', 'account', coderAccount?.available() ? t('Team profile') : t('My account'), t('View your role and manage sign-in.'), () => browserLogin.settings());
    if (!accountSpace && document.body.dataset.teamRole === 'admin') {
      destination(services, 'members', 'members', t('Members'), t('Invite people and manage their roles.'), () => browserLogin.settings('members'));
      destination(services, 'events', 'activity', t('Activity log'), t('Check recent sign-ins and team changes.'), () => browserLogin.settings('events'));
    }
    services.panel.append(el('p', 'settings-intro', accountSpace ? t('Only you can open these tasks. They run on {name} using its model and permissions.', {name:browserLogin.space().name}) : t('The server operator manages the team model and available projects.')));
  } else {
    destination(services, 'manageModels', 'layers', t('Model settings'), t('Choose a default model and configure providers.'), () => setView('models'));
    if (hasHosts) destination(services, 'manageCloud', 'server', t('Cloud hosts'), t('Manage connections to your own hosts.'), () => document.querySelector('[data-cloud-open]').click());
    if (browserLogin.hasDevices()) {
      destination(services, 'security', 'shield', t('Security and permissions'), t('Review browser access and saved task permissions.'), browserLogin.settings);
    }
  }

  function status(error = false, saved = false) {
    clearTimeout(alertTimer);
    const scope = active?.id === 'personal' && forwardedConsole ? t('Personalization lasts for this SSH connection only.') : storageNote;
    message.classList.toggle('error', error);
    message.replaceChildren(workIcon(error ? 'warning' : saved ? 'passed' : 'laptop'),
      el('span', '', error ? t('Unable to save preferences. Check your browser storage.') : saved ? t('Preferences saved') : scope));
    if (saved) alertTimer = setTimeout(() => status(), 2000);
  }
  function isChanged(entry) {
    const store = storeFor(entry.name);
    return entry.undo && store.get(entry.name) !== store.default(entry.name);
  }
  function valueLabel(entry) {
    const {control, name} = entry;
    if (!entry.undo) return '';
    if (name === 'instructions') return profile.get(name) ? t('Saved') : t('Not set');
    if (control.type === 'checkbox') return control.checked ? t('On') : t('Off');
    return control.selectedOptions?.[0]?.textContent || control.querySelector('input:checked')?.parentElement.textContent || '';
  }
  function refreshChanges() {
    let count = 0;
    for (const entry of searchable) {
      if (!entry.undo) continue;
      const changed = isChanged(entry);
      if (changed) count++;
      entry.undo.hidden = !changed;
    }
    $('settingsCount').textContent = count;
    if (!matches.hidden) showResults();
  }

  function clearFilters() {
    search.value = '';
    clear.hidden = true;
    modified.setAttribute('aria-pressed', 'false');
    matches.hidden = true;
    results.replaceChildren();
  }
  function showResults() {
    const onlyChanged = modified.getAttribute('aria-pressed') === 'true';
    const query = search.value.trim();
    clear.hidden = !search.value;
    if (!query && !onlyChanged) {
      select(active.id);
      return;
    }
    for (const item of sections.values()) {
      item.tab.setAttribute('aria-selected', 'false');
      item.panel.hidden = true;
    }
    matches.hidden = false;
    footer();
    const filtered = matchSettings(searchable, query).filter(entry => !onlyChanged || isChanged(entry));
    $('settingsFound').textContent = filtered.length === 1 ? t('1 setting') :
      filtered.length ? t('{count} settings', {count:filtered.length}) :
      onlyChanged && !query ? t('All settings are at their defaults.') : t('No matching settings');
    const focused = document.activeElement?.dataset.setting;
    results.replaceChildren();
    for (const entry of filtered) {
      const button = el('button', 'ghost settings-result');
      button.type = 'button';
      button.dataset.setting = entry.name;
      const copy = el('span', 'settings-copy');
      copy.append(el('span', '', entry.title), el('span', 'settings-description', entry.section.title));
      button.append(workIcon(entry.section.icon), copy, el('span', 'settings-value', valueLabel(entry)), workIcon('next'));
      button.onclick = () => {
        select(entry.section.id);
        focusField(entry);
      };
      results.append(button);
    }
    if (focused) (results.querySelector('[data-setting="' + focused + '"]') || search).focus();
    else content.scrollTop = 0;
  }
  function focusField(entry) {
    const field = entry.control;
    const target = field.querySelector('input:checked') || field;
    target.focus({preventScroll:true});
    const item = field.closest('.settings-row') || field;
    item.scrollIntoView({block:'nearest'});
    item.classList.add('settings-highlight');
    target.addEventListener('blur', () => item.classList.remove('settings-highlight'), {once:true});
  }

  search.parentElement.prepend(workIcon('search'));
  clear.append(workIcon('close'));
  search.oninput = showResults;
  clear.onclick = () => {
    search.value = '';
    showResults();
    search.focus();
  };
  modified.onclick = () => {
    modified.setAttribute('aria-pressed', String(modified.getAttribute('aria-pressed') !== 'true'));
    showResults();
  };
  dialog.addEventListener('keydown', event => {
    if (event.isComposing || event.keyCode === 229 || event.defaultPrevented || !confirmBox.hidden) return;
    const fromSearch = event.target === search;
    if ((event.key === 'f' && (event.ctrlKey || event.metaKey)) ||
        (event.key === '/' && !event.altKey && !event.ctrlKey && !event.metaKey &&
          !event.target.matches('input[type=text], select, textarea, [aria-expanded=true]'))) {
      event.preventDefault();
      search.focus();
      search.select();
      return;
    }
    if (matches.hidden || event.ctrlKey || event.metaKey || event.altKey) return;
    if (event.key === 'Enter' && fromSearch) {
      event.preventDefault();
      results.firstElementChild?.click();
      return;
    }
    if (event.key !== 'ArrowDown' && event.key !== 'ArrowUp') return;
    if (!fromSearch && !results.contains(event.target)) return;
    event.preventDefault();
    if (fromSearch) {
      (event.key === 'ArrowDown' ? results.firstElementChild : results.lastElementChild)?.focus();
    } else {
      const next = event.key === 'ArrowDown' ? event.target.nextElementSibling : event.target.previousElementSibling;
      (next || search).focus();
    }
  });

  function footer() {
    const showingPage = matches.hidden && active?.keys.length;
    message.hidden = reset.hidden = !confirmBox.hidden || !showingPage;
  }
  function finishConfirm() {
    confirmBox.hidden = true;
    dialog.querySelector('.settings-layout').inert = false;
    dialog.querySelector('.settings-tools').inert = false;
    footer();
  }
  function confirmAction(question, label, apply, previous) {
    const cancel = $('settingsCancel');
    const confirm = $('settingsRestore');
    confirmBox.querySelector('strong').textContent = question;
    confirm.textContent = label;
    confirmBox.hidden = false;
    dialog.querySelector('.settings-layout').inert = true;
    dialog.querySelector('.settings-tools').inert = true;
    footer();
    cancel.onclick = () => {
      finishConfirm();
      previous.focus();
    };
    confirm.onclick = () => {
      finishConfirm();
      previous.focus();
      apply();
    };
    cancel.focus();
  }
  function leave(action) {
    if (!instructionEditor?.dirty()) return action();
    confirmAction(t('Discard unsaved instructions?'), t('Discard changes'), () => {
      instructionEditor.discard();
      action();
    }, document.activeElement);
  }
  function select(id) {
    clearFilters();
    active = sections.get(id);
    if (active === services) showSettingsDefaults(state.serviceInfo);
    for (const item of sections.values()) {
      item.tab.setAttribute('aria-selected', String(item === active));
      item.tab.tabIndex = item === active ? 0 : -1;
      item.panel.hidden = item !== active;
    }
    footer();
    status();
    content.scrollTop = 0;
    active.tab.scrollIntoView({block:'nearest', inline:'nearest'});
  }

  function update(keys, external = false) {
    for (const name of keys) {
      controls.get(name)?.();
      if (name === 'theme') applyTheme(consolePrefs.get(name));
      if (name === 'sidebar') applySidebarState(consolePrefs.get(name) === 'collapsed');
      if (name === 'textSize') document.documentElement.dataset.textSize = consolePrefs.get(name);
      if (name === 'sendKey' && canWrite) {
        $('settingsHelp-sendKey').textContent = consolePrefs.get(name) === 'smart'
          ? t('Enter sends a single line. For multiple lines, press {key} to send.', {key:modifierShortcut()})
          : t('Applies to new tasks and follow-ups.');
        updateSendShortcut($('quickPrompt'), $('quickSubmit'));
        updateSendShortcut($('revisionPrompt'), $('revisionSubmit'));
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
    if (keys.some(name => profile?.has(name))) taskPreferences.update(external);
    refreshChanges();
    if (state.selected) {
      updateMobileComposerInset();
      updateScrollToBottomButton();
    }
  }

  function commit(changes) {
    const keys = Object.keys(changes);
    const store = storeFor(keys[0]);
    if (store === profile) {
      // A storage event can still be in flight. Never overwrite someone
      // else's text by saving a different field from an older snapshot.
      const changed = profile.sync(!!state.token);
      if (changed.length) {
        update(changed, true);
        for (const name of keys) controls.get(name)?.();
        message.textContent = t('Preferences changed in another tab. Review them and try again.');
        return false;
      }
    }
    const reload = changes.language && window.coderI18n.resolve(changes.language) !== document.documentElement.lang;
    if (reload && instructionEditor?.dirty()) {
      controls.get('language')();
      leave(() => commit(changes));
      return false;
    }
    if (changes.language && !window.coderI18n.allowChange(changes.language)) {
      controls.get('language')();
      return false;
    }
    // Each section is owned by a single store. Report only durable writes.
    const before = keys.map(name => store.get(name));
    const ok = store.save(changes);
    update(keys.filter((name, index) => before[index] !== store.get(name)));
    if (!ok) for (const name of keys) controls.get(name)?.();
    if (reload && ok) location.reload();
    status(!ok, ok);
    if (!ok && !dialog.open) setMessage(t('Unable to save preferences. Check your browser storage.'));
    return ok;
  }

  function open(match) {
    if (!state.token || document.querySelector('dialog[open], [aria-modal=true]:not(.hidden):not(#navigation)')) return;
    showNavigation(false);
    closeQuickPanels();
    returnFocus = document.activeElement;
    controls.get('language')();
    dialog.showModal();
    select(match?.section.id || 'appearance');
    if (match) focusField(match);
    else active.tab.focus({preventScroll:true});
  }
  opener.onclick = () => open();
  const close = () => leave(() => dialog.close());
  $('settingsClose').onclick = () => {
    if (confirmBox.hidden) close();
    else $('settingsCancel').click();
  };
  reset.onclick = () => confirmAction(active.id === 'personal' ?
    (instructionEditor.dirty() ? t('Reset personalization and discard unsaved changes?') :
      t('Clear instructions and reset personalization?')) : t('Restore defaults for this section?'), t('Restore defaults'), () => {
    const changes = Object.fromEntries(active.keys.map(name => [name, storeFor(name).default(name)]));
    if (commit(changes) && active.id === 'personal') instructionEditor.discard();
  }, reset);
  function back() {
    if (!confirmBox.hidden) $('settingsCancel').click();
    else if (!matches.hidden || search.value) {
      select(active.id);
      search.focus();
    } else close();
  }
  // Subsequent native dialog cancels can be non-cancelable. Handle Escape
  // before the browser closes the editor, but let an open picker go first.
  dialog.addEventListener('keydown', event => {
    if (event.key !== 'Escape' || event.defaultPrevented || event.isComposing || event.keyCode === 229) return;
    event.preventDefault();
    if (!event.repeat) back();
  });
  dialog.addEventListener('cancel', event => {
    event.preventDefault();
    back();
  });
  dialog.addEventListener('close', () => {
    if (dialog.open) return;
    clearTimeout(alertTimer);
    finishConfirm();
    clearFilters();
    instructionEditor?.discard();
    if (state.token && document.activeElement === document.body && !document.querySelector('dialog[open]')) {
      (returnFocus?.isConnected && returnFocus.offsetWidth ? returnFocus : phoneLayout.matches ? $('openNavigation') : opener).focus({preventScroll:true});
    }
  });
  dialog.addEventListener('click', event => {
    if (event.target !== dialog || !confirmBox.hidden) return;
    const r = dialog.getBoundingClientRect();
    if (event.clientX < r.left || event.clientX > r.right || event.clientY < r.top || event.clientY > r.bottom) close();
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
    if (profile?.key && state.token && (!event.key || event.key === profile.key)) keys.push(...profile.sync(true));
    if (keys.length) update(keys, true);
  });
  taskPreferences?.connect(!!state.token);
  update([...controls.keys(), 'sidebar']);
  // Index only labels the current role can actually configure. Jump to the
  // control without activating it or widening the empty launcher list.
  return function findSettings(query) {
    if (query.length < 2 || ['settings', t('Settings').toLowerCase(), t('Preferences').toLowerCase()].includes(query)) return [];
    return matchSettings(searchable, query).map(entry => ({
      detail:entry.section.title + ' · ' + entry.title, open:() => open(entry),
    }));
  };
}
