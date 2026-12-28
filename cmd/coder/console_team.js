'use strict';

// Only loaded by the dedicated team listener. Consume the one-use invitation
// before installing the hash router. Neither credentials nor invitation links
// are kept in browser storage, request URLs or the console's draft cache.
function createTeamLogin() {
  const prefix = '/coder/team/';
  const mark = location.hash;
  const linkedTask = /^#tasks\/(task-[0-9a-f]{24})$/.exec(mark)?.[1];
  let invitation = mark.startsWith('#join=') ? mark.slice(6) : '';
  if (invitation || mark.startsWith('#sso=')) history.replaceState(null, '', location.pathname);
  const changed = 'coder-team-session-change';
  const clientKey = 'coder-team-browser';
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
  const fmtTime = n => n ? new Date(n * 1000).toLocaleString(document.documentElement.lang, {
    month:'short',day:'numeric',hour:'2-digit',minute:'2-digit',hour12:false,
  }) : '—';
  const friendly = code => ({
    access_denied:t('You no longer have permission for this action.'),
    invalid_login:t('Check the username and password or contact your administrator.'),
    invalid_request:t('Check the fields and try again.'),
    password_length:t('Use at least 12 characters and at most 512 bytes.'),
    invalid_invitation:t('This invitation has expired or was already used. Ask for a new link.'),
    account_changed:t('The username is taken or another admin made a change. Refresh and try again.'),
    last_admin:t('Keep at least one active administrator who can sign in.'),
    member_limit:t('Too many pending requests. Ask an administrator to review them.'),
    try_later:t('Too many attempts. Try again in a minute.'),
    not_found:t('This item is no longer available.'),
  })[code] || t('Could not reach the team service. Try again.');

  function restart(broadcast = false, preserve = false) {
    if (leaving) return;
    leaving = true;
    state.connection.abort();
    document.body.inert = true;
    document.body.classList.add('team-leaving');
    if (broadcast) {
      try { localStorage.setItem(changed, crypto.randomUUID()); } catch (_) {}
    }
    history.replaceState(null, '', location.pathname + (preserve && linkedTask ? mark : ''));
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
      res = await fetch(url, {...init, headers, cache:'no-store', credentials:'same-origin', redirect:'error'});
    } catch (e) {
      if (e instanceof TypeError && !init.signal?.aborted) connection(false);
      throw e;
    }
    connection(true);
    if (res.status === 401 && info.user && url.pathname !== prefix + 'login' && url.pathname !== prefix + 'password') restart();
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
    let res, data;
    try {
      res = await send(prefix + path, options);
      data = await res.json();
    } catch (_) { throw new Error(friendly()); }
    if (!res.ok) throw new Error(friendly(data.code));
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
  function field(form, text, name, type = 'text', autocomplete = 'off') {
    const label = el('label','team-field',text);
    const input = el('input');
    input.type = type;
    input.name = name;
    input.id = form.id + '-' + name;
    input.autocomplete = autocomplete;
    input.required = true;
    input.maxLength = type === 'password' ? 512 : 60;
    if (name === 'login') {
      input.autocapitalize = 'none';
      input.spellcheck = false;
      input.maxLength = 48;
    }
    if (autocomplete === 'new-password') input.minLength = 12;
    label.append(input);
    form.append(label);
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
  function signIn(account, problem) {
    const card = $('tokenCard');
    const joining = !!invitation;
    const title = $('connectTitle');
    const intro = $('browserIntro');
    title.textContent = joining ? t('Join {team}',{team:info.name}) : t('Sign in to {team}',{team:info.name});
    intro.textContent = joining ? t('Set a password for your team account.') :
      t('Use the account your team administrator approved.');
    const body = el('div','team-login');
    const error = note();
    if (mark === '#sso=pending') {
      intro.textContent = t('Your request was sent. Sign in again after an administrator approves it.');
    } else if (mark === '#sso=failed') {
      error.textContent = t('Single sign-on failed. Try again or ask your administrator to check access.');
    }
    if (!joining && info.sso) {
      const sso = button(t('Continue with single sign-on'), () => act(sso, error, async () => {
        const result = await apiTeam('sso',{task_id:linkedTask});
        location.assign(result.url);
      }), info.password ? 'secondary team-sso' : 'team-primary team-sso');
      sso.id = 'teamSSO';
      sso.prepend(icon('key'));
      body.append(sso);
      if (info.password) body.append(el('div','team-separator',t('or')));
    }
    if (problem) {
      intro.textContent = '';
      error.textContent = problem;
    } else if (info.password) {
      const form = el('form','team-form');
      form.id = 'teamLogin';
      let username, password;
      if (joining) {
        const login = field(form,t('Username'),'login','text','username');
        login.value = account;
        login.readOnly = true;
        username = field(form,t('Display name (optional)'),'name','text','nickname');
        username.required = false;
        password = credentials(form);
      } else {
        username = field(form,t('Username'),'login','text','username');
        const input = field(form,t('Password'),'password','password','current-password');
        password = () => input.value;
      }
      const enter = submit(joining ? t('Activate and sign in') : t('Sign in'));
      form.append(enter);
      form.addEventListener('submit', event => {
        event.preventDefault();
        act(enter, error, async () => {
          const secret = password();
          if (joining) {
            await apiTeam('activate',{code:invitation,name:username.value.trim(),password:secret});
            invitation = '';
          } else {
            await apiTeam('login',{login:username.value.trim().toLowerCase(),password:secret});
          }
          form.reset();
          restart(true,true);
        });
      });
      body.append(form);
    } else if (joining) {
      error.textContent = t('This team requires single sign-on.');
    }
    body.append(error);
    if (joining) body.append(button(t('Back to sign in'), () => restart(), 'ghost'));
    card.append(body);
    card.classList.remove('hidden');
    document.body.classList.add('team-auth');
    document.querySelector('.sidebar').inert = true;
    document.querySelector('.topbar').inert = true;
    document.title = title.textContent + ' · coder';
    requestAnimationFrame(focus);
  }
  function focus() {
    $('tokenCard').querySelector('.team-login :is(input:not([readonly]),button)')?.focus();
  }
  function clearPreviousDrafts() {
    // Session storage survives account changes and back/forward navigation.
    // Keep the active session's receipts on reload, discard all older ones.
    const owner = 'coder-team-tab';
    if (info.session && sessionStorage.getItem(owner) === info.session) return;
    for (const key of Object.keys(sessionStorage)) if (key.startsWith('coder-')) sessionStorage.removeItem(key);
    if (info.session) sessionStorage.setItem(owner,info.session);
  }
  async function install() {
    window.addEventListener('pageshow', e => { if (e.persisted) restart(); });
    window.addEventListener('storage', e => { if (e.key === changed || e.key === clientKey) restart(); });
    window.addEventListener('hashchange', () => { if (/^#(join|sso)=/.test(location.hash)) location.reload(); });
    try {
      browser = localStorage.getItem(clientKey);
      if (!/^[a-f0-9]{64}$/.test(browser || '')) {
        browser = Array.from(crypto.getRandomValues(new Uint8Array(32)), n => n.toString(16).padStart(2,'0')).join('');
        localStorage.setItem(clientKey,browser);
      }
      info = await apiTeam('session');
      clearPreviousDrafts();
      if (info.user && !invitation && !mark.startsWith('#sso=')) {
        consolePrefs.account(info.user.id);
        // Only a different account language needs fresh static markup.
        if (window.coderI18n.resolve(consolePrefs.get('language')) !== document.documentElement.lang) {
          return restart(false, true);
        }
      }
    } catch (_) {
      $('connectTitle').textContent = t('Team sign-in unavailable');
      $('browserIntro').textContent = t('Allow site storage and check the team server before retrying.');
      const retry = button(t('Retry'),() => location.reload());
      retry.classList.add('team-login');
      $('tokenCard').append(retry);
      $('tokenCard').classList.remove('hidden');
      document.body.classList.add('team-auth');
      return;
    }
    if (invitation && info.password) {
      try { signIn((await apiTeam('invitation',{code:invitation})).login); }
      catch (e) { signIn('', e.message); }
      return;
    }
    if (!info.user || invitation || mark.startsWith('#sso=')) {
      signIn();
      return;
    }
    state.token = 'team-managed';
    document.body.dataset.teamRole = info.user.role;
    installTools();
    // A workstation clock ahead of the server must not force a reload loop.
    clockOffset = info.server_time * 1000 - Date.now();
    window.setTimeout(() => restart(), Math.max(0, (info.expires - info.server_time) * 1000));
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
    const out = button(t('Sign out'),() => act(out,error,async () => {
      await apiTeam('logout',{});
      restart(true);
    }),'secondary team-danger');
    out.id = 'teamLogout';
    const controls = [];
    if (!me.issuer) controls.push(button(t('Change password'),changePassword,'secondary'));
    footer(content,...controls,out);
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
        await apiTeam('password',{current:current.value,password:password()});
        form.reset();
        restart(true);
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
      'account.recover':t('Local account activation'), 'account.activate':t('Account activated'),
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
    select(info.user.role === 'admin' && ['members','events'].includes(page) ? page : 'account');
    panel.showModal();
  }
  function buildPanel() {
    panel = dialog('teamPanel', t('Team and account'));
    tabs = el('div','team-tabs');
    tabs.setAttribute('role','group');
    tabs.setAttribute('aria-label',t('Team and account'));
    const options = {account:t('My account')};
    if (info.user.role === 'admin') Object.assign(options,{members:t('Members'),events:t('Activity log')});
    for (const [name,title] of Object.entries(options)) {
      const btn = button(title, () => select(name),'ghost');
      btn.dataset.tab = name;
      tabs.append(btn);
    }
    tabs.hidden = tabs.children.length === 1;
    body = el('div','team-body');
    panel.append(tabs,body);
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
    if (!a || share.open) return;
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
      url.value = location.origin + '/coder/console/#tasks/' + encodeURIComponent(task);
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
    access.hidden = !a;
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
      help.textContent = t('New tasks are private. Share a conversation when you are ready to work together.');
      projects();
      const model = el('span','team-model');
      model.id = 'teamModel';
      $('quickSubmit').before(model);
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
    $('setupNotice').querySelector('span').textContent = t('Ask your server operator to configure a team model.');
    updateQuickStart();
  }
  return {install, send, focus, update, service, settings, canCreate, icon, sharing,
    online:() => reachable, managed:() => true, presentPreset:() => null, reject:() => restart()};
}
