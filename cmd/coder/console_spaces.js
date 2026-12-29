'use strict';

// Only server-authored HTML can select an API mount. Picker history is a
// navigation aid, never evidence of membership or authority to access data.
const mountedSpaceID = document.body.dataset.space || '';
const accountSpace = document.body.dataset.accountSpace === 'true';
const currentSpaceKey = accountSpace ? 'personal' : mountedSpaceID;
const isSpaceID = id => typeof id === 'string' && /^[a-f0-9]{32}$/.test(id);
function spaceMount(id) {
  if (!id) return '';
  if (!isSpaceID(id)) throw new Error('Invalid space ID');
  return '/spaces/' + id;
}
function spaceStorageKey(key, id = currentSpaceKey) {
  return id ? 'coder-space:' + id + ':' + key : key;
}
function spaceRequestURL(url) {
  const mount = accountSpace ? '/spaces/personal' : spaceMount(mountedSpaceID);
  if (url.origin !== location.origin || url.username || url.password ||
      !/^\/(?:coder\/(?:team|v1)|v1\/threads)\//.test(url.pathname)) throw new TypeError('Invalid team URL');
  const result = new URL(url);
  result.pathname = mount + url.pathname;
  return result;
}
function clearSpaceTab(storage, id) {
  const prefix = spaceStorageKey('coder-', id);
  for (const key of Object.keys(storage)) {
    if (key.startsWith(prefix) && (id || !key.startsWith('coder-space:'))) storage.removeItem(key);
  }
}
function teamBrowserID(id) {
  const key = spaceStorageKey('coder-team-browser', id);
  let browser = localStorage.getItem(key);
  if (!/^[a-f0-9]{64}$/.test(browser || '')) {
    browser = crypto.randomUUID().replaceAll('-', '') + crypto.randomUUID().replaceAll('-', '');
    localStorage.setItem(key,browser);
    if (localStorage.getItem(key) !== browser) throw new Error('Storage unavailable');
  }
  return browser;
}

// Accept only a canonical Coder invitation, task link or console address.
// Never forward the host's credentials to a destination supplied by a user.
function parseSpaceLink(text, ownOrigin, allowRoot = false) {
  if (text.length > 2048 || /[\s\\\u0000-\u001f\u007f]/.test(text)) return null;
  let url;
  try { url = new URL(text); } catch (_) { return null; }
  if (url.username || url.password || url.search || url.origin === 'null' ||
      (url.protocol !== 'https:' && !(url.protocol === 'http:' && /^(?:127\.0\.0\.1|\[::1\])$/.test(url.hostname)))) return null;
  const match = /^(?:\/spaces\/([0-9a-f]{32}))?\/coder\/console\/?$/.exec(url.pathname);
  if (!match && url.pathname !== '/') return null;
  if (url.hash && !/^#(?:join=[-_a-zA-Z0-9]{43}|tasks(?:\/task-[0-9a-f]{24}(?:\/(?:chat|runs|artifacts))?)?)$/.test(url.hash)) return null;
  const id = match?.[1] || '';
  if (url.origin === ownOrigin && !id && !allowRoot) return null;
  const address = url.origin + spaceMount(id) + '/coder/console/';
  return {address, href:address + url.hash, id, host:url.host, external:url.origin !== ownOrigin};
}
// A different server authenticates its own users. A user-saved shortcut
// retains a canonical address only, never an activation code or a task.
const shortcutsKey = 'coder-space:addresses';
function spaceShortcuts() {
  try {
    const entries = JSON.parse(localStorage.getItem(shortcutsKey));
    if (!Array.isArray(entries)) return [];
    return [...new Set(entries)].flatMap(address => {
      if (typeof address !== 'string') return [];
      const target = parseSpaceLink(address,location.origin);
      return target?.external && target.address === address ? [target] : [];
    });
  } catch (_) { return []; }
}
function updateShortcut(target, adding) {
  const addresses = spaceShortcuts().map(item=>item.address).filter(address=>address !== target.address);
  if (adding) addresses.unshift(target.address);
  if (addresses.length) localStorage.setItem(shortcutsKey, JSON.stringify(addresses));
  else localStorage.removeItem(shortcutsKey);
}
const spaceCatalogKey = 'coder-space:visited';
const spaceRouteKey = 'coder-space:last';
const configureSpaceKey = 'coder-space:configure';
function clearPersonalSpaceHistory() {
  try {
    sessionStorage.removeItem(spaceCatalogKey);
    sessionStorage.removeItem(spaceRouteKey);
    sessionStorage.removeItem(configureSpaceKey);
    $('spacePicker')?.close();
  } catch (_) {}
}
function hasSpaceHost() {
  return !!mountedSpaceID && readVisitedSpaces().some(entry => entry.id === mountedSpaceID && entry.hosted);
}

function lastSpaceRoute(id) {
  let route;
  try { route = sessionStorage.getItem(spaceStorageKey(spaceRouteKey,id)); } catch (_) {}
  return /^#tasks\/(?:[0-9a-f]{64}~)?[A-Za-z0-9_.-]{1,180}(?:\/(?:chat|runs|artifacts|delivery|operations))?$/.test(route || '') ? route : '';
}
function rememberSpaceRoute() {
  if (!state.token) return;
  try {
    sessionStorage.setItem(spaceStorageKey(spaceRouteKey), location.hash.startsWith('#tasks/') ? location.hash : '');
  } catch (_) {}
}
function personalSpaceURL() {
  if (mountedSpaceID) return '/coder/console/' + lastSpaceRoute('');
  return teamMode && state.token && !accountSpace ? '/spaces/personal/coder/console/' + lastSpaceRoute('personal') : '';
}
function openPersonalSpace() {
  const target = personalSpaceURL();
  if (!target) return;
  rememberSpaceRoute();
  location.assign(target);
}

function spaceIcon(kind) {
  const drawings = {
    person:'M16 8a4 4 0 1 1-8 0 4 4 0 1 1 8 0M4 21v-1a6 6 0 0 1 6-6h4a6 6 0 0 1 6 6v1',
    group:'M3 20v-1a5 5 0 0 1 5-5h3a5 5 0 0 1 5 5v1M13 7.5a3.5 3.5 0 1 1-7 0 3.5 3.5 0 0 1 7 0M16 4a3.6 3.6 0 0 1 0 7M18 14a5 5 0 0 1 3 4.5V20',
    create:'M12 5v14M5 12h14',
    join:'M10 13a4.5 4.5 0 0 0 6.5 0l3-3a4.6 4.6 0 1 0-6.5-6.5l-1.8 1.8M14 11a4.5 4.5 0 0 0-6.5 0l-3 3a4.6 4.6 0 1 0 6.5 6.5l1.8-1.8',
    selected:'M5 12.5 10 17l9-10',
    down:'m7 9 5 5 5-5',
    back:'m14 6-6 6 6 6',
    close:'M6 6l12 12M18 6 6 18',
    model:'m3 7 9-4 9 4-9 4-9-4Zm0 5 9 4 9-4M3 17l9 4 9-4',
    external:'M7 17 17 7M7 7h10v10',
  };
  const svg = document.createElementNS('http://www.w3.org/2000/svg','svg');
  const path = document.createElementNS(svg.namespaceURI,'path');
  path.setAttribute('d',drawings[kind]);
  svg.setAttribute('viewBox','0 0 24 24');
  svg.setAttribute('aria-hidden','true');
  svg.classList.add('space-icon');
  svg.append(path);
  return svg;
}

function readVisitedSpaces() {
  try {
    const items = JSON.parse(sessionStorage.getItem(spaceCatalogKey));
    if (Array.isArray(items)) return items.filter(s => isSpaceID(s?.id) && typeof s.name === 'string' && s.name.length <= 120);
  } catch (_) {}
  return [];
}
function rememberSpaces(spaces, hosted = false) {
  try {
    // No task content, usernames, membership grants or activation links.
    sessionStorage.setItem(spaceCatalogKey,JSON.stringify(spaces.map(({id,name,hosted:prior})=>({id,name,hosted:hosted || prior === true}))));
  } catch (_) {}
}
function spaceButton(label, kind, action, style = 'space-action') {
  const button = el('button',style);
  button.type = 'button';
  if (kind) button.append(spaceIcon(kind));
  if (label) button.append(el('span','',label));
  if (action) button.addEventListener('click',action);
  return button;
}

function installSpaceSwitcher() {
  if (forwardedConsole || (!teamMode && !loopbackHost())) return;
  const local = !teamMode && document.body.dataset.spaces === 'true';
  const active = teamMode ? browserLogin.space() : {name:t('Personal space'),id:''};
  const personal = !teamMode || accountSpace;
  const brand = document.querySelector('.brand-row .brand');
  const trigger = spaceButton('',null,open,'brand space-switch');
  trigger.id = 'spaceSwitch';
  trigger.setAttribute('aria-haspopup','dialog');
  trigger.setAttribute('aria-controls','spacePicker');
  trigger.setAttribute('aria-expanded','false');
  trigger.title = t('Switch space · {name}',{name:personal ? t('Personal space') : active.name});
  trigger.append(brand.querySelector('.brand-mark'));
  const heading = el('span','space-current');
  heading.append(el('strong','',personal ? 'coder' : active.name));
  heading.append(el('small','',personal ? t('Personal space') : t('Team space')));
  trigger.append(heading,spaceIcon('down'),el('span','sr-only',t('Switch space')));
  brand.replaceWith(trigger);

  const box = el('dialog','space-dialog');
  box.id = 'spacePicker';
  box.setAttribute('aria-labelledby','spaceTitle');
  document.body.append(box);
  let rows = readVisitedSpaces();
  let serial = 0;
  let pending = false;
  const temporary = () => !teamMode && !state.desktop && !browserLogin.remembered();
  if (mountedSpaceID) {
    rows = [{...active,hosted:hasSpaceHost()},...rows.filter(item => item.id !== active.id)];
    rememberSpaces(rows);
  }
  function close() {
    if (!pending) box.close();
  }
  box.addEventListener('cancel', e => {
    if (pending || (box.classList.contains('space-editor') && state.token)) {
      e.preventDefault();
      if (!pending) open();
    }
  });
  box.addEventListener('close', () => {
    serial++;
    trigger.setAttribute('aria-expanded','false');
    box.replaceChildren();
    if (document.querySelector('dialog[open]')) return;
    if (!state.token) $('spaceLoginJoin')?.focus({preventScroll:true});
    else if (!phoneLayout.matches || trigger.offsetWidth) trigger.focus({preventScroll:true});
  });
  box.addEventListener('click', e => {
    if (e.target !== box) return;
    const r = box.getBoundingClientRect();
    if (e.clientX < r.left || e.clientX >= r.right || e.clientY < r.top || e.clientY >= r.bottom) close();
  });
  box.addEventListener('keydown', e => {
    // The mobile drawer and the global search shortcut are behind this dialog.
    e.stopPropagation();
    if (e.isComposing || box.classList.contains('space-editor') || e.altKey || e.metaKey || e.ctrlKey) return;
    const nodes = Array.from(box.querySelectorAll('button:not([disabled])'));
    const i = nodes.indexOf(document.activeElement);
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp' || e.key === 'Home' || e.key === 'End') {
      e.preventDefault();
      const n = e.key === 'Home' ? 0 : e.key === 'End' ? nodes.length-1 :
        (i + (e.key === 'ArrowDown' ? 1 : -1) + nodes.length) % nodes.length;
      nodes[n]?.focus();
    }
  });
  function title(text, editor) {
    const head = el('div','space-heading');
    if (editor) {
      const back = spaceButton('','back',state.token ? open : close,'space-small');
      back.setAttribute('aria-label',t('Back'));
      head.append(back);
    }
    const h = el('h2','',text);
    h.id = 'spaceTitle';
    const exit = spaceButton('','close',close,'space-small');
    exit.setAttribute('aria-label',t('Close'));
    head.append(h,exit);
    return head;
  }

  function readyToSwitch() {
    if (!state.token || pending) return false;
    if (state.readingAttachments || intakeSubmitting() || state.answeringApproval) {
      setMessage(t('Finish the current action before switching spaces.'));
      return false;
    }
    return true;
  }
  $('spaceModelSetup')?.addEventListener('click', () => visit(personalSpaceURL(), true));
  function visit(url, configure = false) {
    if (!url || !readyToSwitch()) return;
    function navigate() {
      // Only ask to show the editor after the user confirms navigation.
      // Both opening and saving require the host's own operator session.
      if (configure && mountedSpaceID) {
        try { sessionStorage.setItem(configureSpaceKey,mountedSpaceID); }
        catch (_) { close(); return setMessage(t('Use the space menu in your personal space to set up the team model.')); }
      }
      rememberSpaceRoute();
      location.assign(url);
    }
    // A short-lived login deliberately cannot survive a navigation. Keep
    // its tab open without passing the opener, token or drafts to the team.
    if (temporary()) {
      rememberSpaceRoute();
      window.open(url,'_blank','noopener,noreferrer');
      close();
      return;
    }
    if (quickAttachments().length) {
      const confirm = editor(t('Switch space'), t('Your text draft will stay here. You will need to attach these files again when you return.'));
      confirm.submit(t('Switch space'), () => navigate);
      confirm.form.querySelector('button').focus();
      return;
    }
    navigate();
  }
  function row(space, mine) {
    const selected = mine ? personal : !personal && space.id === active.id;
    const group = el('div','space-entry');
    const button = spaceButton('',null,() => {
      if (selected) return close();
      if (mine) return visit(personalSpaceURL());
      visit(spaceMount(space.id) + '/coder/console/' + lastSpaceRoute(space.id));
    },'space-option');
    button.dataset.space = mine ? 'personal' : space.id;
    const avatar = el('span','space-symbol');
    avatar.append(spaceIcon(mine ? 'person' : 'group'));
    const labels = el('span','space-copy');
    labels.append(el('strong','',space.name || t('Team space') + ' · ' + space.id.slice(0,6)));
    let detail = space.model || (local && space.model === '' ? t('Set up a team model') : t('Team space'));
    if (space.unavailable) detail = t('Unavailable · Check the Coder service');
    else if (mine) detail = teamMode && !mountedSpaceID ? t('Private on {name}',{name:active.name}) : t('Only you');
    else if (selected) detail = '@' + active.account + ' · ' + active.role;
    labels.append(el('small','',detail));
    button.append(avatar,labels);
    if (space.unavailable) button.disabled = true;
    if (selected) {
      button.setAttribute('aria-current','true');
      button.append(spaceIcon('selected'));
      group.classList.add('is-current');
    }
    group.append(button);
    if (local && !mine && !space.unavailable) {
      const edit = spaceButton('','model',()=>model(space),'space-small');
      edit.title = t('Configure model for {name}',{name:space.name});
      edit.setAttribute('aria-label',edit.title);
      group.append(edit);
    }
    return group;
  }

  function shortcut(target, status) {
    const group = el('div','space-entry');
    const link = spaceButton('',null,()=>{
      window.open(target.address,'_blank','noopener,noreferrer');
      close();
    },'space-option');
    const avatar = el('span','space-symbol');
    avatar.append(spaceIcon('external'));
    const labels = el('span','space-copy');
    const name = target.host + (target.id ? ' · '+target.id.slice(0,6) : '');
    labels.append(el('strong','',name),el('small','',t('Team address · Opens in a new tab')));
    link.title = target.address;
    link.append(avatar,labels);
    const remove = spaceButton('','close',()=>{
      try {
        updateShortcut(target,false);
        group.remove();
        listFocus();
      } catch (_) {status.textContent=t('Cannot save addresses in this browser.');}
    },'space-small');
    remove.title = t('Remove shortcut to {host}',{host:name});
    remove.setAttribute('aria-label',remove.title);
    group.append(link,remove);
    return group;
  }
  function listFocus() {
    box.querySelector('[aria-current]')?.focus({preventScroll:true});
  }
  async function open() {
    if (!readyToSwitch()) return;
    const generation = ++serial;
    box.classList.remove('space-editor');
    const list = el('div','space-list');
    const status = el('p','space-status');
    status.setAttribute('role','status');
    list.append(row({name:t('Personal space')},true));
    const teams = el('div','space-teams');
    const show = () => {
      const focused = document.activeElement?.closest('.space-entry');
      const previous = focused?.querySelector('[data-space]')?.dataset.space;
      const edit = document.activeElement?.classList.contains('space-small');
      teams.replaceChildren(...rows.map(item=>row(item,false)));
      if (previous && isSpaceID(previous)) {
        const item = teams.querySelector('[data-space="'+previous+'"]');
        (edit ? item?.nextElementSibling : item)?.focus({preventScroll:true});
      }
    };
    if (teamMode && !mountedSpaceID) rows = [active];
    show();
    list.append(teams);
    if (!teamMode) list.append(...spaceShortcuts().map(item=>shortcut(item,status)));
    if (temporary()) status.textContent = t('Temporary sign-in. Teams open in another tab to keep this session.');
    const actions = el('div','space-actions');
    const joinButton = spaceButton(t('Join a team'),'join',join);
    joinButton.id = 'spaceJoin';
    actions.append(joinButton);
    if (local) {
      const createButton = spaceButton(t('Create team space'),'create',create);
      createButton.id = 'spaceCreate';
      actions.append(createButton);
    }
    if (teamMode) actions.append(spaceButton(t('Team and account'),'group',() => {
      box.close();
      browserLogin.settings();
    }));
    box.replaceChildren(title(t('Switch space')),list,status,actions);
    if (!box.open) box.showModal();
    trigger.setAttribute('aria-expanded','true');
    listFocus();
    if (!local) return;
    try {
      const data = await api('/coder/v1/spaces');
      if (!box.open || generation !== serial) return;
      rows = data.spaces.map(item => ({...item, model:item.model || ''}));
      rememberSpaces(rows.filter(s=>!s.unavailable), true);
      show();
    } catch (_) {
      if (!box.open || generation !== serial) return;
      status.textContent = t('Could not refresh team spaces.');
      status.append(spaceButton(t('Retry'),null,open,'ghost'));
    }
  }
  function editor(text, hint) {
    serial++;
    box.classList.add('space-editor');
    const form = el('form','space-form');
    form.autocomplete = 'off';
    const error = el('p','space-error');
    error.setAttribute('role','alert');
    const note = el('p','space-hint',hint);
    box.replaceChildren(title(text,true),note,form);
    if (!box.open) box.showModal();
    function field(key, label, placeholder = '', type = 'text', required = true) {
      const wrap = el('label','space-field');
      const input = type === 'textarea' ? el('textarea') : el('input');
      if (type !== 'textarea') input.type = type;
      input.name = key;
      input.id = 'space-' + key;
      input.required = required;
      input.placeholder = placeholder;
      input.spellcheck = false;
      input.autocapitalize = 'none';
      input.maxLength = 256;
      wrap.append(el('span','',label),input);
      form.append(wrap);
      return input;
    }
    function submit(label, work) {
      const send = spaceButton(label,null,null,'space-primary');
      send.type = 'submit';
      const footer = el('div','space-footer');
      footer.append(spaceButton(t('Cancel'),null,state.token ? open : close,'ghost'),send);
      form.append(error,footer);
      form.addEventListener('submit',async e=>{
        e.preventDefault();
        if (pending || (!state.token && !form.querySelector('#space-link'))) return;
        const generation = serial;
        pending = true;
        error.textContent = '';
        box.setAttribute('aria-busy','true');
        for (const control of box.querySelectorAll('button,input,textarea')) control.disabled = true;
        send.textContent = t('Please wait…');
        let done;
        try { done = await work(); }
        catch (err) { if (generation === serial) error.textContent = err.message; }
        finally {
          pending = false;
          box.removeAttribute('aria-busy');
          for (const control of box.querySelectorAll('button,input,textarea')) control.disabled = false;
          send.textContent = label;
        }
        if (box.open && generation === serial && (state.token || form.querySelector('#space-link')) && done) done();
      });
      form.querySelector('input')?.focus();
    }
    return {form,field,submit};
  }
  if (!teamMode && !state.desktop) {
    const joinEntry = spaceButton(t('Join a team'),'join',join,'ghost space-login-link');
    joinEntry.id = 'spaceLoginJoin';
    $('tokenCard').append(joinEntry);
  }
  function join() {
    const parse = () => parseSpaceLink(link.value.trim(),location.origin,teamMode && !mountedSpaceID);
    const ui = editor(t('Join a team'),t('Use the invitation link from your team administrator, or enter the address of a team you already belong to.'));
    const link = ui.field('link',t('Invitation link or team address'),'https://…','url');
    link.maxLength = 2048;
    link.autocomplete = 'off';
    const preview = el('p','space-preview');
    const choice = el('label','space-save');
    const save = el('input');
    save.type = 'checkbox';
    choice.hidden = true;
    choice.append(save,el('span','',t('Save this address in my space menu without the invitation code')));
    ui.form.append(preview, choice);
    link.addEventListener('input',()=>{
      const target = parse();
      choice.hidden = teamMode || !state.token || !target?.external;
      if (choice.hidden) save.checked = false;
      preview.textContent = target?.external ? t('Opens {host} in a new tab. Check the address before signing in.',{host:target.host}) : '';
    });
    ui.submit(t('Continue'),()=>{
      const target = parse();
      if (!target) throw new Error(t('Enter a valid Coder team link.'));
      if (target.external && !choice.hidden && save.checked) {
        try { updateShortcut(target,true); }
        catch (_) { throw new Error(t('Cannot save addresses in this browser.')); }
      }
      link.value = '';
      return () => {
        if (target.external) {
          window.open(target.href,'_blank','noopener,noreferrer');
          close();
        } else if (!state.token || (target.id === mountedSpaceID && !accountSpace)) {
          box.close();
          location.assign(target.href);
        } else visit(target.href);
      };
    });
  }
  function create() {
    const ui = editor(t('Create team space'), t('This space runs on this computer. Only people using this host can join. Personal files and model keys stay in your personal space.'));
    const name = ui.field('name',t('Space name'),t('e.g. Design team'));
    name.maxLength = 60;
    const login = ui.field('owner',t('Administrator username'));
    login.value = 'admin';
    login.maxLength = 48;
    login.autocomplete = 'username';
    const password = ui.field('password',t('Administrator password'),t('At least 12 characters'),'password');
    password.minLength = 12;
    password.maxLength = 512;
    password.autocomplete = 'new-password';
    const more = el('details','space-projects');
    more.append(el('summary','',t('Team repositories (optional)')));
    const repos = ui.field('projects',t('One HTTPS Git address per line'),'https://…','textarea',false);
    repos.maxLength = 32768;
    more.append(repos.parentElement);
    ui.form.append(more);
    const id = crypto.randomUUID().replaceAll('-','');
    ui.submit(t('Create and enter'),async()=>{
      const owner = login.value.trim();
      if (!/^[a-z0-9][a-z0-9_.-]{1,47}$/.test(owner)) throw new Error(t('Use 2–48 lowercase letters, numbers, dots, underscores or hyphens.'));
      if (Array.from(password.value).length<12 || new TextEncoder().encode(password.value).length>512) throw new Error(t('Use at least 12 characters and at most 512 bytes.'));
      const payload = {id,name:name.value.trim(),login:owner,password:password.value,
        projects:[...new Set(repos.value.split(/\r?\n/).map(x=>x.trim()).filter(Boolean))]};
      if (!payload.name) throw new Error(t('Enter a space name.'));
      let space;
      try {
        space = await api('/coder/v1/spaces',{method:'POST',body:payload,signal:AbortSignal.timeout(30000)});
      } catch (e) {
        if (e.code === 'invalid_project') throw new Error(t('Check the HTTPS Git addresses.'));
        if (e.code === 'invalid_space') throw new Error(t('Check the space name and repository list.'));
        if (e.code === 'space_init_failed') throw new Error(t('Check your administrator details and try again.'));
        if (e.code === 'space_offline') throw new Error(t('The space was saved but could not start. Check the Coder service.'));
        // A response can be lost after creation. Never silently create a
        // second team, or sign in to another space with the same name.
        const list = await api('/coder/v1/spaces',{signal:AbortSignal.timeout(12000)}).catch(()=>null);
        space = list?.spaces.find(s=>s.id===id);
        if (!space) throw new Error(e.code === 'space_exists' ? t('A space with this name already exists.') : t('Could not confirm creation. Check your spaces before retrying.'));
      }
      if (space.id!==id) throw new Error(t('Could not confirm creation. Check your spaces before retrying.'));
      rows = [{...space, model:space.model || ''},...rows.filter(s=>s.id!==id)];
      rememberSpaces(rows,true);
      password.value = '';
      try {
        // Issue a normal team session using only the owner's new password.
        // A lost response is resolved by the destination's session check.
        await fetch(spaceMount(id)+'/coder/team/login',{method:'POST',credentials:'same-origin',
          redirect:'error',cache:'no-store',signal:AbortSignal.timeout(15000),
          headers:{'Content-Type':'application/json','X-Coder-Client':teamBrowserID(id)},
          body:JSON.stringify({login:owner,password:payload.password})});
      } catch (_) {}
      // Safari and other browsers can block a window opened only after
      // the network operations. A temporary login needs a fresh user click.
      if (temporary()) return () => {
        const result = editor(t('Space created'),t('Temporary sign-in. Teams open in another tab to keep this session.'));
        result.submit(t('Open {name}',{name:space.name}),()=>()=>visit(spaceMount(id)+'/coder/console/'));
        result.form.querySelector('.space-primary').focus();
      };
      return ()=>visit(spaceMount(id)+'/coder/console/');
    });
  }
  if (local && state.token) {
    let setup;
    try {
      setup = sessionStorage.getItem(configureSpaceKey);
      sessionStorage.removeItem(configureSpaceKey);
    } catch (_) {}
    if (isSpaceID(setup)) {
      // Wait for the normal application boot before moving keyboard focus.
      setTimeout(async () => {
        if (!state.token || box.open) return;
        const before = serial;
        const result = await api('/coder/v1/spaces').catch(()=>null);
        if (serial !== before || !state.token || box.open) return;
        const entry = result?.spaces.find(s=>s.id === setup);
        if (entry && !entry.unavailable) model(entry, true);
        else setMessage(t('Could not refresh team spaces.'));
      },0);
    }
  }
  function model(space, returnToSpace = false) {
    const ui = editor(t('Team model'),t('New tasks in {name} use this model. Provide a dedicated key. Saving does not contact the provider.', {name:space.name}));
    const name = ui.field('model',t('Model'),'deepseek:deepseek-flash');
    name.value = space.model || '';
    const key = ui.field('key',t('Team API key'),t('Required for hosted models'),'password',false);
    key.autocomplete = 'off';
    key.maxLength = 4096;
    const base = ui.field('endpoint',t('API endpoint (optional)'),'https://…','url',false);
    base.maxLength = 2048;
    ui.submit(returnToSpace ? t('Save and return to team') : t('Save'),async()=>{
      const model = name.value.trim();
      if (!/^[a-z0-9][a-z0-9_-]*:\S+$/.test(model)) throw new Error(t('Use the provider:model format.'));
      if (!key.value.trim() && !base.value.trim()) throw new Error(t('Enter a dedicated key or local model endpoint.'));
      try {
        await api('/coder/v1/spaces/model',{method:'POST',signal:AbortSignal.timeout(15000),body:{id:space.id,model,api_key:key.value.trim(),base_url:base.value.trim()}});
      } catch (_) { throw new Error(t('Could not save the team model. Check the settings and try again.')); }
      key.value = '';
      return returnToSpace ? ()=>visit(spaceMount(space.id)+'/coder/console/'+lastSpaceRoute(space.id)) : open;
    });
  }
}
