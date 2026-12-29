'use strict';

// The web guide and the desktop bridge accept the same plain destinations.
// Rebuild the object on every load: a saved address is never a credential,
// an SSH option, a private key path or authority to start a connection.
function cloudAddress(value) {
  const { host, user, port, service } = value || {};
  if (typeof host !== 'string' || !host || host.length > 253 ||
      typeof user !== 'string' || !/^[A-Za-z_][A-Za-z0-9_.-]{0,63}$/.test(user) ||
      ![port, service].every(n => Number.isInteger(n) && n > 0 && n <= 65535)) return null;
  const dns = !/^[\d.]+$/.test(host) && host.split('.').every(part =>
    /^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$/.test(part));
  const v4 = host.split('.').length === 4 && host.split('.').every(part =>
    /^(?:0|[1-9]\d{0,2})$/.test(part) && Number(part) <= 255);
  let v6 = false;
  if (/^[a-fA-F0-9:.]+$/.test(host) && host.includes(':')) {
    try { v6 = !!new URL('http://[' + host + ']/').hostname; } catch (_) {}
  }
  return dns || v4 || v6 ? { host, user, port, service } : null;
}

// Return a command for the operator's terminal. Saved values and DOM fields
// pass through the same strict host, account and numeric port validation.
function linuxSetupCommand(value, check = false) {
  const target = cloudAddress(value);
  if (!target || target.user === 'root' || target.service < 1024) return '';
  return 'bash scripts/setup-linux-agent.sh ' + (check ? '--check' : '--install') +
    ' --host ' + target.host + ' --user ' + target.user + ' --ssh-port ' + target.port + ' --port ' + target.service;
}

// The operator runs this on a second terminal. Everything in the remote
// shell command is static except a checked numeric service port.
function cloudPairCommand(value, installed = false) {
  const target = cloudAddress(value);
  if (!target || target.service < 1024) return '';
  const home = '$HOME/.coder-agent-' + target.service;
  const executable = installed ? 'CODER_HOME="' + home + '/state" "' + home + '/coder"' : 'coder';
  return 'ssh -F /dev/null -Tax -o StrictHostKeyChecking=yes -o ClearAllForwardings=yes -p ' +
    target.port + ' -l ' + target.user + ' ' + target.host + " '" + executable + ' pair-device --port ' + target.service + "'";
}

function installCloudDialog() {
  if (forwardedConsole) {
    document.querySelectorAll('[data-cloud-open]').forEach(button => {
      if (button.id === 'studioHost') button.disabled = true;
      else button.hidden = true;
    });
    return;
  }
  const bridge = desktopBridge?.cloud;
  const modal = $('cloudDialog');
  const form = $('cloudForm');
  const status = $('cloudStatus');
  const guide = $('cloudGuide');
  const submit = $('cloudSubmit');
  const focus = $('cloudFocus');
  const disconnect = $('cloudDisconnect');
  const profiles = $('cloudProfiles');
  const localPort = $('cloudLocalPort');
  const storeKey = typeof spaceStorageKey === 'function' ? spaceStorageKey('coder-cloud-addresses-v1') : 'coder-cloud-addresses-v1';
  const setup = $('cloudSetup');
  const pair = $('cloudGuidePair');
  let active = false;
  let installing = false;
  let keyName = '';
  let addresses = [];
  const errors = {
    invalid: t('Check the host, username and ports. Enter a host name without a URL scheme.'),
    'ssh-missing': t('OpenSSH is unavailable on this computer.'),
    'ssh-exit': t('SSH disconnected. Check your network, verified host key and SSH identity, then reconnect and check task status.'),
    'wrong-service': t('The forwarded port did not return a Coder console. Check the service port.'),
    'unverified-host': t('SSH does not recognize this host. Verify its fingerprint with your provider and connect once in your terminal.'),
    'key-changed': t('The SSH host key changed. Stop and verify the new fingerprint with the host administrator.'),
    'identity-file': t('OpenSSH cannot use this key file. Check its format and permissions, or use an SSH agent.'),
    'auth-denied': t('SSH rejected the login. Check the username and key. Unlock protected keys in your SSH agent first.'),
    'forward-denied': t('The SSH server denied port forwarding. Ask the host administrator about forwarding permissions.'),
    'no-service': t('SSH reached the host. Start Coder there and check the Coder port.'),
    'ssh-refused': t('The host refused SSH. Check the SSH port and whether SSH is running.'),
    dns: t('The host name could not be resolved. Check the address and network.'),
    timeout: t('Connection timed out. Check coder serve and local forwarding permissions.'),
    failed: t('Could not open the cloud console. Check the service and try again.'),
  };

  function notice(message, error = false) {
    status.classList.toggle('cloud-error', error);
    status.textContent = message;
  }

  function showStatus({ phase, target, localPort: forwardedPort }) {
    if (phase === 'connected' && forwardedPort) agentHosts.forward(forwardedPort, target.host);
    active = ['connecting', 'connected'].includes(phase);
    $('cloudActions').hidden = !active;
    form.hidden = active;
    focus.hidden = phase !== 'connected';
    $('cloudIndicator').hidden = phase !== 'connected';
    disconnect.textContent = phase === 'connecting' ? t('Cancel connection') : t('Disconnect SSH');
    if (active) {
      const name = target.user + '@' + target.host;
      notice(phase === 'connecting' ? t('Connecting to {host}…', { host: name })
        : t('SSH connected to {host}. Sign in separately. Disconnecting does not cancel cloud tasks.', { host: name }));
      if (modal.open) (focus.hidden ? disconnect : focus).focus();
    } else {
      notice(errors[phase] || '', !!errors[phase]);
      if (errors[phase] && !modal.open) setMessage(errors[phase]);
      if (phase === 'no-service' || phase === 'unverified-host') $('cloudHelp').open = true;
    }
  }

  function address(quiet = false) {
    const { host, user, port, service } = form.elements;
    const target = cloudAddress({ host: host.value.trim(), user: user.value.trim(), port: port.valueAsNumber, service: service.valueAsNumber });
    if (!target && !quiet) showStatus({ phase: 'invalid' });
    return target;
  }

  function updateHelp() {
    const port = form.elements.service;
    $('cloudStart').textContent = 'coder serve --addr 127.0.0.1:' + (port.validity.valid ? port.valueAsNumber : 7788)
      + ' --workers 1 --approve-mode ask --issue-poll-interval 0';
    const target = address(true);
    const command = installing && linuxSetupCommand(target, true);
    $('cloudSetupCommand').textContent = command || (target
      ? t('Use a regular account and a Coder port from 1024 to 65535.')
      : t('Enter a valid host, account and ports to see the command.'));
    $('cloudSetupCopy').disabled = $('cloudCheckCopy').disabled = !command;
  }

  function method(first) {
    installing = first;
    setup.hidden = !first;
    $('cloudExisting').setAttribute('aria-pressed', String(!first));
    $('cloudFirst').setAttribute('aria-pressed', String(first));
    $('cloudHelp').open = false;
    notice('');
    updateHelp();
  }

  function editAddress() {
    form.hidden = false;
    guide.hidden = true;
    $('cloudPair').hidden = false;
    $('cloudForwarded').removeAttribute('href');
    $('cloudCommand').textContent = '';
    $('cloudIssueCommand').textContent = '';
    $('cloudFallback').open = false;
    $('cloudRoute').textContent = '';
    $('cloudSetupToken').hidden = true;
    $('cloudSetupToken').querySelector('code').textContent = '';
    pair.disabled = true;
    notice('');
  }

  $('cloudEdit').onclick = () => {
    editAddress();
    form.elements.host.focus();
  };
  $('cloudExisting').onclick = () => method(false);
  $('cloudFirst').onclick = () => method(true);
  for (const id of ['cloudSetupCopy', 'cloudCheckCopy']) {
    $(id).onclick = async () => {
      const check = id === 'cloudCheckCopy';
      const command = linuxSetupCommand(address(true), check);
      if (!installing || !command) return updateHelp();
      $('cloudSetupCommand').textContent = command;
      const done = await copyText(command);
      if (!modal.open || !installing || command !== $('cloudSetupCommand').textContent) return;
      const message = check ? t('Check copied. Run it in your local Coder source folder. It will not install anything on the host.')
        : t('Install command copied. Run it in your local Coder source folder after the check passes.');
      notice(done ? message : t('Select the command and copy it manually.'), !done);
    };
  }

  function displayKey(name = '') {
    keyName = name;
    $('cloudKeyName').textContent = name || t('Default key or SSH agent');
    $('cloudClearKey').hidden = !name;
  }

  function clearKey() {
    displayKey();
    if (bridge) bridge.clearKey().catch(() => {});
  }

  function showAddresses(selected = '') {
    profiles.replaceChildren(new Option(t('New address'), ''));
    addresses.forEach((target, i) => {
      const host = target.host.includes(':') ? '[' + target.host + ']' : target.host;
      profiles.add(new Option(target.user + '@' + host + ':' + target.port + ' · Coder ' + target.service, String(i)));
    });
    profiles.value = selected;
    $('cloudForget').hidden = !selected;
    $('cloudSaved').hidden = !addresses.length;
  }

  function saveAddresses(next) {
    try {
      localStorage.setItem(storeKey, JSON.stringify(next));
      addresses = next;
      return true;
    } catch (_) {
      notice(t('Could not save this address. Check local storage permissions.'), true);
      return false;
    }
  }

  try {
    const raw = JSON.parse(localStorage.getItem(storeKey) || '[]');
    if (Array.isArray(raw)) addresses = raw.slice(0, 12).map(cloudAddress).filter(Boolean);
  } catch (_) { /* A malformed preference must not prevent connections. */ }
  showAddresses();
  updateHelp();
  profiles.addEventListener('change', () => {
    const chosen = addresses[profiles.value];
    const index = profiles.value;
    form.reset();
    profiles.value = index;
    if (chosen) {
      for (const [name, value] of Object.entries(chosen)) form.elements[name].value = value;
    }
    clearKey();
    editAddress();
    $('cloudForget').hidden = !chosen;
    notice('');
    updateHelp();
  });
  $('cloudSave').addEventListener('click', () => {
    if (!form.reportValidity()) return;
    const target = address();
    if (!target) return;
    const other = addresses.filter(a => JSON.stringify(a) !== JSON.stringify(target));
    if (other.length >= 12) return notice(t('Up to 12 saved hosts. Forget an address to add another.'), true);
    if (saveAddresses([target, ...other])) {
      showAddresses('0');
      notice(t('Address, username and ports saved on this device. Keys and tokens are excluded.'));
    }
  });
  $('cloudForget').addEventListener('click', () => {
    if (!profiles.value) return;
    if (saveAddresses(addresses.filter((_, i) => String(i) !== profiles.value))) {
      showAddresses();
      profiles.dispatchEvent(new Event('change'));
      notice(t('Saved address removed.'));
      form.elements.host.focus();
    }
  });

  if (bridge) {
    $('cloudIdentity').hidden = false;
    $('cloudKey').addEventListener('click', async () => {
      const button = $('cloudKey');
      button.disabled = true;
      try {
        const key = await bridge.chooseKey(document.documentElement.lang);
        if (key?.error) showStatus({ phase: key.error });
        else if (key?.name) { displayKey(key.name); notice(''); }
      } catch (_) { showStatus({ phase: 'identity-file' }); }
      finally { button.disabled = false; }
    });
    $('cloudClearKey').addEventListener('click', clearKey);
    bridge.onChange(showStatus);
    bridge.status().then(showStatus).catch(() => showStatus({ phase: 'failed' }));
    focus.addEventListener('click', () => bridge.focus().catch(() => showStatus({ phase: 'failed' })));
    disconnect.addEventListener('click', () => bridge.disconnect().catch(() => showStatus({ phase: 'failed' })));
  } else {
    submit.textContent = t('Prepare SSH command');
    localPort.value = location.port === '17788' ? '17789' : '17788';
  }
  document.querySelectorAll('[data-cloud-open]').forEach(button => button.addEventListener('click', () => {
    if (!state.token) return;
    showNavigation(false);
    if (button.id === 'studioHost' && agentIDs.identity(state.selected)) return agentHosts.open();
    modal.showModal();
    if (!active) ($('cloudSaved').hidden ? form.elements.host : profiles).focus();
    else (focus.hidden ? disconnect : focus).focus();
  }));
  $('cloudClose').addEventListener('click', () => modal.close());
  $('cloudCopy').addEventListener('click', async () => {
    notice(await copyText($('cloudCommand').textContent) ? t('Copied') : t('Select the command and copy it manually.'));
  });
  $('cloudIssueCopy').addEventListener('click', async () => {
    const cmd = $('cloudIssueCommand').textContent;
    if (!cmd || guide.hidden) return;
    notice(await copyText(cmd) ? t('Copied') : t('Select the command and copy it manually.'));
  });
  form.addEventListener('input', event => {
    if (event.target === profiles) return;
    showAddresses();
    editAddress();
    updateHelp();
  });
  modal.addEventListener('close', () => {
    if (!bridge) {
      editAddress();
      form.reset();
      showAddresses();
      method(false);
    }
  });

  function command(target) {
    const local = localPort.valueAsNumber;
    const valid = localPort.validity.valid && local !== Number(location.port);
    $('cloudCopy').disabled = pair.disabled = !valid;
    $('cloudForwarded').hidden = !valid;
    const issue = valid && cloudPairCommand(target, installing);
    $('cloudIssue').hidden = !issue;
    $('cloudIssueCommand').textContent = issue || '';
    if (valid && !issue) $('cloudFallback').open = true;
    $('cloudRoute').textContent = target.user + '@' + target.host + ' · SSH ' + target.port + ' · Coder ' + target.service;
    $('cloudSetupToken').hidden = !installing;
    $('cloudSetupToken').querySelector('code').textContent = installing
      ? '~/.coder-agent-' + target.service + '/state/threads3/sessions/service/operator-token' : '';
    if (!valid) {
      $('cloudCommand').textContent = '';
      $('cloudForwarded').removeAttribute('href');
      return notice(t('Choose another local port between 1024 and 65535.'), true);
    }
    notice('');
    $('cloudCommand').textContent = 'ssh -F /dev/null -NTax -o StrictHostKeyChecking=yes -o ExitOnForwardFailure=yes -L 127.0.0.1:' +
      local + ':127.0.0.1:' + target.service + ' -p ' + target.port + ' -l ' + target.user + ' ' + target.host;
    $('cloudForwarded').href = 'http://127.0.0.1:' + local + '/coder/console/?via=ssh';
  }
  pair.onclick = () => {
    const target = address(true);
    if (guide.hidden || !target || !localPort.validity.valid || localPort.valueAsNumber === Number(location.port)) return;
    agentHosts.forward(localPort.valueAsNumber, target.host);
    agentHosts.open(true);
    const fields = $('agentPair').elements;
    (fields.alias.value ? fields.ticket : fields.alias).focus();
  };
  localPort.addEventListener('input', () => {
    const target = address();
    if (target) command(target);
  });
  form.addEventListener('submit', async event => {
    event.preventDefault();
    if (!state.token || active || submit.disabled) return;
    const target = address();
    if (!target) return;
    if (installing && !linuxSetupCommand(target)) {
      notice(t('Use a regular account and a Coder port from 1024 to 65535.'), true);
      return;
    }
    if (bridge) {
      submit.disabled = true;
      try {
        await bridge.connect({ ...target, useSelectedKey: !!keyName, language: document.documentElement.lang });
      } catch (_) {
        showStatus({ phase: 'failed' });
      } finally {
        submit.disabled = false;
      }
    } else {
      command(target);
      form.hidden = true;
      $('cloudPair').hidden = true;
      guide.hidden = false;
      modal.scrollTop = 0;
      (localPort.validity.valid ? $('cloudCopy') : localPort).focus();
    }
  });
}
