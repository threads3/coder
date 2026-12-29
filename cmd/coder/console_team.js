'use strict';

// Loaded for managed accounts on both mounted and standalone spaces. Consume the one-use invitation
// before installing the hash router. Neither credentials nor invitation links
// are kept in browser storage, request URLs or the console's draft cache.
function createTeamLogin() {
  const prefix = '/coder/team/';
  const mark = location.hash;
  let notice = history.state?.teamNotice;
  if (notice) history.replaceState(null,'',location.href);
  const taskRoute = /^#tasks\/(task-[0-9a-f]{24})(?:\/(?:chat|runs|artifacts))?$/;
  const linkedTask = taskRoute.exec(mark)?.[1];
  let invitation = mark.startsWith('#join=') ? mark.slice(6) : '';
  if (invitation || mark.startsWith('#sso=')) history.replaceState(null, '', location.pathname);
  const changed = spaceStorageKey('coder-team-session-change', mountedSpaceID);
  const clientKey = spaceStorageKey('coder-team-browser', mountedSpaceID);
  let info = {};
  let browser = '';
  let reachable = true;
  let clockOffset = 0;
  let leaving = false;
  let busy = false;
  let panel;
  let share;
  const role = value => ({admin:t('Administrator'),member:t('Member'),viewer:t('Viewer')})[value];
  const sharing = value => ({private:t('Only me'),read:t('Team can view'),edit:t('Team can collaborate')})[value];
  const canCreate = () => !!info.user && info.user.role !== 'viewer';
  const fmtTime = (n, seconds = false) => n ? new Date(n * 1000).toLocaleString(document.documentElement.lang, {
    month:'short',day:'numeric',hour:'2-digit',minute:'2-digit',second:seconds ? '2-digit' : undefined,hour12:false,
  }) : '—';
  const friendly = code => ({
    access_denied:t('You no longer have permission for this action.'),
    invalid_login:t('Check the username and password or contact your administrator.'),
    invalid_request:t('Check the fields and try again.'),
    password_length:t('Use at least 12 characters and at most 512 bytes.'),
    invalid_invitation:t('This link expired or was already used. Request a new one.'),
    account_changed:t('The username is taken or another admin made a change. Refresh and try again.'),
    last_admin:t('Keep at least one active administrator who can sign in.'),
    member_limit:t('Too many pending requests. Ask an administrator to review them.'),
    try_later:t('Too many attempts. Try again in a minute.'),
    not_found:t('This item is no longer available.'),
  })[code] || t('Could not reach the team service. Try again.');

  function restart(broadcast = false, preserve = false, reason = '') {
    if (leaving) return;
    leaving = true;
    state.connection.abort();
    document.body.inert = true;
    document.body.classList.add('team-leaving');
    if (broadcast) {
      try { localStorage.setItem(changed, crypto.randomUUID()); } catch (_) {}
    }
    // Carry only a task route through re-authentication. Never carry the
    // invitation, a callback, form contents or a user-provided redirect.
    const task = preserve && taskRoute.test(location.hash) ? location.hash : '';
    history.replaceState(reason ? {teamNotice:reason} : null, '', location.pathname + task);
    // A hash-only change does not reload scripts or clear the previous DOM.
    location.reload();
  }
  function connection(online) {
    if (leaving || !state.token || reachable === online) return;
    reachable = online;
    updateConnectionStatus();
    if (online && $('message').textContent === friendly()) setMessage('');
  }
  async function send(path, init = {}) {
    const url = new URL(path, location.href);
    if (url.origin !== location.origin || leaving) throw new DOMException('Session changed', 'AbortError');
    const headers = new Headers(init.headers);
    headers.delete('Authorization');
    headers.set('X-Coder-Client', browser);
    if (info.session) headers.set('X-Coder-Session', info.session);
    let res;
    try {
      res = await fetch(spaceRequestURL(url), {...init, headers, cache:'no-store', credentials:'same-origin', redirect:'error'});
    } catch (e) {
      if (e instanceof TypeError && !init.signal?.aborted) connection(false);
      throw e;
    }
    connection(true);
    if (res.status === 401 && info.user && url.pathname !== prefix + 'login' && url.pathname !== prefix + 'password') restart(false,true,'ended');
    if (res.status === 404 && state.selected && url.pathname === '/coder/v1/tasks/' + state.selected &&
        state.selectedDetail?.team && !state.selectedDetail.team.mine) {
      // Discard the transcript, downloads, cached history and pending prompts
      // together when a member loses access to the selected conversation.
      restart();
    }
    return res;
  }
  async function apiTeam(path, body) {
    const options = body === undefined ? {} : {method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)};
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(),15000);
    let res, data;
    try {
      res = await send(prefix + path, {...options,signal:controller.signal});
      data = await res.json();
    } catch (_) {
      throw new Error(friendly());
    } finally {
      clearTimeout(timer);
    }
    if (!res.ok) {
      if (info.user && data.code === 'session_ended') restart(false,true,'ended');
      const error = new Error(friendly(data.code));
      error.code = data.code;
      throw error;
    }
    return data;
  }
  function button(text, action, className = 'secondary') {
    const node = el('button', className, text);
    node.type = 'button';
    if (action) node.addEventListener('click', action);
    return node;
  }
  function icon(type) {
    const paths = {
      group:'M15 20v-2a5 5 0 0 0-5-5H7a5 5 0 0 0-5 5v2M12 7a3.5 3.5 0 1 1-7 0 3.5 3.5 0 0 1 7 0M16 4a3.3 3.3 0 0 1 0 6.3M17 13a5 5 0 0 1 5 5v2',
      lock:'M6 10h12a2 2 0 0 1 2 2v7a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2v-7a2 2 0 0 1 2-2M7 10V7a5 5 0 0 1 10 0v3M12 14v3',
      close:'M6 6l12 12M6 18L18 6',
      key:'M9.5 11a5.5 5.5 0 1 1 3.5 3.5L7 21H3v-4l6.5-6M16 7h.1',
      copy:'M9 9h12v12H9zM15 6V3H3v12h3',
      check:'M4 12l5 5L20 6',
      more:'M9 5l7 7-7 7',
      eye:'M2 12s3.7-7 10-7 10 7 10 7-3.7 7-10 7S2 12 2 12ZM15 12a3 3 0 1 1-6 0 3 3 0 1 1 6 0',
      hide:'M3 3l18 18M10 5a10 10 0 0 1 2 0c6.3 0 10 7 10 7a21 21 0 0 1-2.6 3.4M6 7C3.5 9 2 12 2 12s3.7 7 10 7c1.9 0 3.6-.6 5-1.4M10 10a3 3 0 0 0 4 4',
      device:'M4 4h16v12H4zM2 20h20',
      plus:'M5 12h14M12 5v14',
    };
    const svg = document.createElementNS('http://www.w3.org/2000/svg','svg');
    svg.setAttribute('viewBox','0 0 24 24');
    svg.setAttribute('aria-hidden','true');
    svg.classList.add('team-icon');
    const p = document.createElementNS(svg.namespaceURI,'path');
    p.setAttribute('d', paths[type]);
    svg.append(p);
    return svg;
  }
  function passwordField(group, input) {
    const wrap = el('div','team-secret');
    const toggle = button('', () => {
      reveal(input.type === 'password');
      input.focus();
    },'ghost team-reveal');
    toggle.setAttribute('aria-controls', input.id);
    function reveal(visible) {
      input.type = visible ? 'text' : 'password';
      toggle.title = visible ? t('Hide password') : t('Show password');
      toggle.setAttribute('aria-label',toggle.title);
      toggle.replaceChildren(icon(visible ? 'hide' : 'eye'));
    }
    reveal(false);
    input.spellcheck = false;
    input.autocapitalize = 'none';
    input.setAttribute('autocorrect','off');
    const caps = el('span','team-caution',t('Caps Lock is on.'));
    caps.hidden = true;
    caps.setAttribute('role','status');
    const checkCaps = e => { caps.hidden = !e.getModifierState('CapsLock'); };
    input.addEventListener('keydown',checkCaps);
    input.addEventListener('keyup',checkCaps);
    input.addEventListener('blur',() => { caps.hidden = true; });
    input.form.addEventListener('submit',() => reveal(false));
    wrap.append(input,toggle);
    group.append(wrap,caps);
  }

  function field(form, text, name, type = 'text', autocomplete = 'off') {
    const group = el('div','team-field');
    const label = el('label','',text);
    const input = el('input');
    input.type = type;
    input.name = name;
    input.id = form.id + '-' + name;
    label.htmlFor = input.id;
    input.autocomplete = autocomplete;
    input.required = true;
    input.maxLength = type === 'password' ? 512 : 60;
    if (name === 'login') {
      input.autocapitalize = 'none';
      input.spellcheck = false;
      input.maxLength = 48;
    }
    if (autocomplete === 'new-password') input.minLength = 12;
    group.append(label,input);
    form.append(group);
    if (type === 'password') passwordField(group,input);
    return input;
  }
  function submit(text) {
    const b = button(text, null, 'team-primary');
    b.type = 'submit';
    return b;
  }
  function note() {
    const node = el('p','team-error');
    node.setAttribute('role','alert');
    return node;
  }
  async function act(control, error, work) {
    if (busy) return;
    busy = control.disabled = true;
    error.textContent = '';
    control.setAttribute('aria-busy','true');
    try { await work(); }
    catch (e) { error.textContent = e.message || friendly(); }
    finally {
      busy = control.disabled = false;
      control.removeAttribute('aria-busy');
    }
  }
  function credentials(form, change = false) {
    const password = field(form, t('New password'), 'password','password','new-password');
    password.placeholder = t('At least 12 characters');
    const repeat = field(form, t('Confirm password'), 'repeat','password','new-password');
    return () => {
      if (Array.from(password.value).length < 12 || new TextEncoder().encode(password.value).length > 512) {
        password.focus();
        throw new Error(friendly('password_length'));
      }
      if (repeat.value !== password.value) {
        repeat.focus();
        throw new Error(t('The two passwords do not match.'));
      }
      if (change && form.elements.current.value === password.value) throw new Error(t('Choose a different password.'));
      return password.value;
    };
  }
  function display(body, title, hint) {
    $('connectTitle').textContent = title;
    $('browserIntro').textContent = hint;
    const card = $('tokenCard');
    card.querySelector('.team-login')?.remove();
    if (mountedSpaceID) {
      const back = button(t('Back to personal space'), () => openPersonalSpace(), 'ghost space-login-back');
      back.id = 'backToPersonal';
      body.append(back);
    }
    card.append(body);
    card.classList.remove('hidden');
    document.body.classList.add('team-auth');
    document.querySelector('.sidebar').inert = true;
    document.querySelector('.topbar').inert = true;
    document.title = title + ' · coder';
    requestAnimationFrame(focus);
  }
  // A lost POST response can still leave a valid cookie. Only check the
  // session on retry. Never resend a password or a one-time link automatically.
  async function verifySignIn(username, acknowledged) {
    const check = await apiTeam('session').catch(() => null);
    if (!check || typeof check.password !== 'boolean') {
      const body = el('div','team-login');
      const retry = button(t('Check sign-in again'), async () => {
        retry.disabled = true;
        retry.textContent = t('Checking sign-in…');
        await verifySignIn(username,acknowledged);
      },'team-primary');
      retry.id = 'teamVerify';
      body.append(retry,button(t('Back to sign in'),() => restart(false,true),'ghost'));
      display(body,t('Could not confirm sign-in'),t('Check your connection. You can retry without sending your password again.'));
      return;
    }
    if (check.session && check.session !== info.session && check.user?.login === username && !check.user.issuer) {
      restart(true,true);
      return;
    }
    if (!acknowledged && invitation) {
      linkError(new Error(t('Check the link again or sign in with your new password if it was saved.')));
      return;
    }
    signIn({login:username},acknowledged ? t('Allow cookies for this site and sign in again.') : friendly());
  }
  function signIn(preview = {}, problem = '') {
    const joining = !!invitation;
    const reset = preview.purpose === 'reset';
    const title = reset ? t('Reset your password') : joining ? t('Join {team}',{team:info.name}) : t('Sign in to {team}',{team:info.name});
    const body = el('div','team-login');
    const error = note();
    let hint = '';
    if (joining) {
      hint = reset ? t('Choose a new password for {team}. Your tasks will still be here.',{team:info.name}) :
        t('Set a password for your team account.');
      if (info.user) body.append(el('p','team-signin-note',t('This will replace the current sign-in for {user}.',{user:info.user.login})));
    } else if (mark === '#sso=pending') {
      hint = t('Your request was sent. Sign in again after an administrator approves it.');
    } else if (mark === '#sso=failed') {
      error.textContent = t('Single sign-on failed. Try again or ask your administrator to check access.');
    } else if (notice === 'ended') {
      hint = linkedTask ? t('Your session ended. Sign in to reopen this task.') : t('Your session ended. Sign in again to continue.');
    } else if (notice === 'password') {
      hint = t('Password changed. Sign in again on each device.');
    } else if (notice === 'unknownChange') {
      hint = t('Your session ended. The password change could not be confirmed. Try signing in with the new password.');
    } else if (notice === 'logout') {
      hint = t('Signed out of coder on this browser.');
    } else if (linkedTask) {
      hint = t('Sign in to open the shared task.');
    }
    if (!joining && info.sso) {
      const sso = button(t('Sign in with SSO'), () => act(sso, error, async () => {
        const result = await apiTeam('sso',{task_id:linkedTask});
        location.assign(result.url);
      }), info.password ? 'secondary team-sso' : 'team-primary team-sso');
      sso.id = 'teamSSO';
      sso.prepend(icon('key'));
      body.append(sso);
      if (info.password) body.append(el('div','team-separator',t('or')));
    }
    if (info.password) {
      const form = el('form','team-form');
      form.id = 'teamLogin';
      const login = field(form,t('Username'),'login','text','username');
      login.value = preview.login || '';
      let name, password;
      if (joining) {
        login.readOnly = true;
        if (!reset) {
          name = field(form,t('Display name (optional)'),'name','text','nickname');
          name.required = false;
        }
        password = credentials(form);
      } else {
        const input = field(form,t('Password'),'password','password','current-password');
        password = () => input.value;
        const help = el('div','team-signin-note');
        help.id = 'teamRecovery';
        help.hidden = true;
        help.append(el('strong','',t('Recover your account')),
          el('p','',t('Ask the team server operator to verify your identity and send a one-time password reset link. Never share your password.')));
        if (info.sso) help.append(el('p','',t('For single sign-on, reset your password with your organization.')));
        const forgot = button(t('Forgot password?'),() => {
          help.hidden = !help.hidden;
          forgot.setAttribute('aria-expanded',String(!help.hidden));
        },'ghost team-help');
        forgot.id = 'teamForgot';
        forgot.setAttribute('aria-controls',help.id);
        forgot.setAttribute('aria-expanded','false');
        input.closest('.team-field').append(forgot);
        form.append(help);
      }
      const enter = submit(reset ? t('Reset and sign in') : joining ? t('Activate and sign in') : t('Sign in'));
      const label = enter.textContent;
      form.append(error,enter);
      form.addEventListener('input',() => { error.textContent = ''; });
      form.addEventListener('submit', event => {
        event.preventDefault();
        act(enter,error,async () => {
          const secret = password();
          const username = login.value.trim().toLowerCase();
          if (!username) {
            login.focus();
            throw new Error(t('Enter your username.'));
          }
          enter.textContent = t('Signing in…');
          const inputs = Array.from(form.elements).filter(node => node !== enter);
          for (const input of inputs) input.disabled = true;
          let acknowledged = false;
          try {
            const response = joining ?
              await apiTeam('activate',{code:invitation,name:name?.value.trim() || '',password:secret}) :
              await apiTeam('login',{login:username,password:secret});
            acknowledged = response?.ok === true;
            if (acknowledged) invitation = '';
          } catch (e) {
            if (e.code === 'invalid_invitation') return linkError(e);
            if (e.code === 'activation_saved') {
              invitation = '';
              form.reset();
              return signIn({login:username},t('Password saved. Sign in with your new password.'));
            }
            if (e.code) {
              for (const input of inputs) input.disabled = false;
              enter.textContent = label;
              if (e.code === 'invalid_login') {
                form.elements.password.value = '';
                form.elements.password.focus();
              }
              throw e;
            }
          }
          form.reset();
          enter.textContent = t('Checking sign-in…');
          await verifySignIn(username,acknowledged);
        });
      });
      body.append(form);
    } else {
      body.append(error);
    }
    if (problem) error.textContent = problem;
    if (joining) body.append(button(t('Back to sign in'), () => restart(), 'ghost'));
    display(body,title,hint);
  }
  function focus() {
    const body = $('tokenCard').querySelector('.team-login');
    (body?.querySelector('#teamSSO, input:not([readonly])') || body?.querySelector('button'))?.focus();
  }
  function linkError(e) {
    const body = el('div','team-login');
    const error = note();
    error.textContent = e.message;
    body.append(error);
    if (e.code !== 'invalid_invitation') body.append(retryButton());
    body.append(button(t('Back to sign in'), () => restart(), 'secondary'));
    display(body,t('Cannot open this link'),'');
  }
  function clearPreviousDrafts() {
    // Session storage survives account changes and back/forward navigation.
    // Keep the active session's receipts on reload, discard all older ones.
    // Account-based personal and team views use the same login. A change
    // of identity invalidates both, but never a sibling team's drafts.
    for (const id of mountedSpaceID ? [mountedSpaceID] : ['', 'personal']) {
      const owner = spaceStorageKey('coder-team-tab', id);
      if (info.session && sessionStorage.getItem(owner) === info.session) continue;
      clearSpaceTab(sessionStorage, id);
      if (info.session) sessionStorage.setItem(owner,info.session);
    }
  }
  function retryButton() {
    const retry = button(t('Retry'), async () => {
      retry.disabled = true;
      retry.textContent = t('Checking connection…');
      await bootstrap(true);
    },'team-primary');
    retry.id = 'teamRetry';
    return retry;
  }
  async function install() {
    window.addEventListener('pageshow', e => { if (e.persisted) restart(false,true); });
    window.addEventListener('storage', e => { if (e.key === changed || e.key === clientKey) restart(); });
    window.addEventListener('hashchange', () => { if (/^#(join|sso)=/.test(location.hash)) location.reload(); });
    await bootstrap(false);
  }
  async function bootstrap(retry) {
    let storage = true;
    try {
      browser = teamBrowserID(mountedSpaceID);
      storage = false;
      info = await apiTeam('session');
      if (typeof info.password !== 'boolean' || !info.name || (!info.sso && !info.password) ||
          (info.user && (!info.session || !info.expires || !info.server_time))) throw new Error();
      storage = true;
      if (!info.user && !notice && sessionStorage.getItem(spaceStorageKey('coder-team-tab'))) notice = 'ended';
      clearPreviousDrafts();
      if (info.user && !invitation && !mark.startsWith('#sso=')) {
        consolePrefs.account(info.user.id);
        // A retry after a failed bootstrap also needs to install the rest of the app.
        if (retry || window.coderI18n.resolve(consolePrefs.get('language')) !== document.documentElement.lang) {
          return restart(false, true);
        }
      }
    } catch (_) {
      const body = el('div','team-login');
      body.append(retryButton());
      if (invitation) body.append(button(t('Back to sign in'), () => restart(), 'ghost'));
      display(body,t('Team sign-in unavailable'),storage ?
        t('Allow this site to store session data in your browser, then retry.') : friendly());
      return;
    }
    if (invitation) {
      if (!info.password) {
        invitation = '';
        signIn({},t('This team requires single sign-on.'));
        return;
      }
      try {
        const preview = await apiTeam('invitation',{code:invitation});
        signIn(preview);
      } catch (e) { linkError(e); }
      return;
    }
    if (!info.user || mark.startsWith('#sso=')) {
      signIn();
      return;
    }
    state.token = 'team-managed';
    document.body.dataset.teamRole = info.user.role;
    installTools();
    // Use the server clock. Never extend the session on activity or keep
    // an unsent draft for whoever signs in next.
    clockOffset = info.server_time * 1000 - Date.now();
    const lifetime = Math.max(0, (info.expires - info.server_time) * 1000);
    window.setTimeout(warnBeforeExpiry,Math.max(0,lifetime - 5 * 60 * 1000));
    window.setTimeout(() => restart(false,true,'ended'),lifetime);
  }
  function warnBeforeExpiry() {
    if (leaving) return;
    const bar = el('div','team-expiry');
    const notice = el('span','',t('Your session ends at {time}. Save any unsent text before signing in again.',{time:fmtTime(info.expires)}));
    notice.setAttribute('role','status');
    const dismiss = button('',() => bar.remove(),'icon-action');
    dismiss.setAttribute('aria-label',t('Dismiss'));
    dismiss.append(icon('close'));
    bar.append(icon('lock'),notice,dismiss);
    document.querySelector('.topbar').after(bar);
  }

  function dialog(id, title, small = false) {
    const box = el('dialog','team-dialog' + (small ? ' team-compact' : ''));
    box.id = id;
    box.setAttribute('aria-labelledby', id + 'Heading');
    const header = el('div','team-title');
    const heading = el('h2','',title);
    heading.id = id + 'Heading';
    const close = button('', () => box.close(), 'icon-action');
    close.setAttribute('aria-label', t('Close'));
    close.append(icon('close'));
    header.append(heading,close);
    box.append(header);
    document.body.append(box);
    return box;
  }
  function copy(text, label = t('Copy invitation link')) {
    const btn = button(label, async () => {
      try {
        await navigator.clipboard.writeText(text);
        btn.textContent = t('Copied');
        btn.prepend(icon('check'));
      } catch (_) {
        btn.textContent = t('Select and copy the link');
        const input = btn.closest('.team-copy')?.querySelector('input');
        input?.select();
      }
      window.setTimeout(() => { btn.textContent = label; btn.prepend(icon('copy')); }, 2600);
    }, 'secondary');
    btn.prepend(icon('copy'));
    return btn;
  }
  function accountName(user) {
    const name = el('span','team-name');
    name.append(el('strong','',user.name),el('span','muted',user.issuer ? t('Single sign-on') + ' · ' + new URL(user.issuer).hostname : '@' + user.login));
    return name;
  }
  function avatar(user) {
    const item = el('span','team-avatar',Array.from(user.name)[0].toUpperCase());
    item.setAttribute('aria-hidden','true');
    return item;
  }
  function rolePicker(form,value) {
    const group = el('fieldset','team-roles');
    group.append(el('legend','',t('Team role')));
    const choices = el('div');
    const desc = el('p','muted');
    desc.setAttribute('aria-live','polite');
    const update = selected => {
      desc.textContent = {
        viewer:t('Can read shared tasks and download their files.'),
        member:t('Can also create private tasks and work on collaborative tasks.'),
        admin:t('Can also manage members, review activity and approve collaborative tasks. Private tasks stay private.'),
      }[selected];
    };
    for (const v of ['viewer','member','admin']) {
      const label = el('label');
      const input = el('input');
      input.type = 'radio';
      input.name = 'role';
      input.value = v;
      input.checked = v === value;
      input.addEventListener('change', () => update(v));
      label.append(input,el('span','',role(v)));
      choices.append(label);
    }
    update(value);
    group.append(choices,desc);
    form.append(group);
    return () => form.elements.role.value;
  }
  let tab = 'account';
  let body;
  let tabs;
  let view = 0;
  let roster = [];
  let search = '';
  function section(title, back) {
    view++;
    const content = el('div','team-section');
    if (title) {
      const row = el('div','team-row');
      const btn = button(t('Back'),back,'ghost team-back');
      btn.prepend(icon('more'));
      row.append(btn,el('h3','',title));
      content.append(row);
    }
    body.replaceChildren(content);
    body.scrollTop = 0;
    return content;
  }
  function footer(content, ...buttons) {
    const actions = el('div','team-actions');
    actions.append(...buttons);
    content.append(actions);
  }
  async function endSignIn(action, body) {
    try {
      await apiTeam(action,body);
    } catch (e) {
      if (e.code || leaving) throw e;
      // A lost response does not prove a password change. Discard the old
      // workspace if the session ended, and never replay a credential change.
      const current = await apiTeam('session').catch(() => null);
      if (!current || typeof current.password !== 'boolean' || current.session === info.session) {
        throw new Error(action === 'logout' ? t('Could not confirm sign-out. Check your connection and sign out again.') :
          t('Could not confirm the password change. Check your connection and sign in again.'));
      }
      if (current.user) return restart();
      if (action === 'password') return restart(true,false,'unknownChange');
    }
    restart(true,false,action);
  }
  function account() {
    const content = section();
    const me = info.user;
    const row = el('div','team-profile');
    row.append(avatar(me),accountName(me),el('span','team-pill',role(me.role)));
    content.append(row);
    const details = el('dl','team-facts');
    function line(key, value) {
      details.append(el('dt','muted',key),el('dd','',value));
    }
    line(t('Team'),info.name);
    line(t('Username'),me.login);
    line(t('Signed in with'),me.issuer || t('Password'));
    line(t('Session expires'),fmtTime(info.expires));
    const error = note();
    content.append(details,error);
    if (me.issuer) content.append(el('p','muted',t('Signing out here keeps your identity provider session active.')));
    const out = button(t('Sign out'),() => act(out,error,() => endSignIn('logout',{})),'secondary team-danger');
    out.id = 'teamLogout';
    const devices = button(t('Signed-in devices'),sessions);
    devices.id = 'teamSessions';
    devices.prepend(icon('device'));
    const controls = [devices];
    if (!me.issuer) controls.push(button(t('Change password'),changePassword,'secondary'));
    footer(content,...controls,out);
  }
  async function sessions() {
    const content = section(t('Signed-in devices'), () => {
      account();
      $('teamSessions').focus();
    });
    const version = view;
    const list = el('div','team-list team-sessions');
    const message = el('p','muted',t('Loading…'));
    message.setAttribute('role','status');
    const error = note();
    const actions = el('div','team-actions');
    const refresh = button(t('Refresh'),() => act(refresh,error,load));
    const back = content.querySelector('.team-back');
    content.append(list,message,error,actions);
    back.focus();
    function confirm(control, device) {
      if (busy) return;
      const box = el('div','team-confirm');
      const action = device ? t('Sign out this device?') : t('Sign out all other devices?');
      const cancel = button(t('Cancel'),() => {
        box.remove();
        list.inert = actions.hidden = false;
        control.focus();
      });
      cancel.id = 'teamCancelEndSession';
      const problem = note();
      const end = button(t('Sign out'),() => act(end,problem,async () => {
        cancel.disabled = true;
        try {
          const result = await apiTeam('end-sessions',device ? {id:device.id} : {others:true});
          if (version !== view) return;
          box.remove();
          list.inert = actions.hidden = false;
          render(result);
          message.textContent = device ? t('Device signed out.') : t('All other devices signed out.');
          refresh.focus();
        } finally { cancel.disabled = false; }
      }),'secondary team-danger');
      box.setAttribute('role','group');
      box.setAttribute('aria-label',action);
      box.append(el('strong','',action));
      if (device) box.append(el('p','muted',summary(device)));
      box.append(el('p','muted',t('This browser stays signed in. Running tasks will continue.')),problem);
      footer(box,cancel,end);
      list.inert = actions.hidden = true;
      actions.before(box);
      cancel.focus();
    }
    const label = device => device.agent || t('Browser');
    const signedIn = device => t('Signed in {when}',{when:fmtTime(device.signed_in,true)});
    const summary = device => label(device) + ' · ' + signedIn(device);
    function render({devices}) {
      if (version !== view) return;
      list.replaceChildren();
      actions.replaceChildren(refresh);
      message.textContent = devices.length === 1 ? t('Only this browser is signed in.') :
        t('Each sign-in is listed separately, even on the same computer.');
      for (const device of devices) {
        const row = el('div','team-row team-device');
        const text = el('div','team-name');
        text.append(el('strong','',label(device)),
          el('span','muted',signedIn(device)));
        row.append(icon('device'),text);
        if (device.current) {
          row.append(el('span','team-pill',t('This browser')));
        } else {
          const end = button(t('Sign out'),() => confirm(end,device),'ghost team-danger');
          end.setAttribute('aria-label',t('Sign out') + ' · ' + summary(device));
          row.append(end);
        }
        list.append(row);
      }
      if (devices.length > 2) {
        const others = button(t('Sign out other devices'),() => confirm(others),'secondary team-danger');
        others.id = 'teamEndOthers';
        actions.prepend(others);
      }
    }
    async function load() { render(await apiTeam('sessions')); }
    try { await load(); }
    catch (e) {
      message.textContent = '';
      error.textContent = e.message;
      actions.append(refresh);
    }
  }
  function changePassword() {
    const content = section(t('Change password'),account);
    const form = el('form','team-form');
    form.id = 'teamChange';
    const current = field(form,t('Current password'),'current','password','current-password');
    const password = credentials(form,true);
    const error = note();
    const apply = submit(t('Save and sign out'));
    form.append(el('p','muted',t('This signs you out on all devices.')),error);
    footer(form, button(t('Cancel'),account), apply);
    form.addEventListener('submit',e => {
      e.preventDefault();
      act(apply,error,async () => {
        const change = {current:current.value,password:password()};
        const controls = Array.from(form.elements).filter(node => node !== apply);
        for (const control of controls) control.disabled = true;
        try {
          await endSignIn('password',change);
          form.reset();
        } catch (e) {
          for (const control of controls) control.disabled = false;
          if (e.code === 'invalid_login') {
            current.value = '';
            current.focus();
            throw new Error(t('Check your current password.'));
          }
          throw e;
        }
      });
    });
    content.append(form);
    current.focus();
  }
  function showInvitation(result) {
    const content = section();
    content.append(el('h3','',t('Invitation ready')),el('p','muted',t('Send this private link to the intended person only. It works once within 24 hours.')));
    const line = el('div','team-copy');
    const url = el('input');
    url.readOnly = true;
    url.setAttribute('aria-label',t('Invitation link'));
    url.id = 'teamInviteURL';
    url.value = result.invite;
    url.addEventListener('click', () => url.select());
    line.append(url,copy(result.invite));
    content.append(line,el('p','muted',t('You cannot reopen this link here. Generating a new one cancels the previous invitation.')));
    footer(content,button(t('Done'),members,'team-primary'));
    line.querySelector('button').focus();
  }
  function invite() {
    const content = section(t('Invite member'),members);
    const form = el('form','team-form');
    form.id = 'teamInvite';
    const login = field(form,t('Username'),'login');
    login.placeholder = t('2–48 lowercase letters, numbers, dots, hyphens or underscores');
    const name = field(form,t('Display name (optional)'),'name');
    name.required = false;
    const selected = rolePicker(form,'member');
    const error = note();
    form.append(error);
    const save = submit(t('Create invitation link'));
    footer(form,button(t('Cancel'),members),save);
    form.addEventListener('submit',e => {
      e.preventDefault();
      const value = login.value.trim().toLowerCase();
      if (!/^[a-z0-9][a-z0-9_.-]{1,47}$/.test(value)) {
        login.focus();
        error.textContent = t('Start with a letter or number and use 2–48 lowercase letters, numbers, dots, hyphens or underscores.');
        return;
      }
      const at = view;
      act(save,error,async () => {
        const result = await apiTeam('invite',{login:value,name:name.value.trim(),role:selected()});
        if (view === at) showInvitation(result);
      });
    });
    content.append(form);
    login.focus();
  }

  function status(a) {
    if (a.status === 'invited' && a.expires * 1000 <= Date.now() + clockOffset) return t('Expired');
    return ({recovering:t('Awaiting activation'),active:t('Active'),pending:t('Pending approval'),disabled:t('Disabled'),invited:t('Invited')})[a.status];
  }
  function member(user) {
    const content = section(user.status === 'pending' ? t('Review access request') : t('Member details'),members);
    const row = el('div','team-profile');
    row.append(avatar(user),accountName(user),el('span','team-pill',status(user)));
    content.append(row);
    if (user.issuer) {
      const list = el('dl','team-facts');
      list.append(el('dt','muted',t('Issuer')),el('dd','',user.issuer),el('dt','muted',t('Subject')),el('dd','',user.subject));
      content.append(list);
      if (user.status === 'pending') content.append(el('p','team-caution',t('Check the issuer and subject before granting access. Display names can be identical.')));
    }
    if (user.expires) content.append(el('p','muted',t('Link expires {when}',{when:fmtTime(user.expires)})));
    if (user.last_login) content.append(el('p','muted',t('Last sign-in {when}',{when:fmtTime(user.last_login)})));
    const form = el('form','team-form');
    form.id = 'teamMember';
    content.append(form);
    const available = user.issuer ? user.issuer === info.issuer : info.password;
    const canEdit = available && !['invited','recovering'].includes(user.status);
    const selected = canEdit ? rolePicker(form,user.role) : () => user.role;
    const error = note();
    const actions = el('div','team-actions team-member-actions');
    const check = el('div','team-confirm');
    check.hidden = true;
    function action(id, title, help, primary = false) {
      const control = button(title, () => {
        const desired = selected();
        const withRole = ['approve','enable','role'].includes(id);
        if (id === 'role' && desired === user.role) {
          error.textContent = t('Choose a different role first.');
          return;
        }
        error.textContent = '';
        const payload = {id:user.id,revision:user.revision,action:id};
        if (withRole) payload.role = desired;
        const at = view;
        const commit = button(t('Confirm'), () => act(commit,error,async () => {
          const result = await apiTeam('member',payload);
          if (user.id === info.user.id) return restart(true);
          if (view !== at) return;
          if (result.invite) showInvitation(result);
          else await members();
        }),['disable','cancel'].includes(id) ? 'team-danger' : 'team-primary');
        commit.id = 'teamConfirm';
        const cancel = button(t('Cancel'),() => {
          check.replaceChildren();
          check.hidden = true;
          actions.hidden = false;
          form.querySelector('fieldset')?.removeAttribute('disabled');
          control.focus();
        });
        check.replaceChildren(el('strong','',title + ' · ' + (withRole ? role(desired) : user.login)),el('p','muted',help));
        footer(check,cancel,commit);
        check.hidden = false;
        actions.hidden = true;
        form.querySelector('fieldset')?.setAttribute('disabled','');
        cancel.focus();
      }, primary ? 'team-primary' : 'secondary' + (['disable','cancel'].includes(id) ? ' team-danger' : ''));
      control.dataset.memberAction = id;
      actions.append(control);
    }
    if (user.status === 'recovering') {
      form.append(el('p','muted',t('Only the server operator can issue this activation link.')));
    } else if (user.status === 'invited') {
      action('cancel',t('Cancel invitation'),t('The invitation link will stop working.'));
      if (available) action('renew',t('Renew invitation'),t('The previous link will stop working.'),true);
    } else if (user.status === 'pending') {
      action('disable',t('Decline'),t('This identity will be blocked until enabled.'));
      if (available) action('approve',t('Approve access'),t('This member can sign in with the selected role.'),true);
    } else if (user.status === 'active') {
      action('disable',t('Disable account'),t('Signs out all devices and blocks future sign-ins. Tasks are preserved.'));
      action('revoke',t('Sign out all devices'),t('Ends all current sessions. The member can sign in again.'));
      if (available) action('role',t('Change role'),t('This change takes effect immediately and ends all current sessions.'),true);
    } else if (available) {
      action('enable',t('Enable account'),t('This member can sign in with the selected role.'),true);
    }
    if (!available) form.append(el('p','muted',t('This sign-in method is disabled on the server.')));
    form.append(actions,check,error);
    form.addEventListener('submit',e => e.preventDefault());
  }

  async function members() {
    const content = section();
    content.append(el('p','muted',t('Loading…')));
    let result;
    try { result = await apiTeam('members'); }
    catch (e) { content.replaceChildren(el('p','team-error',e.message),button(t('Retry'),members)); return; }
    if (!content.isConnected) return;
    info.issuer = result.issuer;
    roster = result.members;
    const count = roster.filter(u => u.status === 'pending').length;
    const controls = el('div','team-row team-roster-tools');
    const filter = el('input');
    filter.type = 'search';
    filter.placeholder = t('Search by name or username');
    filter.setAttribute('aria-label',filter.placeholder);
    filter.value = search;
    controls.append(filter);
    if (info.password) {
      const add = button(t('Invite member'),invite,'team-primary');
      add.id = 'teamAdd';
      add.prepend(icon('plus'));
      controls.append(add);
    }
    const stat = el('p','muted team-count');
    const list = el('div','team-list');
    function render() {
      search = filter.value;
      const q = search.toLowerCase().trim();
      list.replaceChildren();
      const users = roster.filter(u => [u.name,u.login,role(u.role),status(u),u.subject].some(s => s?.toLowerCase().includes(q)));
      stat.textContent = t('{count} accounts',{count:users.length});
      if (count && !q) stat.textContent += ' · ' + t('{count} pending approval',{count});
      for (const user of users) {
        const row = button('',() => member(user),'ghost team-person');
        row.dataset.account = user.login;
        row.append(avatar(user),accountName(user));
        const scope = el('span','team-person-role',role(user.role));
        if (user.status !== 'active') scope.append(el('small',user.status,status(user)));
        row.append(scope,icon('more'));
        list.append(row);
      }
      if (!users.length) list.append(el('p','muted',t('No matches. Try a different search.')));
    }
    filter.addEventListener('input',render);
    render();
    content.replaceChildren(controls,stat,list);
  }
  function describe(event) {
    const name = event.action;
    const parts = name.split('.');
    const last = parts.at(-1);
    const messages = {
      'space.create':t('Create team space'), 'account.recover':t('Local account activation'), 'account.activate':t('Account activated'),
      'session.end_other':t('Sign out a device'), 'session.end_others':t('Sign out other devices'),
      'session.login':t('Sign in'), 'session.logout':t('Sign out'), 'account.password':t('Change password'),
      'member.renew':t('Renew invitation'),'member.cancel':t('Cancel invitation'),'member.revoke':t('Sign out all devices'),
      'member.disable':t('Disable account'),'sso.request':t('Single sign-on request'),
      'task.upload':t('Upload file'),'task.reserve':t('Private workspace reserved'),'task.create':t('New task'),
      'task.resume':t('Approval response'),'task.reconcile':t('Review execution result'),'task.stop':t('Stop task'),
      'task.question':t('Ask a question'),'task.revise':t('Follow-up message'),'task.brief':t('Update task requirements'),
      'task.logs.pause':t('Change log settings'),'task.logs.clear':t('Clear model logs'),
      'task.archive':t('Archive session'),'task.unarchive':t('Unarchive session'),
      'task.message.edit':t('Edit queued message'),'task.message.cancel':t('Cancel queued message'),
    };
    if (name.startsWith('task.share.')) return t('Task access') + ' · ' + sharing(last);
    if (role(last)) {
      const action = {invite:t('Invite member'),role:t('Change role'),approve:t('Approve access'),enable:t('Enable account')}[parts.at(-2)];
      if (action) return action + ' · ' + role(last);
    }
    return messages[name] || name;
  }
  function eventRow(event) {
    const row = el('div','team-event');
    const meta = el('div','team-event-text');
    const who = event.account ? '@' + event.actor : event.actor === 'guest' ? t('Guest') : event.actor === 'host' ? t('Server operator') : event.actor;
    meta.append(el('strong','',describe(event)),el('span','muted',who + (event.resource && event.resource !== event.actor ? ' → ' + event.resource : '')));
    const outcome = el('div','team-result');
    const label = {ok:t('Success'),requested:t('Requested'),denied:t('Denied'),private:t('Only me'),unknown:t('Unknown')}[event.result]
      || event.result.replace(/^http_/,'HTTP ');
    outcome.append(el('span',/^(denied|http_[45])/.test(event.result) ? 'team-caution' : '',label),el('time','muted',fmtTime(event.at)));
    row.append(meta,outcome);
    return row;
  }
  async function events() {
    const content = section();
    const caption = el('p','muted',t('HTTP status describes request handling. Check the task for the actual execution result.'));
    const list = el('div','team-events');
    const error = note();
    let before;
    async function load() {
      const result = await apiTeam('events' + (before ? '?before=' + before : ''));
      if (!content.isConnected) return;
      for (const event of result.events) list.append(eventRow(event));
      before = result.events.at(-1)?.seq;
      more.hidden = result.events.length !== 50;
      if (!list.children.length) list.append(el('p','muted',t('No activity yet.')));
    }
    const more = button(t('Load earlier activity'), () => act(more,error,load));
    content.append(caption,list,error,more);
    more.hidden = true;
    try { await load(); }
    catch (e) { error.textContent = e.message; more.hidden = false; }
  }
  function select(next) {
    tab = next;
    for (const btn of tabs.children) btn.setAttribute('aria-pressed',String(btn.dataset.tab === tab));
    ({account,members,events})[tab]();
  }
  function settings(page) {
    if (!info.user || panel.open) return;
    showNavigation(false);
    search = '';
    select(!accountSpace && info.user.role === 'admin' && ['members','events'].includes(page) ? page : 'account');
    panel.showModal();
  }
  function buildPanel() {
    panel = dialog('teamPanel', t('Team and account'));
    tabs = el('div','team-tabs');
    tabs.setAttribute('role','group');
    tabs.setAttribute('aria-label',t('Team and account'));
    const options = {account:t('My account')};
    if (!accountSpace && info.user.role === 'admin') Object.assign(options,{members:t('Members'),events:t('Activity log')});
    for (const [name,title] of Object.entries(options)) {
      const btn = button(title, () => select(name),'ghost');
      btn.dataset.tab = name;
      tabs.append(btn);
    }
    tabs.hidden = tabs.children.length === 1;
    body = el('div','team-body');
    panel.append(tabs,body);
    panel.addEventListener('cancel', event => {
      const cancel = $('teamCancelEndSession');
      if (!cancel) return;
      event.preventDefault();
      cancel.click();
    });
    panel.addEventListener('close', () => {
      view++;
      body.replaceChildren();
      roster = [];
      search = '';
    });
  }
  function showAccess() {
    const detail = state.selectedDetail;
    const a = detail?.team;
    if (accountSpace || !a || share.open) return;
    const task = detail.task_id;
    share.dataset.task = task;
    const content = el('div','team-section');
    const summary = el('p','muted',a.mine ? t('You own this task.') : t('Shared by {name}',{name:a.name}));
    content.append(summary);
    const form = el('form','team-form');
    const choices = el('div','team-list');
    const help = {
      private:t('Only you can see this conversation, its files and the model logs.'),
      read:t('All active members can read the entire conversation and download files. Model logs stay private.'),
      edit:t('Members can also send messages and change task requirements. Only the owner and admins can approve or stop runs. Viewers can only read.'),
    };
    const save = submit(t('Save changes'));
    save.disabled = true;
    let selected = a.sharing;
    for (const key of ['private','read','edit']) {
      if (!a.manage && key !== a.sharing) continue;
      const row = el(a.manage ? 'label' : 'div','team-option');
      const text = el('span');
      text.append(el('strong','',sharing(key)),el('span','muted',help[key]));
      if (a.manage) {
        const input = el('input');
        input.type = 'radio';
        input.name = 'sharing';
        input.value = key;
        input.checked = key === a.sharing;
        input.addEventListener('change',() => { selected = key; save.disabled = key === a.sharing; });
        row.append(input);
      }
      row.append(text);
      choices.append(row);
    }
    form.append(choices);
    if (a.sharing !== 'private') {
      const line = el('div','team-copy');
      const url = el('input');
      url.readOnly = true;
      url.setAttribute('aria-label',t('Task link'));
      url.addEventListener('click', () => url.select());
      url.value = location.origin + spaceMount(mountedSpaceID) + '/coder/console/#tasks/' + encodeURIComponent(task);
      line.append(url,copy(url.value,t('Copy task link')));
      form.append(line);
    }
    const error = note();
    form.append(error);
    if (a.manage) footer(form,button(t('Cancel'),() => share.close()),save);
    form.addEventListener('submit', e => {
      e.preventDefault();
      if (!a.manage || save.disabled || task !== state.selected) return;
      act(save,error,async () => {
        const next = await apiTeam('share',{task_id:task,revision:a.revision,sharing:selected});
        if (task === state.selected && state.selectedDetail?.task_id === task) {
          state.selectedDetail.team = next;
          const item = state.tasks.find(row => row.task_id === task);
          if (item) item.team = next;
          renderDetail();
          share.close();
          showChatNotice(sharing(next.sharing));
        }
        refreshTasks();
      });
    });
    content.append(form);
    share.querySelector('.team-body').replaceChildren(content);
    share.showModal();
  }
  function update(detail) {
    if (!info.user) return;
    const a = detail?.team;
    const doc = document.body;
    if (share.open && share.dataset.task !== detail?.task_id) share.close();
    doc.dataset.teamWrite = String(!!a?.write);
    doc.dataset.teamDecide = String(!!a?.approve);
    doc.dataset.teamManage = String(!!a?.manage);
    doc.dataset.teamMine = String(!!a?.mine);
    const access = $('teamAccess');
    access.hidden = !a || accountSpace;
    if (!a) {
      share.close();
      return;
    }
    if (!a.approve && $('decisionDialog').open) $('decisionDialog').close();
    const label = a.mine ? sharing(a.sharing) : t('Shared by {name}', {name:a.name});
    if (access.title !== label) {
      access.title = label;
      access.setAttribute('aria-label',t('Task access') + ' · ' + label);
      access.replaceChildren(icon(a.sharing === 'private' ? 'lock' : 'group'),el('span','',label));
    }
    const status = $('teamReadOnly');
    const pending = (state.statuses.get(detail.task_id)?.pending || []).length > 0;
    status.hidden = a.write && (!pending || a.approve);
    status.textContent = !a.approve && pending ?
      t('Waiting for the owner or an administrator to review this action.') :
      t('Read-only access. You can review the conversation and download files.');
  }

  function projects() {
    if (!canCreate() || !info.projects?.length) return;
    document.body.classList.add('team-projects');
    const box = dialog('teamProjects',t('Choose a team project'),true);
    const content = el('div','team-body');
    box.append(content);
    $('projectToggle').addEventListener('click',e => {
      e.preventDefault();
      e.stopImmediatePropagation();
      const list = el('div','team-section');
      list.append(el('p','muted',t('Each task gets a new, isolated copy of the selected repository.')));
      for (const source of ['',...info.projects]) {
        const choice = button('',() => {
          $('quickSource').value = source;
          rememberQuickDraft();
          updateQuickContext();
          updateQuickSubmit();
          box.close();
          $('quickPrompt').focus();
        },'ghost team-person');
        const label = el('span','team-name');
        label.append(el('strong','',source ? gitProjectName(source) : t('Blank workspace')));
        if (source) label.append(el('span','muted',source));
        choice.append(label);
        if (source === $('quickSource').value) choice.append(icon('check'));
        list.append(choice);
      }
      content.replaceChildren(list);
      box.showModal();
    },true);
  }
  function installTools() {
    buildPanel();
    const me = info.user;
    const menu = button('',settings,'nav-link team-menu');
    menu.id = 'teamAccount';
    menu.setAttribute('aria-haspopup','dialog');
    menu.title = t('Team and account');
    const who = el('span','team-name');
    who.append(el('strong','',me.name),el('span','muted',info.name + ' · ' + role(me.role)));
    menu.append(avatar(me),who,icon('more'));
    document.querySelector('.sidebar-tools').prepend(menu);
    const access = button('',showAccess,'ghost');
    access.id = 'teamAccess';
    access.hidden = true;
    access.setAttribute('aria-haspopup','dialog');
    $('taskContextToggle').before(access);
    share = dialog('teamShare',t('Task access'),true);
    share.append(el('div','team-body'));
    const status = el('div','team-read-only');
    status.id = 'teamReadOnly';
    status.setAttribute('role','status');
    status.hidden = true;
    $('revisionForm').before(status);
    const title = document.querySelector('.home-hero > h2');
    const help = document.querySelector('.home-hero > p');
    if (canCreate()) {
      help.textContent = accountSpace ? t('Only you can open these tasks. They run on {name} using its model and permissions.',{name:info.name}) :
        t('New tasks are private. Share a conversation when you are ready to work together.');
      if (!accountSpace) projects();
      const model = el('span','team-model');
      model.id = 'teamModel';
      $('quickSubmit').before(model);
      if (hasSpaceHost() && info.user.role === 'admin') {
        const configure = button(t('Set up a team model'));
        configure.id = 'spaceModelSetup';
        $('setupNotice').append(configure);
      }
    } else if (accountSpace) {
      title.textContent = t('Personal space');
      help.textContent = t('Your viewer role allows reading existing tasks only.');
    } else {
      title.textContent = t('Shared with you');
      help.textContent = t('Select a shared task to read its conversation and download files.');
      const open = button(t('Browse shared tasks'),() => $('openSearch').click(),'secondary team-browse');
      help.after(open);
    }
    update();
  }
  function service(info) {
    const model = $('teamModel');
    if (!model) return;
    model.textContent = info.model_setup_required ? t('Model unavailable') : shortModel(info.default_model || '');
    model.title = info.default_model || '';
    $('setupNotice').classList.toggle('hidden', !info.model_setup_required);
    $('setupNotice').querySelector('span').textContent = $('spaceModelSetup') ?
      t('This team needs a model before starting its first task.') : t('Ask your server operator to configure a team model.');
    updateQuickStart();
  }
  return {install, send, focus, update, service, settings, canCreate, icon, sharing,
    space: () => ({id:mountedSpaceID, name:info.name, account:info.user?.login, role:role(info.user?.role)}),
    online:() => reachable, managed:() => true, presentPreset:() => null, reject:() => restart()};
}
