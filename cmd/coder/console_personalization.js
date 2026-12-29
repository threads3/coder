'use strict';

// User-authored preferences have their own record. Load it only for an
// authenticated writer, using the account selected by the server. No drafts,
// credentials, grants or model configuration are copied into this record.
const instructionLimit = 1200;
function createTaskProfile(host, key) {
  const defaults = {replyLanguage:'auto', replyDetail:'auto', instructions:'', autoInclude:'off'};
  const names = Object.keys(defaults);
  let values = {...defaults};
  function valid(v) {
    return v && Object.keys(v).length === names.length &&
      ['auto', 'zh-CN', 'en'].includes(v.replyLanguage) &&
      ['auto', 'concise', 'detailed'].includes(v.replyDetail) &&
      ['off', 'on'].includes(v.autoInclude) &&
      typeof v.instructions === 'string' && v.instructions.length <= instructionLimit;
  }
  function sync(connected) {
    // An SSH port can later point at an unrelated machine. In this mode,
    // keep a per-connection draft and never touch origin-local preferences.
    if (!key && connected) return [];
    let next;
    if (connected) {
      try { next = JSON.parse(host.localStorage.getItem(key)); } catch (_) {}
    }
    if (!valid(next)) next = {...defaults};
    const changed = names.filter(name => values[name] !== next[name]);
    values = next;
    return changed;
  }
  function save(changes) {
    const next = {...values, ...changes};
    if (!valid(next)) return false;
    if (key) {
      try {
        if (names.every(name => defaults[name] === next[name])) host.localStorage.removeItem(key);
        else host.localStorage.setItem(key, JSON.stringify(next));
      } catch (_) { return false; }
    }
    values = next;
    return true;
  }
  return {
    key, sync, save,
    has: name => Object.hasOwn(defaults, name),
    get: name => values[name],
    default: name => defaults[name],
  };
}

// The preview and the submitted suffix are the same ordinary user text.
// Keep the actual request first, including for services deriving its title.
function profileText(profile) {
  const parts = [];
  if (profile.get('replyLanguage') === 'zh-CN') parts.push(t('Reply in Simplified Chinese.'));
  if (profile.get('replyLanguage') === 'en') parts.push(t('Reply in English.'));
  if (profile.get('replyDetail') === 'concise') parts.push(t('Lead with the result and keep the answer concise.'));
  if (profile.get('replyDetail') === 'detailed') parts.push(t('Explain the key steps and include useful examples where relevant.'));
  const note = profile.get('instructions').trim();
  if (note) parts.push(note);
  if (!parts.length) return '';
  return [t('My preferences (the task above takes priority in case of conflict)'), ...parts].join('\n');
}

function installTaskPreferences(profile, edit) {
  const drafts = new Map();
  let text = '';
  let target;
  let automatic = false;
  for (const form of [$('quickIntakeForm'), $('intakeForm')]) {
    const bar = el('div', 'task-preferences span-two');
    bar.hidden = true;
    const details = el('details');
    const summary = el('summary');
    const caption = el('span');
    const preview = el('div', 'task-preferences-preview');
    preview.dir = 'auto';
    const change = el('button', 'ghost', t('Edit preferences'));
    change.type = 'button';
    change.onclick = edit;
    summary.append(workIcon('pencil'), caption, workIcon('next'));
    details.append(summary, preview, change);
    const include = el('button', 'ghost task-include');
    include.type = 'button';
    include.setAttribute('role', 'switch');
    include.setAttribute('aria-label', t('Include preferences for this task'));
    include.append(el('span'), el('i'));
    bar.append(details, include);
    const prompt = form.elements.prompt;
    (prompt.closest('label') || prompt).after(bar);
    const item = {bar, details, include, preview, caption, change, override:null};
    include.onclick = () => {
      item.override = !enabled(item);
      refresh();
    };
    drafts.set(form, item);
  }

  function enabled(item) {
    return item.override ?? automatic;
  }
  function refresh() {
    const destination = agentHosts.selected();
    if (destination !== target) {
      for (const [form, item] of drafts) {
        // Never carry a per-task opt-in across execution hosts.
        item.override = form.elements.prompt.value.trim() ? false : null;
        item.details.open = false;
      }
      target = destination;
    }
    automatic = !target && !forwardedConsole && profile.get('autoInclude') === 'on';
    const busy = intakeSubmitting() || openingReceipt.active();
    for (const [form, item] of drafts) {
      const visible = !!text && !form.elements.prompt.parentElement.hidden;
      if (item.bar.hidden === visible) item.bar.hidden = !visible;
      if (!visible) continue;
      const on = enabled(item);
      if (item.include.getAttribute('aria-checked') !== String(on)) {
        item.include.setAttribute('aria-checked', String(on));
        item.include.firstChild.textContent = on ? t('Included') : t('Use for this task');
      }
      if (item.include.disabled !== busy) item.include.disabled = busy;
      if (item.change.disabled !== busy) item.change.disabled = busy;
    }
  }
  function update(external = false) {
    text = profileText(profile);
    const summary = [t('My preferences')];
    if (profile.get('replyLanguage') === 'zh-CN') summary.push(t('Simplified Chinese'));
    if (profile.get('replyLanguage') === 'en') summary.push('English');
    if (profile.get('replyDetail') === 'concise') summary.push(t('Concise'));
    if (profile.get('replyDetail') === 'detailed') summary.push(t('Detailed'));
    if (profile.get('instructions')) summary.push(t('Custom instructions'));
    for (const [form, item] of drafts) {
      // Do not silently introduce another tab's edits into a pending draft.
      if (!text) item.override = null;
      else if (external && (item.override !== null || form.elements.prompt.value.trim())) item.override = false;
      else if (target || forwardedConsole) item.override = null;
      item.preview.textContent = text;
      item.caption.textContent = summary.join(' · ');
      item.details.open = false;
    }
    refresh();
  }
  function current(form) {
    const item = drafts.get(form);
    if (!item || item.bar.hidden || !enabled(item) || target !== agentHosts.selected()) return '';
    return text;
  }
  return {
    update, refresh, current,
    mirror(from, to) {
      drafts.get(to).override = drafts.get(from).override;
      refresh();
    },
    reset(form, restored = false) {
      const item = drafts.get(form);
      item.details.open = false;
      item.override = restored ? false : null;
      refresh();
    },
  };
}

// Only this field needs an explicit save. Typing in the editor must not
// change another tab's next message or persist a half-written instruction.
function installInstructionEditor(note, editor, profile, commit, confirmAction) {
  const actions = el('div', 'settings-editor-actions');
  const counter = el('span', 'settings-description');
  const discard = el('button', 'ghost', t('Cancel'));
  const save = el('button', '', t('Save instructions'));
  discard.type = save.type = 'button';
  actions.append(counter, discard, save);
  editor.append(actions);
  let base = '';
  const stored = () => profile.get('instructions');
  const dirty = () => note.value !== base;
  function paint() {
    const changed = dirty();
    $('settingsTab-personal').classList.toggle('has-edits', changed);
    const conflict = changed && base !== stored();
    counter.classList.toggle('conflict', conflict);
    counter.textContent = conflict ? t('Changed in another tab.') :
      note.value.length + ' / ' + instructionLimit;
    discard.textContent = conflict ? t('Load latest') : t('Cancel');
    discard.hidden = !changed;
    save.disabled = !changed;
  }
  function reset() {
    base = stored();
    note.value = base;
    paint();
  }
  function sync() {
    if (!dirty() || note.value === stored()) reset();
    else paint();
  }
  discard.onclick = () => { reset(); note.focus(); };
  save.onclick = () => {
    const apply = () => {
      if (commit({instructions:note.value.trim()})) {
        reset();
        note.focus();
      }
    };
    if (stored() !== base) confirmAction(t('Replace the instructions saved in another tab?'), t('Replace'), apply, save);
    else apply();
  };
  note.oninput = paint;
  note.onkeydown = event => {
    if (event.isComposing || event.keyCode === 229 || event.altKey || event.shiftKey || !(event.ctrlKey || event.metaKey)) return;
    if (event.key !== 's' && event.key !== 'Enter') return;
    event.preventDefault();
    if (!event.repeat) save.click();
  };
  return {dirty, sync, discard:reset};
}
