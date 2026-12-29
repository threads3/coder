'use strict';

// A browser stores only a non-exportable signing key and a public device ID.
// A tab holds its own short session in memory. SSH entry points may be
// reused for another host, so never even open the key database there.
function createBrowserLogin() {
  const devices = $('browserDevices');
  const setup = $('browserSetup');
  const start = $('browserStart');
  const remember = $('browserRemember');
  const intro = $('browserIntro');
  const feedback = $('browserFeedback');
  const manual = $('manualSteps');
  const input = $('tokenInput');
  const connect = $('saveTokenButton');
  let verification;
  const switchMode = $('browserManual');
  const pending = $('browserWait');
  let native = false;
  let available = false;
  let canRemember = true;
  let listVersion = 0;
  let attempt;
  let active;
  let channel;
  let revokeID;
  const changed = () => new DOMException('Connection changed', 'AbortError');

  // Compare the ID in the same transaction as deletion. A late expiry in
  // one tab must never erase a newer authorization in a different tab.
  function keyStore(action, record) {
    return new Promise((resolve, reject) => {
      let expired = false;
      const timeout = setTimeout(() => {
        expired = true;
        reject(new Error('storage'));
      }, 2500);
      const fail = () => {
        clearTimeout(timeout);
        expired = true;
        reject(new Error('storage'));
      };
      let open;
      try { open = indexedDB.open('coder-local-browser-v1', 1); }
      catch (_) { fail(); return; }
      open.onupgradeneeded = () => open.result.createObjectStore('credentials');
      open.onerror = open.onblocked = fail;
      open.onsuccess = () => {
        clearTimeout(timeout);
        const db = open.result;
        if (expired) return db.close();
        let value;
        try {
          const txn = db.transaction('credentials', action === 'read' ? 'readonly' : 'readwrite');
          const store = txn.objectStore('credentials');
          txn.oncomplete = () => resolve(value);
          txn.onabort = () => reject(new Error('storage'));
          if (action === 'save') store.put(record, 'local');
          else {
            const request = store.get('local');
            request.onsuccess = () => {
              value = request.result;
              if (action === 'remove' && value?.id === record.id) store.delete('local');
            };
          }
        } catch (_) {
          fail();
        } finally {
          db.close();
        }
      };
    });
  }

  function encode(bytes) {
    return btoa(String.fromCharCode(...new Uint8Array(bytes))).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '');
  }

  async function post(path, body, signal) {
    const response = await fetch('/coder/v1/browser/' + path, {
      method: 'POST', credentials: 'omit', cache: 'no-store', redirect: 'error', signal,
      headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
    });
    const value = await response.json().catch(() => ({}));
    if (!response.ok) throw Object.assign(new Error('browser'), { code: value.error, status: response.status });
    return value;
  }

  async function prove(key, challenge, signal) {
    if (!/^b_[A-Za-z0-9_-]{43}$/.test(challenge.nonce)) throw new Error('challenge');
    const data = new TextEncoder().encode('coder/browser/v1\n' + location.origin + '\n' + challenge.nonce);
    const signature = await crypto.subtle.sign({ name: 'ECDSA', hash: 'SHA-256' }, key, data);
    const reply = await post('verify', { nonce: challenge.nonce, signature: encode(signature) }, signal);
    if (!reply.device?.id || !reply.session || !Number.isFinite(reply.lifetime)) throw new Error('session');
    return reply;
  }

  function session(reply, key) {
    return { id: reply.device.id, remember: reply.device.remember, key, secret: reply.session,
      presets: reply.presets || [], renewAfter: Date.now() + Math.max(1, reply.lifetime - 30) * 1000 };
  }

  function tokenError(text = '', invalid = false) {
    $('tokenFeedback').textContent = text;
    input.classList.toggle('field-invalid',invalid);
    input.setAttribute('aria-invalid',String(invalid));
  }

  function guide(show) {
    $('tokenGuide').hidden = !show;
    $('tokenHelp').setAttribute('aria-expanded',String(show));
  }

  function verifying(controller) {
    verification = controller;
    connect.disabled = input.readOnly = !!controller;
    connect.setAttribute('aria-busy',String(!!controller));
    connect.textContent = controller ? t('Verifying…') : t('Connect');
  }

  function connected(acceptCredential, warning = '') {
    // Discard the previous workspace only after proving the new credential.
    resetOperationalReadModels();
    acceptCredential();
    updateConnectionStatus();
    setMessage(warning,!!warning);
    refreshTasks();
    loadModelsConfig().then(loadModelDatalist, () => {});
  }

  async function verifyToken() {
    if (verification || manual.hidden || state.token || state.desktop) return;
    const token = input.value.trim();
    if (!token) {
      tokenError(t('Paste the operator token first — the field is empty.'),true);
      input.focus();
      return;
    }
    if (location.protocol !== 'https:' && !(location.protocol === 'http:' && loopbackHost())) {
      tokenError(t('refusing to send a bearer token over non-loopback plain HTTP'));
      return;
    }
    const current = new AbortController();
    const timer = setTimeout(() => current.abort(),12000);
    verifying(current);
    tokenError();
    try {
      // Never publish an unchecked token to workspace requests, storage or
      // the route restorer. Manual login has no cross-tab persistence.
      const res = await fetch('/coder/v1/service', {
        headers:{Authorization:'Bearer ' + token}, credentials:'omit',
        cache:'no-store', redirect:'error', signal:current.signal,
      });
      if (current !== verification) return;
      if (res.status === 401 || res.status === 403) {
        input.value = '';
        tokenError(t('The token was rejected. Copy the current operator token and paste it again.'),true);
        return;
      }
      if (!res.ok || typeof (await res.json()).default_approval_mode !== 'string') throw new Error();
      if (current !== verification || current.signal.aborted || state.token) return;
      input.value = '';
      guide(false);
      connected(() => { state.token = token; });
    } catch (_) {
      if (current === verification) tokenError(t('Could not verify the token. Check the connection and retry.'));
    } finally {
      clearTimeout(timer);
      if (current === verification) {
        verifying(null);
        if (!state.token) input.focus();
      }
    }
  }

  function installManual() {
    if ($('tokenGuide').dataset.tokenSource === 'custom') {
      $('connectTokenCommand').parentElement.remove();
      $('tokenGuideText').textContent = t('This service uses a custom token file. Use the token file shown at startup on the host.');
    } else if (forwardedConsole) {
      $('tokenGuideText').textContent = t('Run this in a separate SSH session on the host. With a custom directory, use the token path printed during setup.');
    }
    connect.addEventListener('click',verifyToken);
    input.addEventListener('input',() => tokenError());
    input.addEventListener('keydown',e => {
      if (e.key === 'Enter' && !e.isComposing) {
        e.preventDefault();
        if (!e.repeat) verifyToken();
      }
    });
    $('tokenHelp').addEventListener('click',() => guide($('tokenGuide').hidden));
    switchMode.addEventListener('click',() => {
      mode(manual.hidden ? 'manual' : 'ready');
      focus();
    });
    $('browserRetry').addEventListener('click',() => check(true));
    // WebKit can put focus on the page after a pointer click on a button.
    document.addEventListener('keydown',e => {
      if (e.key !== 'Escape' || e.isComposing || e.defaultPrevented || state.token || $('tokenCard').classList.contains('hidden')) return;
      if (!pending.hidden) $('browserCancel').click();
      else if (!manual.hidden) {
        if (!$('tokenGuide').hidden) {
          guide(false);
          input.focus();
        } else if (verification) {
          verification.abort();
          verifying(null);
          input.focus();
        } else if (available) switchMode.click();
      }
    });
  }

  function mode(next, note = '') {
    const useToken = next === 'manual';
    const retry = next === 'retry';
    setup.hidden = next !== 'ready';
    manual.hidden = !useToken;
    pending.hidden = next !== 'waiting';
    $('browserRetry').hidden = !retry;
    switchMode.hidden = !available || !pending.hidden || retry;
    switchMode.setAttribute('aria-expanded', String(useToken));
    if (next !== 'waiting') {
      $('browserCommandText').textContent = '';
      $('browserCode').textContent = '';
      $('browserCountdown').textContent = '';
    }
    if (verification) {
      verification.abort();
      verifying(null);
    }
    input.value = '';
    guide(false);
    tokenError();
    switchMode.textContent = useToken ? t('Use local approval') : t('Use an operator token');
    $('connectTitle').textContent = forwardedConsole ? t('Cloud console over SSH') :
      retry ? t('Connection interrupted') : useToken ? t('Sign in with an operator token') :
      next === 'waiting' ? t('Approve this browser') : t('Connect to local Coder');
    feedback.textContent = useToken ? '' : note;
    if (useToken) {
      tokenError(note);
      intro.textContent = forwardedConsole ? t('Use the cloud service token, never your local token.') + ' ' + t('Reloading this window requires signing in again.') :
        t('Manual login lasts until you reload or close this tab.');
    } else if (retry) {
      intro.textContent = t('Check that the local service is running, then retry.');
    } else if (next === 'waiting') {
      intro.textContent = native ? t('Confirm the request on this computer.') :
        t('Run this one-time command in a terminal on the computer running Coder.');
    } else {
      intro.textContent = t('Allow this browser to view your conversations and manage tasks on this computer.');
      start.textContent = native ? t('Confirm on this computer') : t('Get a pairing command');
    }
    coderAccount?.localEntry();
  }

  function focus() {
    if (state.token) return;
    const el = !manual.hidden ? input : !pending.hidden ? $('browserCancel') :
      !$('browserRetry').hidden ? $('browserRetry') : start;
    el.focus({ preventScroll: true });
  }

  function hint() {
    $('browserRememberHint').textContent = remember.checked ? t('Only on a computer you control.') :
      t('This tab only, until reload or up to 8 hours.');
  }

  function message(err) {
    switch (err?.code) {
      case 'not_trusted': return t('Browser access has expired or was revoked. Connect again to continue.');
      case 'not_approved': return t('Connection was not approved. You can try again.');
      case 'expired_challenge': return t('The request expired. Start a new connection.');
      case 'browser_busy': return t('Another confirmation is in progress. Wait a moment and try again.');
      case 'browser_limit': return t('Remove an old browser in Browser access, then try again.');
      case 'browser_storage_unavailable': return t('Coder could not open the browser registry. Check the service state directory.');
    }
    return err?.message === 'storage' ? t('Browser storage is unavailable. Try connecting without remembering this browser.') :
      t('Cannot verify the connection. Check the local service and try again.');
  }

  function accept(reply, key) {
    active = session(reply, key);
    state.token = 'browser:' + active.id;
    $('tokenInput').value = '';
    $('browserCommandText').textContent = '';
    $('browserCode').textContent = '';
  }

  function countdown(duration, current) {
    const seconds = Number.isFinite(duration) && duration > 0 ? duration : 120;
    const until = Date.now() + seconds * 1000;
    const timer = $('browserCountdown');
    const tick = () => {
      const left = Math.max(0,Math.ceil((until - Date.now()) / 1000));
      timer.textContent = Math.floor(left / 60) + ':' + String(left % 60).padStart(2,'0');
      if (!left) {
        $('browserCommandText').textContent = '';
        $('browserCode').textContent = '';
        // The server owns expiry. Allow an approval already in flight to arrive.
        if (Date.now() > until + 5000) {
          current.abort();
          mode('ready',message({code:'expired_challenge'}));
        }
      }
    };
    tick();
    return setInterval(tick,1000);
  }

  async function enroll() {
    if (attempt || state.token || !available) return;
    const current = attempt = new AbortController();
    const keep = remember.checked;
    let clock;
    const timeout = setTimeout(() => {
      current.abort();
      mode('ready',message());
    },12000);
    start.textContent = t('Requesting approval…');
    start.setAttribute('aria-busy','true');
    feedback.textContent = '';
    start.disabled = true;
    remember.disabled = true;
    switchMode.disabled = true;
    try {
      const keys = await crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-256' }, false, ['sign','verify']);
      const publicKey = encode(await crypto.subtle.exportKey('raw', keys.publicKey));
      const challenge = await post('challenge', {
        public_key: publicKey, remember: keep, language: document.documentElement.lang,
      }, current.signal);
      if (current.signal.aborted || !/^b_[A-Za-z0-9_-]{43}$/.test(challenge.nonce) || !/^\d{6}$/.test(challenge.code)) throw changed();
      clearTimeout(timeout);
      native = challenge.native;
      $('browserCommand').hidden = native;
      $('browserCompare').hidden = !native;
      $('browserCode').textContent = native ? challenge.code.slice(0, 3) + ' ' + challenge.code.slice(3) : '';
      if (!native) {
        const addr = location.host === '127.0.0.1:7788' ? '' : ' --addr ' + location.host;
        $('browserCommandText').textContent = 'coder authorize-browser' + addr + (keep ? ' --remember ' : ' ') + challenge.nonce;
      }
      mode('waiting');
      clock = countdown(challenge.expires_in,current);
      focus();
      const reply = await prove(keys.privateKey, challenge, current.signal);
      if (current.signal.aborted) throw changed();
      // No further cancellation after explicit approval. If the browser
      // refuses storage, keep this tab usable and let it revoke the grant.
      clearInterval(clock);
      $('browserCancel').disabled = true;
      $('browserCountdown').textContent = '';
      let temporary = false;
      if (keep) {
        try { await keyStore('save', { id: reply.device.id, key: keys.privateKey }); }
        catch (_) { temporary = true; }
      }
      if (current.signal.aborted) throw changed();
      connected(() => accept(reply,keys.privateKey),temporary ?
        t('Could not remember this browser. Sign out here to remove its access.') : '');
    } catch (err) {
      if (!current.signal.aborted) mode('ready', message(err));
    } finally {
      clearTimeout(timeout);
      clearInterval(clock);
      if (current === attempt) {
        attempt = null;
        start.removeAttribute('aria-busy');
        start.textContent = native ? t('Confirm on this computer') : t('Get a pairing command');
        start.disabled = false;
        remember.disabled = !canRemember;
        $('browserCancel').disabled = false;
        switchMode.disabled = false;
        focus();
      }
    }
  }

  function forget(note) {
    const prior = active;
    active = null;
    devices.close();
    if (prior?.remember) keyStore('remove', prior).catch(() => {});
    state.token = '';
    resetOperationalReadModels();
    mode(available ? 'ready' : 'manual', note);
    updateConnectionStatus();
    setMessage('');
  }

  // A single renewal per tab. Transient failures keep the current screen
  // and the signing key. A definite rejection clears all operational data.
  async function refresh(holder) {
    if (holder !== active) throw changed();
    if (!holder.renewing) {
      const signal = state.connection.signal;
      holder.renewing = (async () => {
        try {
          const challenge = await post('challenge', { id: holder.id }, signal);
          const reply = await prove(holder.key, challenge, signal);
          if (holder !== active || reply.device.id !== holder.id) throw changed();
          // Do not switch the displayed permission under an open draft.
          // Intake validates its exact ID even if a different tab edited it.
          Object.assign(holder, session(reply, holder.key), {presets: holder.presets});
        } catch (err) {
          if (active === holder && (err.code === 'not_trusted' || err.code === 'bad_proof')) forget(message(err));
          if (active !== holder) throw changed();
          throw new Error(message(err));
        } finally {
          holder.renewing = null;
        }
      })();
    }
    return holder.renewing;
  }

  async function send(url, init) {
    const holder = active;
    if (!holder) return fetch(url, init);
    if (new URL(url, location.href).origin !== location.origin) throw changed();
    if (Date.now() >= holder.renewAfter) await refresh(holder);
    for (let attempt = 0; attempt < 2; attempt++) {
      if (active !== holder) throw changed();
      const secret = holder.secret;
      const response = await fetch(url, {
        ...init, credentials: init.headers?.['X-Coder-Account'] ? 'same-origin' : 'omit', redirect: 'error', cache: 'no-store',
        headers: { ...init.headers, Authorization: 'CoderBrowser ' + secret },
      });
      if (active !== holder) throw changed();
      // Only this pre-dispatch response can be retried. Never replay an
      // operation on a timeout, a dropped reply or a generic 401.
      if (attempt || response.status !== 401 || response.headers.get('X-Coder-Browser-Auth') !== 'expired') return response;
      if (secret === holder.secret) await refresh(holder);
    }
  }

  async function deviceCall(path, body = {}) {
    const response = await send('/coder/v1/browser/' + path, {
      method: 'POST', headers: { ...authHeaders(), 'Content-Type': 'application/json' },
      body: JSON.stringify(body), signal: state.connection.signal,
    });
    if (!response.ok) {
      const data = await response.json().catch(() => ({}));
      throw Object.assign(new Error('access'), {code:data.error});
    }
    return response.json();
  }

  // Only the quick local form can reuse a preference. A typed path, clone,
  // remote agent or a different HEAD must not inherit the previous choice.
  function presentPreset(context, field, repo) {
    const head = projectPicker.revision();
    const eligible = active?.remember && state.serviceInfo?.local_approval_presets &&
      !agentHosts.selected() && (!repo || (head?.path === repo && validProjectHead(head)));
    const commit = repo ? head?.commit : '';
    const previous = eligible && active.presets.find(p => p.repo === repo);
    const saved = previous && previous.commit === commit ? previous : null;
    const option = field.options[0];
    const label = saved ? t('Saved: {mode}', {mode:approvalModeLabel(saved.mode)}) :
      t('Service default: ') + approvalModeLabel(state.serviceInfo?.default_approval_mode);
    option.dataset.permission = saved?.mode || '';
    if (option.textContent !== label) option.textContent = label;
    field.dataset.preset = field.value ? '' : saved?.id || '';
    if (eligible && (field.dataset.preset || ['auto', 'plan', 'ask'].includes(field.value))) {
      const edit = field.value && field.value !== saved?.mode;
      const button = el('button', 'ghost quick-chip');
      button.type = 'button';
      button.id = 'quickSavePermission';
      button.append(workIcon(edit ? 'shield' : 'check'), el('span', '', edit ?
        (repo ? t('Remember for this revision') : t('Remember for blank workspaces')) : t('Saved permissions')));
      const proposal = { id: previous?.id || '', repo, commit, mode:field.value };
      button.addEventListener('click', () => list(edit ? proposal : null));
      context.append(button);
    }
    return saved;
  }

  function scopeName(p) {
    return p.repo ? p.repo + ' · ' + p.commit.slice(0, 10) : t('New blank workspaces');
  }

  function renderPresets(proposal) {
    const section = $('browserDefaults');
    const rows = $('browserPresetList');
    rows.replaceChildren();
    section.hidden = !active?.remember;
    if (section.hidden) return;
    const hint = $('browserPresetHint');
    hint.textContent = !state.serviceInfo?.local_approval_presets ?
      t('Saved permissions are inactive with the current service settings.') :
      active.presets.length || proposal ? t('Applies only to new local tasks started here. Existing tasks keep their permissions.') :
        t('Choose permissions on New task to remember them for a blank workspace or a specific Git revision.');
    if (!proposal && state.serviceInfo?.local_approval_presets) {
      const summary = el('div','browser-policy small');
      summary.append(workIcon('shield'), el('span', '', t('Service default: {mode} · Sandboxed commands run offline', {
        mode:approvalModeLabel(state.serviceInfo.default_approval_mode)
      })));
      rows.append(summary);
    }
    if (proposal) {
      const card = el('div', 'browser-proposal');
      const old = active.presets.find(p => p.repo === proposal.repo);
      const title = t('Remember “{mode}” for this browser?', {mode:approvalModeLabel(proposal.mode)});
      card.append(el('strong', '', title), el('code','browser-scope',scopeName(proposal)),
        el('p','small',approvalModeMeta(proposal.mode).copy));
      if ((old?.id || '') !== proposal.id) {
        card.append(el('p','small',t('This setting changed in another tab. Close and review it again.')));
      } else {
        const save = el('button','primary',old ? t('Replace saved permissions') : t('Save permissions'));
        save.type = 'button';
        save.id = 'browserSavePreset';
        save.addEventListener('click', () => changePreset({preset: proposal}));
        card.append(save);
      }
      rows.append(card);
    }
    for (const p of active.presets) {
      const row = el('div','browser-row');
      const meta = el('div','browser-meta');
      meta.append(el('strong','',approvalModeLabel(p.mode)), el('span','small muted browser-scope',scopeName(p)));
      const forget = el('button','ghost',t('Forget'));
      forget.type = 'button';
      forget.setAttribute('aria-label', t('Forget permissions for {scope}', {scope:scopeName(p)}));
      forget.addEventListener('click', () => changePreset({id:p.id}));
      row.append(meta, forget);
      rows.append(row);
    }
  }

  async function changePreset(change) {
    const holder = active;
    const version = ++listVersion;
    const section = $('browserDefaults');
    section.inert = true;
    $('browserDeviceError').textContent = '';
    try {
      const data = await deviceCall('preset',change);
      if (holder !== active || version !== listVersion) return;
      holder.presets = data.presets || [];
      const field = $('quickApproval');
      if (change.preset) {
        // Never turn a remembered choice into a global draft override.
        field.value = '';
        field.dispatchEvent(new Event('change',{bubbles:true}));
        devices.close();
        field.focus({preventScroll:true});
      } else {
        renderPresets();
        updateQuickContext();
        $('browserDevicesClose').focus({preventScroll:true});
      }
    } catch (err) {
      if (devices.open && version === listVersion) $('browserDeviceError').textContent =
        err.code === 'preset_limit' ? t('Forget a saved permission before adding another.') :
          t('Could not confirm the change. Reopen settings and check the saved permissions.');
    } finally {
      section.inert = false;
    }
  }

  function confirmRemoval(id, name) {
    revokeID = id;
    const all = id === 'all';
    const self = id === active?.id;
    $('browserConfirmText').textContent = all ? t('Sign out every browser, including this one? Each browser will need approval again.') :
      self ? t('Sign out of this browser on all tabs? You will need approval next time.') :
      t('Revoke access for {browser}? It will need approval to connect again.', { browser: name });
    $('browserRevoke').textContent = self ? t('Sign out') : t('Revoke access');
    $('browserConfirm').hidden = false;
    $('browserDeviceActions').hidden = true;
    $('browserDeviceList').inert = true;
    $('browserDefaults').inert = true;
    $('browserCancelRevoke').focus();
  }

  function cancelRemoval() {
    revokeID = '';
    $('browserConfirm').hidden = true;
    $('browserDeviceActions').hidden = false;
    $('browserDeviceList').inert = false;
    $('browserDefaults').inert = false;
  }

  async function revoke() {
    const id = revokeID;
    if (!id) return;
    $('browserRevoke').disabled = true;
    $('browserCancelRevoke').disabled = true;
    try {
      await deviceCall('revoke', { id });
      channel?.postMessage({ revoked: id });
      if (active && (id === active.id || id === 'all')) forget(t('Signed out. Your tasks will keep running.'));
      else await list();
    } catch (_) {
      if (devices.open) $('browserDeviceError').textContent = t('Access removal was not confirmed. Check the service and retry.');
    } finally {
      $('browserRevoke').disabled = false;
      $('browserCancelRevoke').disabled = false;
    }
  }

  async function list(proposal) {
    const version = ++listVersion;
    if (!devices.open) devices.dataset.fromPreset = String(document.activeElement?.id === 'quickSavePermission');
    cancelRemoval();
    const rows = $('browserDeviceList');
    const error = $('browserDeviceError');
    error.textContent = '';
    $('browserForgetAll').hidden = true;
    $('browserSignOut').hidden = state.desktop;
    $('browserDefaults').hidden = true;
    rows.replaceChildren(el('span', 'small muted', t('Loading browser access…')));
    if (!devices.open) devices.showModal();
    try {
      const data = await deviceCall('devices');
      if (!devices.open || version !== listVersion) return;
      rows.replaceChildren();
      if (active && active.id === data.current) {
        active.presets = data.presets || [];
        renderPresets(proposal?.mode ? proposal : null);
        updateQuickContext();
      }
      data.devices.sort((a, b) => Number(b.id === data.current) - Number(a.id === data.current));
      if (!data.devices.length) rows.append(el('p','muted small',t('No browsers have access.')));
      const fmt = new Intl.DateTimeFormat(document.documentElement.lang, { dateStyle: 'medium', timeStyle: 'short' });
      for (const item of data.devices) {
        const self = data.current === item.id;
        const row = el('div','browser-row');
        row.classList.toggle('current', self);
        const text = el('div','browser-meta');
        const name = item.name === 'Browser' ? t('Browser') : item.name;
        const added = fmt.format(new Date(item.added));
        const expires = fmt.format(new Date(item.expires));
        text.append(el('strong','', self ? t('{browser} · This browser', {browser:name}) : name),
          el('span','small muted', item.remember ? t('Added {date} · Expires {expires}',{date:added,expires}) :
            t('Temporary · Connected {date}', {date:added})));
        row.append(text);
        if (!self) {
          const remove = el('button','ghost',t('Revoke'));
          remove.type = 'button';
          remove.setAttribute('aria-label',t('Revoke {browser} added {date}',{browser:name,date:added}));
          remove.addEventListener('click', () => confirmRemoval(item.id,name));
          row.append(remove);
        }
        rows.append(row);
      }
      $('browserForgetAll').hidden = data.devices.length <= (data.current ? 1 : 0);
    } catch (_) {
      if (version !== listVersion) return;
      rows.replaceChildren();
      if (devices.open) error.textContent = t('Could not load browser access. Check the service and reopen this window.');
    }
  }

  function installControls() {
    start.addEventListener('click', enroll);
    remember.addEventListener('change', hint);
    const cancel = () => {
      if (pending.hidden || $('browserCancel').disabled) return;
      attempt?.abort();
      mode('ready');
    };
    $('browserCancel').addEventListener('click', cancel);
    $('browserDevicesClose').addEventListener('click', () => devices.close());
    devices.addEventListener('close', () => {
      // Rendering new defaults can replace the button that opened the dialog.
      if (devices.dataset.fromPreset === 'true' && state.token && document.activeElement === document.body) {
        ($('quickSavePermission') || $('quickApproval')).focus({preventScroll:true});
      }
    });
    $('browserSignOut').addEventListener('click', () => {
      if (active) confirmRemoval(active.id, '');
      else { devices.close(); forget(t('Signed out. Your tasks will keep running.')); }
    });
    $('browserForgetAll').addEventListener('click', () => confirmRemoval('all', ''));
    $('browserRevoke').addEventListener('click', revoke);
    $('browserCancelRevoke').addEventListener('click', () => {
      cancelRemoval();
      $('browserDevicesClose').focus();
    });
    const control = $('clearTokenButton');
    control.querySelector('svg').replaceWith(workIcon('shield'));
    control.title = t('Security and permissions');
    control.setAttribute('aria-label', control.title);
    control.querySelector('span').textContent = control.title;
    control.setAttribute('aria-haspopup', 'dialog');
    const status = $('connectionStatus');
    status.setAttribute('role', 'button');
    status.tabIndex = 0;
    status.title = control.title;
    status.setAttribute('aria-description',control.title);
    status.setAttribute('aria-haspopup', 'dialog');
    status.addEventListener('click', () => list());
    status.addEventListener('keydown', event => {
      if (event.key === 'Enter' || event.key === ' ') {
        event.preventDefault();
        list();
      }
    });
    // Best-effort release avoids filling the registry during normal
    // reloads. A crashed tab is still bounded by server-side expiry.
    window.addEventListener('pagehide', (event) => {
      if (event.persisted || !active) return;
      fetch('/coder/v1/browser/release', {
        method: 'POST', body: '{}', keepalive: true, credentials: 'omit', redirect: 'error',
        headers: { 'Content-Type': 'application/json', Authorization: 'CoderBrowser ' + active.secret },
      }).catch(() => {});
    });
    window.addEventListener('pageshow', (event) => {
      if (event.persisted && active) refreshTasks();
    });
    // Some privacy modes disallow cross-tab messaging. Revocations are
    // still enforced by the service on every request.
    try {
      if (!window.BroadcastChannel) return;
      channel = new BroadcastChannel('coder-browser-access');
      channel.onmessage = ({ data }) => {
        if (active && (data?.revoked === active.id || data?.revoked === 'all')) forget(t('This browser was signed out.'));
      };
    } catch (_) {}
  }

  async function check(retrying = false) {
    const retry = $('browserRetry');
    retry.disabled = true;
    retry.textContent = t('Checking connection…');
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), 6000);
    try {
      const config = await post('options', {}, controller.signal);
      if (typeof config.native !== 'boolean') throw new Error('unsupported');
      native = config.native;
      if (!available) {
        installControls();
        available = true;
      }
      hint();
      const record = await keyStore('read');
      if (!record?.id || !record.key) return mode('ready');
      try {
        const challenge = await post('challenge', { id: record.id }, controller.signal);
        const reply = await prove(record.key, challenge, controller.signal);
        if (reply.device.id !== record.id) throw changed();
        if (retrying) connected(() => accept(reply,record.key));
        else accept(reply,record.key);
      } catch (err) {
        if (err.code === 'not_trusted' || err.code === 'bad_proof') {
          await keyStore('remove', record);
          mode('ready', message(err));
        } else if (err.code) mode('ready', message(err));
        else mode('retry');
      }
    } catch (err) {
      if (err.message === 'storage') {
        canRemember = false;
        remember.checked = false;
        remember.disabled = true;
        hint();
        mode('ready', message(err));
      } else if ([401,403,404,405].includes(err.status)) {
        // Older servers and explicitly disabled local approval use a token.
        mode('manual');
      } else mode('retry');
    } finally {
      clearTimeout(timer);
      retry.disabled = false;
      retry.textContent = t('Retry');
      if (retrying) focus();
    }
  }

  async function install() {
    if (state.desktop) return;
    $('tokenCard').classList.add('browser-login');
    installManual();
    if (forwardedConsole || !loopbackHost() || location.protocol !== 'http:' || !window.crypto?.subtle) {
      mode('manual');
      return;
    }
    await check();
  }

  return { install, send, focus, presentPreset, managed: () => !!active,
    hasDevices: () => available, remembered: () => !!active?.remember,
    settings: () => available ? list() : forget(t('Signed out. Your tasks will keep running.')),
    reject: () => forget(active ? t('Browser access has expired or was revoked. Connect again to continue.') :
      t('The token was rejected. Copy the current operator token and paste it again.')) };
}
