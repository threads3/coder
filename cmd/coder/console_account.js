'use strict';

function passwordField(group, input) {
  const wrap = el('div','team-secret');
  const toggle = spaceButton('',null,() => {
    reveal(input.type === 'password');
    input.focus();
  },'ghost team-reveal');
  toggle.setAttribute('aria-controls', input.id);
  function reveal(visible) {
    input.type = visible ? 'text' : 'password';
    toggle.title = visible ? t('Hide password') : t('Show password');
    toggle.setAttribute('aria-label',toggle.title);
    toggle.replaceChildren(spaceIcon(visible ? 'hide' : 'eye'));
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

// The Coder account selects memberships. Local device grants and individual
// team sessions live in their original clients and never travel to an IdP.
function createCoderAccount() {
  const changed = 'coder-space:account-change';
  let device = '';
  let info = null;
  let dialog, content, error, cancel, onLogin, navigate;
  let busy = false;
  let abandon = null;
  const connecting = teamMode && !mountedSpaceID && !accountSpace && location.hash==='#connect';
  if (connecting) history.replaceState(null,'',location.pathname);
  let epoch = 0;
  let currentRequest = 0;
  let verifiedUntil = 0;
  const active = () => !!info?.person && !!info.session;
  const label = () => active() ? info.person.name : t('Sign in to Coder');
  const method = key => ({coder:info?.account_server ? new URL(info.account_server).host : 'Coder',google:'Google',github:'GitHub',sso:t('Single sign-on'),email:t('Email'),password:t('Username and password')})[key];
  const role = key => ({admin:t('Administrator'),member:t('Member'),viewer:t('Viewer')})[key];
  const available = () => !!info?.providers;
  const memberships = () => info?.spaces?.filter(s=>s.status === 'active') || [];
  const shortcuts = () => info?.account_server && info?.remote_spaces ? info.remote_spaces.map(s=>({
    name:s.name,host:method('coder'),address:info.account_server+spaceMount(s.id)+'/coder/console/',
  })) : [];
  const headers = () => active() ? {'X-Coder-Device':device,'X-Coder-Account':info.session} : {};
  const friendly = code => ({
    invalid_login:t('Check your Coder username and password.'),
    invalid_request:t('Check the fields and try again.'),
    account_changed:t('This sign-in is already in use. Sign in with your original method to link another one.'),
    password_length:t('Use at least 12 characters and at most 512 bytes.'),
    try_later:t('Too many attempts. Try again in a minute.'),
    recent_login_required:t('For your security, sign out and sign back in before making this change.'),
    access_denied:t('Access changed. Check your account and sign in again.'),
    not_found:t('This item is no longer available.'),
    invalid_code:t('The code is incorrect or expired. Check the code or start again.'),
    verification_failed:t('Sign-in was canceled or could not be verified. Try again.'),
    provider_unavailable:t('Could not send the code. Check the address and email service.'),
    device_conflict:t('Check your sign-in. This computer can be linked to one account at a time.'),
    invalid_invitation:t('This link expired or was already used. Request a new one.'),
  })[code] || t('Could not confirm the result. Check your account before trying again.');

  async function request(path, body, extra = {}) {
    const h = new Headers({'X-Coder-Client':device,...extra});
    if (info?.session) h.set('X-Coder-Account',info.session);
    const options = {headers:h,credentials:'same-origin',cache:'no-store',redirect:'error',signal:AbortSignal.timeout(22000)};
    if (body !== undefined) {
      h.set('Content-Type','application/json');
      options.method = 'POST';
      options.body = JSON.stringify(body);
    }
    let res, data;
    try {
      res = await fetch(path,options);
      data = await res.json();
    } catch (_) { throw new Error(friendly()); }
    if (!res.ok) {
      const err = new Error(friendly(data.code));
      err.code = data.code;
      throw err;
    }
    return data;
  }
  const account = (path,body) => request('/coder/account/' + path,body);
  async function refresh() {
    const seq = ++currentRequest;
    if (!device) device = teamBrowserID('directory');
    const next = await account('session');
    if (!Array.isArray(next.providers) || (next.person && !(next.session && Array.isArray(next.spaces)))) throw new Error(friendly());
    if (seq !== currentRequest) return;
    const previous = info;
    info = next;
    verifiedUntil = performance.now() + Math.max(0,(next.verified_for || 0)-2)*1000;
    if (previous?.session && previous.session !== next.session) {
      // Never pass the previous person's team or task history to a new login.
      clearPersonalSpaceHistory();
      for (const s of previous.spaces) {
        try {
          if (s.id) clearSpaceTab(sessionStorage,s.id);
          else if (!previous.local) {
            clearSpaceTab(sessionStorage,'personal');
            clearSpaceTab(sessionStorage,'');
          }
        } catch (_) {}
      }
      if (teamMode && browserLogin.accountInfo()?.via_account) {
        document.body.inert = true;
        state.connection.abort();
        location.reload();
      }
    }
    if ($('accountLoginEntry') && (previous?.session!==next.session || previous?.person?.name!==next.person?.name)) localEntry();
  }

  function broadcast() {
    try {localStorage.setItem(changed,crypto.randomUUID());} catch (_) {}
  }
  async function install() {
    try {await refresh();} catch (_) {}
    async function sync() {
      if (busy || abandon) return;
      const prior = info?.session;
      try {await refresh();} catch (_) {return;}
      if (prior !== info?.session) {
        if (dialog?.open) dialog.close();
        $('spacePicker')?.close();
        if (teamMode && !state.token) browserLogin.accountChanged();
      }
    }
    window.addEventListener('storage',e=>{if (e.key === changed) sync();});
    window.addEventListener('pageshow',e=>{if (e.persisted) sync();});
    function checkVisibleAccount() {
      if (document.visibilityState === 'visible' && active() &&
          (dialog?.open || $('spacePicker')?.open || !state.token)) sync();
    }
    document.addEventListener('visibilitychange',checkVisibleAccount);
    setInterval(checkVisibleAccount,30000);
  }

  function btn(text, action, className='account-button', id='') {
    const b = el('button',className,text);
    b.type = 'button';
    if (id) b.id = id;
    if (action) b.addEventListener('click',action);
    return b;
  }
  function row(icon, title, detail, action, id='') {
    const b = btn('',action,'account-row',id);
    const name = el('span','account-meta');
    name.append(el('strong','',title));
    if (detail) name.append(el('small','',detail));
    b.append(spaceIcon(icon),name,spaceIcon('forward'));
    return b;
  }
  function initDialog() {
    if (dialog) return;
    dialog = el('dialog','account-dialog');
    dialog.id = 'accountDialog';
    dialog.setAttribute('aria-labelledby','accountTitle');
    dialog.addEventListener('keydown',e=>e.stopPropagation());
    dialog.addEventListener('cancel',e=>{
      if (busy || cancel) {
        e.preventDefault();
        if (!busy) cancel();
      }
    });
    dialog.addEventListener('click',e=>{
      if (busy || e.target!==dialog) return;
      const r = dialog.getBoundingClientRect();
      if (e.clientX<r.left || e.clientX>r.right || e.clientY<r.top || e.clientY>r.bottom) dialog.close();
    });
    dialog.addEventListener('close',()=>{
      if (dialog.open) return;
      abandon?.();
      abandon=null;
      epoch++;
      onLogin = cancel = null;
      dialog.replaceChildren();
    });
    document.body.append(dialog);
  }

  function pane(title, hint='', back=null) {
    initDialog();
    abandon?.();
    abandon=null;
    const version = ++epoch;
    cancel = back;
    const head = el('header','account-head');
    function iconButton(name, label, action) {
      const b = btn('',action,'account-small');
      b.setAttribute('aria-label',label);
      b.append(spaceIcon(name));
      return b;
    }
    if (back) head.append(iconButton('back',t('Back'),back));
    const h = el('h2','',title);
    h.id = 'accountTitle';
    h.tabIndex = -1;
    head.append(h,iconButton('close',t('Close'),()=>dialog.close()));
    content = el('div','account-body');
    error = el('p','account-error');
    error.setAttribute('role','alert');
    if (hint) content.append(el('p','account-hint',hint));
    dialog.replaceChildren(head,content,error);
    if (!dialog.open) dialog.showModal();
    dialog.scrollTop=0;
    queueMicrotask(()=>{
      if (version!==epoch || !dialog.open) return;
      (content.querySelector('input:not([readonly])') || h).focus({preventScroll:true});
    });
    return content;
  }

  // No automatic retries of a registration, link, invitation or logout.
  async function act(work) {
    if (busy) return;
    const version = epoch;
    busy = true;
    error.textContent='';
    const controls = [...dialog.querySelectorAll('button:enabled,input:enabled')];
    controls.forEach(c=>c.disabled=true);
    dialog.setAttribute('aria-busy','true');
    try {await work();}
    catch (e) {
      if (dialog.open && version===epoch) error.textContent=e.message || friendly();
    } finally {
      controls.forEach(c=>c.disabled=false);
      busy=false;
      dialog.removeAttribute('aria-busy');
    }
  }
  function field(form,title,type,autocomplete,name) {
    const wrap = el('div','account-field');
    const input = el('input');
    input.name = name;
    input.id = 'account-' + name;
    input.type = type;
    input.required = true;
    input.spellcheck = false;
    input.autocapitalize = 'none';
    input.autocomplete = autocomplete;
    input.maxLength = type==='password' ? 512 : 254;
    const label = el('label','',title);
    label.htmlFor = input.id;
    wrap.append(label,input);
    form.append(wrap);
    if (type==='password') passwordField(wrap,input);
    return input;
  }
  function submit(form, title, work, id='accountSubmit') {
    const save = btn(title,null,'account-primary',id);
    save.type = 'submit';
    form.append(save);
    form.addEventListener('input',()=>{error.textContent='';});
    form.addEventListener('submit',e=>{e.preventDefault();act(work);});
  }

  async function open(next=null) {
    if (busy) return;
    onLogin = next;
    pane(t('Coder account'),t('Checking sign-in…'));
    const version = epoch;
    try {
      await refresh();
      if (!dialog.open || version!==epoch) return;
      if (!active()) login();
      else if (next) await next();
      else home();
    } catch (e) {
      if (!dialog.open || version!==epoch) return;
      pane(t('Coder account'),t('Account service unavailable.'));
      content.append(btn(t('Retry'),()=>open(next)));
    }
  }
  async function signedIn(link=false) {
    const prior = info?.session;
    await refresh();
    if (!active() || (link && prior !== info.session)) throw new Error(t('Allow cookies for this site and sign in again.'));
    if (link) return methods(t('Sign-in method linked.'));
    broadcast();
    const done = onLogin;
    onLogin = null;
    if (teamMode && !state.token) browserLogin.accountChanged();
    if (done) {
      try {return await done();}
      catch (e) {
        home();
        error.textContent=e.message || friendly();
        return;
      }
    }
    home();
  }
  function password(register=false) {
    const form = el('form','account-form');
    pane(register ? t('Create a Coder account') : t('Sign in to Coder'),
      info.local ? t('This account belongs to Coder on this computer.') : t('Use your Coder account on {host}.',{host:location.host}),
      register ? ()=>password(false) : info.providers.length>1 ? login : null).append(form);
    const name = field(form,t('Username'),'text','username','username');
    name.maxLength=48;
    if (register) {
      name.minLength=2;
      name.placeholder=t('2–48 characters, starting with a letter or digit');
    }
    const secret = field(form,t('Password'),'password',register?'new-password':'current-password','password');
    if (register) {
      secret.minLength=12;
      secret.placeholder=t('At least 12 characters');
    }
    const repeat = register ? field(form,t('Confirm password'),'password','new-password','repeat') : null;
    submit(form,register ? t('Create account') : t('Sign in'),async()=>{
      const login=name.value.trim().toLowerCase();
      if (register && !/^[a-z0-9][a-z0-9_.-]{1,47}$/.test(login)) throw new Error(t('Use 2–48 lowercase letters, numbers, dots, underscores or hyphens.'));
      if (repeat && repeat.value!==secret.value) throw new Error(t('The two passwords do not match.'));
      await account(register?'register':'password',{login,password:secret.value});
      secret.value='';
      if (repeat) repeat.value='';
      await signedIn();
    });
    if (!register) {
      content.append(btn(t('Create a Coder account'),()=>password(true),'account-link','accountRegister'));
      signInHelp();
    }
  }

  function siteLinks(parent) {
    if (!info?.public_site) return;
    const links=el('div','account-site-links');
    for (const [page,title] of [['about',t('About Coder')],['privacy',t('Privacy policy')],['terms',t('Terms of service')]]) {
      const a=el('a','',title);
      a.href='/coder/account/'+page;
      a.target='_blank';
      a.rel='noopener noreferrer';
      links.append(a);
    }
    parent.append(links);
  }
  function signInHelp() {
    if (!info.local || info.providers.length!==1 || info.providers[0]!=='password') return;
    const help=el('details','account-help');
    help.append(el('summary','',t('How can I use Google, GitHub or email?')));
    help.append(el('p','account-hint',t('This server currently supports a username and password. To add other options, configure identity.json and restart Coder.')));
    const guide=el('a','',t('Sign-in setup guide'));
    guide.target='_blank';
    guide.rel='noopener noreferrer';
    guide.href='https://github.com/threads3/coder/blob/main/docs/accounts.md';
    guide.append(spaceIcon('external'));
    help.append(guide);
    content.append(help);
  }
  // Configured providers go straight on the welcome page. Keep the legacy
  // team password and the local operator grant as separate, explicit choices.
  const continueWith = key => key==='email' ? t('Continue with email') :
    key==='sso' ? t('Sign in with SSO') : t('Continue with {method}',{method:method(key)});
  function entryButtons(offer, next, fallback, id) {
    const providers = info.providers.filter(key=>key!=='password');
    if (active() || !providers.length) {
      const b=btn(fallback,()=>open(next),'account-primary',id);
      b.prepend(spaceIcon(active()?'person':'key'));
      offer.append(b);
      return;
    }
    for (const p of providers) {
      const button=btn(continueWith(p),()=>{
        onLogin=next;
        if (p==='email') {
          pane(continueWith(p));
          emailForm(false);
        } else oauth(p,false);
      },'account-button','welcome-'+p);
      button.prepend(spaceIcon(p));
      offer.append(button);
    }
    if (info.providers.includes('password')) {
      offer.append(btn(t('Use a username and password'),()=>{
        onLogin=next;
        password();
      },'account-link',id));
    }
  }
  function providerButton(key,link=false) {
    const name = method(key);
    const text = link ? t('Link {method}',{method:name}) : continueWith(key);
    const b=btn(text,()=>link ? recent(()=>oauth(key,true),()=>methods()) : oauth(key,false),'account-button','account-'+key);
    b.prepend(spaceIcon(key));
    return b;
  }
  function login() {
    if (info.providers.length===1 && info.providers[0]==='password') return password();
    pane(t('Welcome to Coder'),t('Sign in to access your spaces on {host}.',{host:location.host}));
    for (const p of info.providers) if (['coder','google','github','sso'].includes(p)) content.append(providerButton(p));
    if (info.providers.includes('email')) {
      if (content.childElementCount>1) content.append(el('div','account-or',t('or')));
      emailForm(false);
    }
    if (info.providers.includes('password')) content.append(btn(t('Use a username and password'),()=>password(false),'account-link','accountPassword'));
    siteLinks(content);
  }
  function emailForm(link,resume=null,cancelVerify=null) {
    if (link && !resume) pane(t('Link email'),t('Use a mailbox you control. We will send you a one-time code.'),()=>methods());
    const form = el('form','account-form');
    const mail = field(form,t('Email address'),'email','email','email');
    if (resume) {
      mail.value=info.methods.find(m=>m.provider==='email').label;
      mail.readOnly=true;
    }
    async function send() {
      const address = mail.value.trim();
      const {ticket} = await account('start',{provider:'email',link,email:address,verify:!!resume});
      const back = resume ? cancelVerify : () => link ? emailForm(true) : login();
      const verify = el('form','account-form');
      pane(t('Check your email'),t('Enter the eight-digit code sent to {email}. It expires in 10 minutes.',{email:address}),back).append(verify);
      const code = field(verify,t('Verification code'),'text','one-time-code','code');
      code.inputMode='numeric';
      code.pattern='[0-9]{8}';
      code.maxLength=8;
      submit(verify,resume?t('Continue'):link?t('Verify and link'):t('Verify and sign in'),async()=>{
        await account('finish',{ticket,code:code.value});
        abandon?.(true);
        abandon=null;
        if (resume) await resume();
        else await signedIn(link);
      });
      const actions=el('div','account-actions');
      if (!resume) actions.append(btn(t('Change email address'),back,'account-link'));
      const resend=btn(t('Resend code'),()=>act(send),'account-link','accountResend');
      actions.append(resend);
      content.append(actions);
      const until=Date.now()+30000;
      function countdown() {
        const seconds=Math.ceil((until-Date.now())/1000);
        resend.disabled=seconds>0;
        resend.textContent=seconds>0?t('Resend in {seconds}s',{seconds}):t('Resend code');
        if (seconds<=0) clearInterval(timer);
      }
      const timer=setInterval(countdown,1000);
      countdown();
      abandon=finished=>{
        clearInterval(timer);
        if (!finished) account('cancel',{ticket}).catch(()=>{});
      };
    }
    submit(form,t('Send verification code'),send);
    content.append(form);
  }

  async function oauth(key,link,resume=null,cancelVerify=null) {
    const back=cancelVerify || (()=>link ? methods() : login());
    const finish=resume || (()=>signedIn(link));
    // This window never gets a handle to the console. Electron uses a
    // separate proof in the system browser; no credentials cross IPC.
    const remote=key==='coder';
    const popup = remote || window.coderDesktop ? null : window.open('about:blank','_blank','popup,width=560,height=720');
    if (popup) popup.opener=null;
    const external = !popup;
    pane(continueWith(key),
      remote ? t('Requesting a device code…') : external ? t('Finish signing in in your browser, then enter the code here.') : t('Complete sign-in in the window that just opened.'),back);
    const version=epoch;
    try {
      const {ticket,url,code:userCode} = await account('start',{provider:key,link,external,verify:!!resume});
      const stop=()=>{
        popup?.close();
        account('cancel',{ticket}).catch(()=>{});
      };
      if (!dialog.open || epoch!==version) {stop();return;}
      abandon=stop;
      if (remote) {
        if (url!==info.account_server+'/coder/console/#connect') throw new Error(friendly());
        content.replaceChildren(el('p','account-hint',t('Open {host} and enter this code within five minutes. Only use it yourself.',{host:method('coder')})));
        const value=el('code','account-code',userCode);
        content.append(value);
        const link=el('a','account-open',t('Open {host}',{host:method('coder')}));
        link.href=url;
        link.target='_blank';
        link.rel='noopener noreferrer';
        link.id='accountOpenServer';
        link.append(spaceIcon('external'));
        content.append(link,el('p','account-hint',t('After confirmation, this window will sign in automatically. No files or tasks will be sent.')));
      } else if (external) {
        const anchor = el('a','account-browser',t('Open in browser'));
        anchor.href=url;
        anchor.target='_blank';
        anchor.rel='noopener noreferrer';
        content.append(anchor);
        if (window.coderDesktop) anchor.click();
        const verify=el('form','account-form');
        content.append(verify);
        const code=field(verify,t('Verification code'),'text','one-time-code','code');
        code.inputMode='numeric';
        code.maxLength=8;
        code.pattern='[0-9]{8}';
        submit(verify,t('Continue'),async()=>{
          await account('finish',{ticket,code:code.value});
          abandon=null;
          await finish();
        });
        code.focus();
        return;
      }
      if (popup) popup.location.replace(url);
      content.append(btn(t('Cancel'),back,'account-button'));
      const until=Date.now()+300000;
      while (Date.now()<until) {
        await new Promise(resolve=>setTimeout(resolve,1000));
        if (!dialog.open || epoch!==version) return;
        const response=await account('finish',{ticket});
        if (!response.pending) {
          if (epoch===version) abandon=null;
          if (!dialog.open || epoch!==version) {
            await refresh();
            return;
          }
          return await finish();
        }
      }
      throw new Error(t('This sign-in attempt expired. Please try again.'));
    } catch (e) {
      popup?.close();
      if (version===epoch && dialog.open) {
        back();
        error.textContent=e.code==='invalid_code'?t('This sign-in attempt expired. Please try again.'):e.message;
      }
    }
  }

  function section(title) {
    const box=el('section','account-section');
    box.append(el('h3','',title));
    content.append(box);
    return box;
  }
  function summary(title,detail) {
    const meta=el('div','account-meta');
    meta.append(el('strong','',title),el('small','',detail));
    return meta;
  }
  function profile() {
    const header=el('div','account-profile');
    const avatar=el('span','account-avatar',Array.from(info.person.name)[0]?.toUpperCase());
    avatar.setAttribute('aria-hidden','true');
    header.append(avatar,summary(info.person.name,t('Signed in with {method}',{method:method(info.method)})),
      btn(t('Edit'),()=>rename(),'account-link','accountEdit'));
    content.append(header);
  }
  function confirmAction(title,hint,action,back,label,danger=false) {
    pane(title,hint,back);
    const foot=el('div','account-actions');
    foot.append(btn(t('Cancel'),back),btn(label,()=>act(action),danger?'account-danger':'account-primary','accountConfirm'));
    content.append(foot);
  }
  function rename(device=null) {
    const back = device ? devices : home;
    const form = el('form','account-form');
    const title = device?t('Device name'):t('Display name');
    pane(title,device?t('This name is visible only in your account.'):t('Existing team names and logins stay the same.'),back).append(form);
    const input=field(form,title,'text','off','name');
    input.maxLength=60;
    input.value=device?(device.name || device.agent):info.person.name;
    submit(form,t('Save'),async()=>{
      await account(device?'device-name':'name',{name:input.value.trim()});
      await refresh();
      back();
    });
  }
  function changePassword(entry) {
    const create=!entry;
    const form = el('form','account-form');
    const title=create?t('Add a password'):t('Change password');
    pane(title,t('Saving a new password signs out your other devices.'),()=>methods()).append(form);
    const user=field(form,t('Username'),'text','username','username');
    if (entry) {
      user.value=entry.label;
      user.readOnly=true;
    }
    const current=info.method==='password'?field(form,t('Current password'),'password','current-password','current'):null;
    const password=field(form,t('New password'),'password','new-password','password');
    password.minLength=12;
    password.placeholder=t('At least 12 characters');
    const repeat=field(form,t('Confirm password'),'password','new-password','repeat');
    submit(form,title,async()=>{
      const login=user.value.trim().toLowerCase();
      if (!/^[a-z0-9][a-z0-9_.-]{1,47}$/.test(login)) throw new Error(t('Use 2–48 lowercase letters, numbers, dots, underscores or hyphens.'));
      if (current?.value===password.value) throw new Error(t('Choose a different password.'));
      if (password.value!==repeat.value) throw new Error(t('The two passwords do not match.'));
      await account('set-password',{login,current:current?.value||'',password:password.value});
      form.reset();
      await refresh();
      methods(t('Password saved. Other devices have been signed out.'));
    });
  }
  // Step up with the same identity, without leaving this space or issuing
  // an unrelated account session in another tab.
  function recent(next,back) {
    if (performance.now()<verifiedUntil) return next();
    const key=info.method;
    const entry=info.methods.find(m=>m.provider===key);
    const session=info.session;
    const resume=async()=>{
      await refresh();
      if (!active() || info.session!==session || !info.fresh) throw new Error(friendly('access_denied'));
      next();
    };
    pane(t('Confirm your identity'),t('Sign in again with {method} to continue. Your current tasks will stay open.',{method:method(key)}),back);
    if (key==='password') {
      const form=el('form','account-form');
      content.append(form);
      const login=field(form,t('Username'),'text','username','username');
      login.value=entry.label;
      login.readOnly=true;
      const password=field(form,t('Current password'),'password','current-password','current');
      submit(form,t('Continue'),async()=>{
        await account('verify',{login:login.value,current:password.value});
        password.value='';
        await resume();
      });
    } else if (key==='email') emailForm(true,resume,back);
    else content.append(btn(t('Continue with {method}',{method:method(key)}),()=>oauth(key,true,resume,back),'account-primary'));
  }
  function methods(message='') {
    pane(t('Sign-in methods'),t('Link another sign-in only if it belongs to you. Matching emails never merge accounts.'),home);
    if (message) {
      const note=el('p','account-success',message);
      note.setAttribute('role','status');
      content.append(note);
    }
    const entries=section(t('Linked methods'));
    for (const m of info.methods) {
      const item=el('div','account-line');
      item.append(summary(method(m.provider),m.label));
      if (m.provider===info.method) item.append(el('small','account-active',t('In use')));
      else if (m.provider!=='sso') item.append(btn(t('Unlink'),()=>recent(()=>confirmAction(t('Unlink {method}?',{method:method(m.provider)}),
        t('Devices signed in using {method} will be signed out. Your spaces and tasks stay here.',{method:method(m.provider)}),
        async()=>{
          await account('unlink',{provider:m.provider});
          await refresh();
          methods(t('Sign-in method removed.'));
        },()=>methods(),t('Unlink'),true),()=>methods()),'account-link'));
      entries.append(item);
    }
    const pwd=info.methods.find(m=>m.provider==='password');
    if (info.providers.includes('password')) {
      entries.append(btn(pwd?t('Change password'):t('Add a password'),()=>{
        if (info.method==='password') changePassword(pwd);
        else recent(()=>changePassword(pwd),()=>methods());
      },'account-button','accountSetPassword'));
    }
    const choices=info.providers.filter(p=>p!=='password' && !info.methods.some(m=>m.provider===p));
    if (choices.length) {
      const add=section(t('Add a sign-in method'));
      for (const p of choices) add.append(p==='email' ? btn(t('Link email'),()=>recent(()=>emailForm(true),()=>methods()),'account-button','account-email-link') : providerButton(p,true));
    } else signInHelp();
  }
  function approveDevice() {
    const cancel = connecting ? ()=>dialog.close() : devices;
    if (!info.allow_devices || !active()) return;
    recent(()=>{
      const form=el('form','account-form');
      pane(t('Sign in on another computer'),
        t('Enter the code shown by your local Coder. Only continue if you started the request yourself.'),cancel).append(form);
      const code=field(form,t('Device code'),'text','one-time-code','device-code');
      code.maxLength=9;
      code.placeholder='XXXX-XXXX';
      code.autocapitalize='characters';
      const name=field(form,t('Device name'),'text','off','device-name');
      name.maxLength=60;
      name.placeholder=t('For example, work laptop');
      form.append(el('p','account-hint',t('This computer will see the display name and team list of {name}. This grants no task, file or remote control access.',{name:info.person.name})));
      submit(form,t('Confirm sign-in'),async()=>{
        const raw=code.value.toUpperCase().replace(/[\s-]/g,'');
        if (!/^[A-Z0-9]{8}$/.test(raw)) throw new Error(friendly('invalid_code'));
        await account('approve-device',{code:raw.slice(0,4)+'-'+raw.slice(4),name:name.value.trim()});
        pane(t('Sign-in approved'),t('Return to your computer to finish signing in. You can sign it out from Signed-in devices.'));
        content.append(btn(t('Done'),cancel,'account-primary','accountDone'));
      });
    },cancel);
  }
  function connect() {
    if (connecting && info?.allow_devices) open(approveDevice);
  }
  function devices() {
    pane(t('Signed-in devices'),t('Signing out a device closes its account sessions across these spaces. Submitted tasks keep running.'),home);
    const list=section(info.local?t('On this computer'):location.host);
    for (const d of info.devices) {
      const item=el('div','account-line');
      const name=d.name || d.agent || t('Browser');
      const time=new Date(d.signed_in*1000).toLocaleString(document.documentElement.lang);
      const meta=summary(name,(d.application?t('Local app')+' · ':d.name?d.agent+' · ':'')+method(d.method)+' · '+time);
      item.append(meta);
      if (d.current) {
        meta.append(el('small','account-active',t('This browser')));
        item.append(btn(t('Rename'),()=>rename(d),'account-link','accountRenameDevice'));
      }
      else item.append(btn(t('Sign out'),()=>confirmAction(t('Sign out this device?'),name+' · '+time,async()=>{
        await account('revoke',{id:d.id});
        await refresh();
        devices();
      },devices,t('Sign out'),true),'account-link account-revoke'));
      list.append(item);
    }
    if (info.allow_devices) content.append(btn(t('Sign in on another computer'),approveDevice,'account-button','accountConnectDevice'));
    if (info.devices.length>2) content.append(btn(t('Sign out other devices'),()=>confirmAction(t('Sign out all other devices?'),
      t('Keep this session and sign out every other device using this Coder account.'),async()=>{
        await account('revoke-others',{});
        await refresh();
        devices();
      },devices,t('Sign out'),true),'account-link','accountRevokeOthers'));
  }
  function bindHost() {
    const remove=!!info.linked;
    confirmAction(remove?t('Unlink this computer?'):t('Link this computer?'),
      remove?t('This removes the link from your account. Local tasks and browser approvals stay on this computer.'):
        t('Link the existing personal space to {name}. Tasks and files stay on this computer. Other devices still need local approval.',{name:info.person.name}),
      async()=>{
        try {await api('/coder/v1/spaces/device',{method:'POST',body:{remove},account:true});}
        catch (e) {throw new Error(friendly(e.code));}
        await refresh();
        home();
      },home,remove?t('Unlink'):t('Link this computer'),remove);
  }
  function home() {
    if (!active()) return login();
    pane(t('Coder account'));
    profile();
    const spaces=section(t('My spaces'));
    if (info.local) {
      const local = row('person',t('Personal space'),info.linked?t('Linked to this computer'):t('On this computer'),()=>{
        if (state.token && teamMode && navigate) return navigate('',true);
        dialog.close();
        if (teamMode) openPersonalSpace();
        else if (!state.token) browserLogin.focus();
      },'accountPersonal');
      spaces.append(local);
    } else if (memberships().some(s=>!s.id)) {
      spaces.append(row('person',t('Personal space'),t('Only you'),()=>go('',true),'accountPersonal'));
    }
    for (const space of info.spaces) {
      const item = row('group',space.name,space.status==='pending'?t('Waiting for approval'):role(space.role)+' · @'+space.login,()=>go(space.id));
      item.dataset.membership=space.id;
      item.disabled=space.status!=='active';
      spaces.append(item);
    }
    const remoteSpaces=shortcuts();
    if (remoteSpaces.length) {
      const remote=section(method('coder'));
      for (const space of remoteSpaces) {
        remote.append(row('external',space.name,t('Open in browser'),()=>window.open(space.address,'_blank','noopener,noreferrer')));
      }
    }
    if (!info.local && !info.spaces.length) spaces.append(el('p','account-hint',t('Open a team invitation or link your existing team login.')));
    if (teamMode && !state.token && $('teamLogin') && !$('teamLogin-login')?.readOnly) {
      const current=memberships().find(s=>s.id===mountedSpaceID);
      if (!current) spaces.append(btn(t('Use an existing team login'),()=>{
        dialog.close();
        const form=$('teamLogin');
        if (form.closest('details')) form.closest('details').open=true;
        form.querySelector('input')?.focus();
      },'account-link'));
    }
    const security=section(t('Security'));
    if (!teamMode && state.token && info.local) {
      security.append(row('laptop',info.linked?t('Unlink this computer'):t('Link this computer'),
        info.linked?t('Linked personal space'):t('Keep your existing local tasks'),()=>recent(bindHost,home),'accountLinkDevice'));
    }
    if (teamMode && state.token) {
      const team=browserLogin.accountInfo();
      const member=memberships().find(s=>s.id===mountedSpaceID);
      if (team.can_password && !team.user.issuer && (!team.linked && !member || member?.login===team.user.login)) {
        security.append(row('join',team.linked?t('Unlink team login'):t('Link team login'),team.name+' · @'+team.user.login,()=>recent(()=>bindTeam(team),home),'accountBindTeam'));
      }
    }
    security.append(row('key',t('Sign-in methods'),info.methods.map(m=>method(m.provider)).join(' · '),()=>methods(),'accountMethods'),
      row('laptop',t('Signed-in devices'),t('{count} active',{count:info.devices.length}),devices,'accountDevices'));
    content.append(btn(t('Sign out of Coder'),()=>confirmAction(t('Sign out of Coder?'),
      t('This signs you out of this account and its teams. Local browser approval and independent team logins are managed separately.'),
      async()=>{
        await account('logout',{});
        broadcast();
        await refresh();
        dialog.close();
        if (teamMode && !state.token) browserLogin.accountChanged();
      },home,t('Sign out'),true),'account-link','accountLogout'));
  }

  // Always fetch the destination's current session. Never reuse a team tag
  // across mounts, nor replace a different active login without confirmation.
  async function enter(id,personal=false,body={action:'open'},existing=null) {
    if (!active() || (personal && (id || info.local))) throw new Error(friendly('access_denied'));
    const prefix=spaceMount(id)+'/coder/team/';
    const h={'X-Coder-Client':teamBrowserID(id),...headers()};
    const current=existing || await request(prefix+'session',undefined,h);
    if (current.session) h['X-Coder-Session']=current.session;
    const member=memberships().find(m=>m.id===id);
    const already=body.action==='open' && current.via_account && current.user && current.user.login===member?.login;
    const url=(personal ? '/spaces/personal' : spaceMount(id))+'/coder/console/';
    const target=teamMode && id===mountedSpaceID && accountSpace===personal;
    async function proceed() {
      if (!already) {
        await request(prefix+'account',body,h);
        try {localStorage.setItem(spaceStorageKey('coder-team-session-change',id),crypto.randomUUID());} catch (_) {}
      }
      if (target) {
        location.reload();
        return;
      }
      if (state.token) rememberSpaceRoute();
      const route = already ? lastSpaceRoute(personal?'personal':id) : '';
      location.assign(url+route);
    }
    if (!already && current.user && ['open','accept'].includes(body.action)) {
      confirmAction(t('Switch team login?'),t('This replaces the current login for {user} in {team}. Save any unsent drafts first.',
        {user:current.user.login,team:current.name}),proceed,home,t('Continue'));
      return;
    }
    await proceed();
  }
  function go(id,personal=false) {
    if (state.token && teamMode && id===mountedSpaceID && personal===accountSpace && browserLogin.accountInfo()?.via_account) {
      dialog.close();
      return;
    }
    if (state.token && navigate) return navigate(id,personal);
    act(()=>enter(id,personal));
  }
  function bindTeam(team) {
    const form=el('form','account-form');
    const remove=team.linked;
    pane(remove?t('Unlink team login'):t('Link team login'),
      t('Verify @{user} in {team}. Your role and existing tasks stay the same.',{user:team.user.login,team:team.name}),home).append(form);
    const pwd=field(form,t('Team password'),'password','current-password','team-password');
    submit(form,remove?t('Unlink'):t('Link to {name}',{name:info.person.name}),async()=>{
      try {
        await enter(mountedSpaceID,accountSpace,{action:remove?'unbind':'bind',password:pwd.value},team);
      } catch (e) {
        if (e.code==='invalid_login') throw new Error(t('Check your team password.'));
        throw e;
      }
    });
  }
  function offerTeam(body,team,invitation,preview) {
    if (!available() || preview.purpose==='reset') return;
    const offer=el('div','account-offer');
    const member=memberships().find(m=>m.id===mountedSpaceID);
    const signed=active();
    const join=invitation && ['join','activate'].includes(preview.purpose);
    if (invitation && !join) return;
    function proceed() {
      if (join) {
        confirmAction(t('Join {team}',{team:team.name}),
          preview.purpose==='activate' ?
            t('Activate the administrator @{user} with your Coder account {name}. This link can only be used once.',{user:preview.login,name:info.person.name}) :
            t('Join as @{user} with your Coder account {name}. This invitation can be used once.',{user:preview.login,name:info.person.name}),
          ()=>enter(mountedSpaceID,false,{action:'accept',code:invitation},team),()=>dialog.close(),t('Join team'));
      } else if (memberships().some(m=>m.id===mountedSpaceID)) {
        return enter(mountedSpaceID,accountSpace);
      } else home();
    }
    const text=join ? (signed ? t('Join with {name}',{name:info.person.name}) : t('Join with a Coder account')) :
      member ? t('Continue as {name}',{name:info.person.name}) : signed?t('My spaces'):t('Sign in to Coder');
    entryButtons(offer,proceed,text,'accountTeamContinue');
    if (signed) offer.append(btn(t('Manage account'),()=>open(),'account-link'));
    siteLinks(offer);
    const form=body.querySelector('#teamLogin');
    if (form) {
      const alternate=el('details','account-alternative');
      alternate.append(el('summary','',join?t('Set a separate team password'):t('Use a team password')));
      form.replaceWith(alternate);
      alternate.append(form);
      alternate.addEventListener('toggle',()=>{
        if (alternate.open) form.querySelector('input:not([readonly])')?.focus({preventScroll:true});
      });
    }
    body.prepend(offer);
  }
  function localEntry() {
    const prior=$('accountLoginEntry');
    if (prior) prior.remove();
    if (!available() || teamMode || state.desktop || $('browserSetup').hidden) return;
    const offer=el('div','account-offer');
    offer.id='accountLoginEntry';
    $('connectTitle').textContent=t('Welcome to Coder');
    $('browserIntro').textContent=active()?t('Signed in as {name}. Choose a space or approve access on this computer.',{name:info.person.name}):
      t('Sign in to open your spaces, or use this computer without an account.');
    entryButtons(offer,null,active()?t('My spaces'):t('Sign in to Coder'),'accountSignIn');
    offer.append(el('div','account-or',t('Use locally')));
    $('browserSetup').before(offer);
  }
  return {install,open,connect,available,active,label,localEntry,offerTeam,headers,refresh,memberships,enter,shortcuts,
    setNavigator:fn=>{navigate=fn;},close:()=>dialog?.close(),
    hosted:()=>available()&&!info.local, linked:()=>!!info?.linked};
}
