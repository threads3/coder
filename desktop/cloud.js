'use strict';

// Only the verified local console may ask for a tunnel. The remote console
// receives its own ephemeral session and no local bridge or credentials.
const { spawn } = require('node:child_process');
const fs = require('node:fs');
const http = require('node:http');
const net = require('node:net');
const path = require('node:path');
const { setTimeout: delay } = require('node:timers/promises');

function targetOf(input) {
  const { host, user, port, service } = input || {};
  const validPort = n => Number.isInteger(n) && n > 0 && n <= 65535;
  if (typeof host !== 'string' || host.length > 253 || host.includes('%') ||
      (!net.isIP(host) && (/^[\d.]+$/.test(host) || !host.split('.').every(label =>
        /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$/.test(label)))) ||
      typeof user !== 'string' || !/^[A-Za-z_][A-Za-z0-9_.-]{0,63}$/.test(user) ||
      !validPort(port) || !validPort(service)) throw new Error('invalid');
  return { host, user, port, service };
}

function sshArgs(target, socketPath, identity = '') {
  const { host, user, port, service } = targetOf(target);
  return ['-F', '/dev/null', '-N', '-T', '-a', '-x',
    '-o', 'BatchMode=yes', '-o', 'StrictHostKeyChecking=yes', '-o', 'UpdateHostKeys=no',
    ...(identity ? ['-o', 'IdentitiesOnly=yes', '-i', identity] : []),
    '-o', 'ExitOnForwardFailure=yes', '-o', 'ConnectTimeout=10',
    '-o', 'ServerAliveInterval=15', '-o', 'ServerAliveCountMax=2',
    '-L', socketPath + ':127.0.0.1:' + service, '-p', String(port), '-l', user, host];
}

// Never expose raw SSH diagnostics (which may contain local paths, server
// banners or account details) to a renderer. Use stable, actionable states.
function sshFailure(output) {
  if (/REMOTE HOST IDENTIFICATION HAS CHANGED|host key for .* has changed/i.test(output)) return 'key-changed';
  if (/Host key verification failed|No .* host key is known/i.test(output)) return 'unverified-host';
  if (/bad permissions|unprotected private key|load key .*:|identity file .* not accessible/i.test(output)) return 'identity-file';
  if (/permission denied|authentication failed|too many authentication failures/i.test(output)) return 'auth-denied';
  if (/administratively prohibited|forwarding disabled|cannot listen to port/i.test(output)) return 'forward-denied';
  if (/open failed: connect failed|connect failed: connection refused/i.test(output)) return 'no-service';
  if (/could not resolve hostname|name or service not known/i.test(output)) return 'dns';
  if (/connection refused/i.test(output)) return 'ssh-refused';
  if (/timed out|no route to host|network is unreachable/i.test(output)) return 'timeout';
  return 'ssh-exit';
}

function probe(socketPath) {
  return new Promise(resolve => {
    const req = http.get({ socketPath, path: '/coder/console/', agent: false }, res => {
      const ok = res.statusCode === 200 && res.headers['x-coder-service'] === 'coder';
      res.destroy();
      resolve(ok ? 'ready' : 'wrong-service');
    });
    req.on('error', () => resolve('unavailable'));
    req.setTimeout(1200, () => req.destroy());
  });
}

// OpenSSH binds a socket in a private directory. Keep ownership of the
// ephemeral TCP listener throughout, including the initial readiness check.
function tunnel(target, onExit, start = spawn, identity = '') {
  const dir = fs.mkdtempSync('/tmp/coder-cloud-');
  const socketPath = path.join(dir, 'service');
  let child;
  let closed = false;
  const peers = new Set();
  const listener = net.createServer(local => {
    if (closed) return local.destroy();
    const remote = net.connect(socketPath);
    for (const peer of [local, remote]) {
      peers.add(peer);
      peer.on('error', () => peer.destroy());
      peer.on('close', () => {
        peers.delete(peer);
        (peer === local ? remote : local).destroy();
      });
    }
    local.pipe(remote).pipe(local);
  });
  function close() {
    if (closed) return;
    closed = true;
    listener.close();
    for (const peer of peers) peer.destroy();
    if (child && child.exitCode === null && !child.killed) child.kill();
    try { fs.rmSync(dir, { recursive: true, force: true }); } catch (_) {}
  }
  function fail(reason) {
    if (closed) return;
    close();
    onExit(reason);
  }
  const ready = (async () => {
    try {
      let output = '';
      child = start('/usr/bin/ssh', sshArgs(target, socketPath, identity), {
        stdio: ['ignore', 'ignore', 'pipe'], shell: false, env: { ...process.env, LC_ALL: 'C' },
      });
      child.stderr?.on('data', chunk => {
        output = (output + chunk.toString()).slice(-4096);
        const failure = sshFailure(output);
        // OpenSSH can keep the control connection alive when the service
        // is unreachable. A denied open must not appear to be connected.
        if (failure === 'forward-denied' || failure === 'no-service') fail(failure);
      });
      child.once('error', () => fail('ssh-missing'));
      child.once('exit', () => fail(sshFailure(output)));
      const deadline = Date.now() + 18000;
      while (!closed && Date.now() < deadline) {
        const result = await probe(socketPath);
        if (closed) break;
        if (result === 'wrong-service') throw new Error(result);
        if (result === 'ready') {
          await new Promise((resolve, reject) => {
            listener.once('error', reject);
            listener.listen(0, '127.0.0.1', resolve);
          });
          if (closed) {
            listener.close();
            break;
          }
          return new URL('http://127.0.0.1:' + listener.address().port + '/coder/console/');
        }
        await delay(250);
      }
      throw new Error(closed ? 'closed' : 'timeout');
    } catch (error) {
      close();
      throw error;
    }
  })();
  return { ready, close };
}

function installCloud({ ipcMain, BrowserWindow, dialog }, owner, origin) {
  let active;
  let confirming = false;
  let identity = '';
  function send(status) {
    if (!owner.isDestroyed()) owner.webContents.send('cloud:change', status);
  }
  function stop(reason = 'closed') {
    const old = active;
    active = null;
    if (!old) return;
    old.tunnel?.close();
    if (old.window && !old.window.isDestroyed()) old.window.destroy();
    send({ phase: reason });
  }
  function trusted(event) {
    const frame = event.senderFrame;
    return !owner.isDestroyed() && event.sender === owner.webContents &&
      frame && frame === owner.webContents.mainFrame && frame.url.split(/[?#]/)[0] === origin + '/coder/console/';
  }
  ipcMain.handle('cloud:action', async (event, action, input) => {
    if (!trusted(event)) throw new Error('untrusted');
    if (action === 'status') return active?.status || { phase: 'closed' };
    if (action === 'choose-key' && !confirming && !active) {
      confirming = true;
      try {
        const selection = await dialog.showOpenDialog(owner, {
          title: input === 'zh-CN' ? '选择本机 SSH 身份文件' : 'Choose a local SSH identity file',
          properties: ['openFile', 'showHiddenFiles'],
        });
        if (selection.canceled || !trusted(event)) return;
        const file = selection.filePaths[0];
        // OpenSSH expands % tokens and environment placeholders in paths.
        // Refuse ambiguous selections. Only OpenSSH reads the actual key.
        if (!file || !path.isAbsolute(file) || /[%$\x00-\x1f\x7f]/.test(file) || !fs.statSync(file).isFile()) {
          return { error: 'identity-file' };
        }
        identity = file;
        return { name: path.basename(identity) };
      } catch (_) { return { error: 'identity-file' }; }
      finally { confirming = false; }
    }
    if (action === 'clear-key' && !confirming) { identity = ''; return; }
    if (action === 'disconnect') { stop(); return; }
    if (action === 'focus') {
      if (active?.window?.isMinimized()) active.window.restore();
      active?.window?.focus();
      return;
    }
    if (action !== 'connect' || confirming || active) return;
    let target;
    try { target = targetOf(input); } catch (_) { return send({ phase: 'invalid' }); }
    const { user, host, port, service } = target;
    const zh = input.language === 'zh-CN';
    // The renderer can request the native selection, never supply its path.
    const key = input.useSelectedKey === true ? identity : '';
    if (input.useSelectedKey && !key) return send({ phase: 'identity-file' });
    confirming = true;
    let consent;
    try {
      consent = await dialog.showMessageBox(owner, {
        type: 'question', title: 'Coder · SSH', defaultId: 0, cancelId: 0,
        buttons: zh ? ['取消', '连接'] : ['Cancel', 'Connect'],
        message: (zh ? '使用本机 SSH 身份连接 ' : 'Use your SSH identity to connect to ') + user + '@' + host + '?',
        detail: 'SSH ' + port + ' → 127.0.0.1:' + service + '\n' +
          (key ? (zh ? '身份文件 ' : 'Identity file ') + key + '\n' : '') +
          (zh ? '在独立窗口中登录云端 Coder。本机任务和令牌不会迁移。' :
            'Sign in separately. Local tasks and credentials stay here.'),
      });
    } finally { confirming = false; }
    if (consent.response !== 1 || !trusted(event)) return send({ phase: 'closed' });
    const connection = { status: { phase: 'connecting', target } };
    active = connection;
    send(connection.status);
    try {
      connection.tunnel = tunnel(target, reason => { if (active === connection) stop(reason); }, spawn, key);
      const url = await connection.tunnel.ready;
      if (active !== connection) return;
      const title = 'Coder · SSH · ' + user + '@' + host;
      const remote = new BrowserWindow({
        title, width: 1350, height: 900, show: false, autoHideMenuBar: true,
        webPreferences: {
          partition: 'cloud-' + require('node:crypto').randomUUID(),
          contextIsolation: true, sandbox: true, nodeIntegration: false, webSecurity: true,
        },
      });
      connection.window = remote;
      const contents = remote.webContents;
      // Keep requests in the isolated tunnel. A remote web app has no
      // reason to contact other loopback services or external endpoints.
      contents.session.webRequest.onBeforeRequest((details, done) => {
        try {
          const dest = new URL(details.url);
          done({ cancel: dest.origin !== url.origin && !['about:', 'data:'].includes(dest.protocol) });
        } catch (_) { done({ cancel: true }); }
      });
      contents.session.setPermissionRequestHandler((_wc, _permission, answer) => answer(false));
      contents.session.setPermissionCheckHandler(() => false);
      contents.setWindowOpenHandler(() => ({ action: 'deny' }));
      contents.on('page-title-updated', e => e.preventDefault());
      const guard = (e, dest) => {
        if (dest.split(/[?#]/)[0] !== url.href) e.preventDefault();
      };
      contents.on('will-navigate', guard);
      contents.on('will-redirect', guard);
      remote.on('closed', () => { if (active === connection) stop(); });
      await remote.loadURL(url.href + '?via=ssh');
      if (active !== connection) return;
      remote.show();
      connection.status = { phase: 'connected', target, localPort: Number(url.port) };
      send(connection.status);
    } catch (err) {
      if (active === connection) stop(['timeout', 'wrong-service'].includes(err.message) ? err.message : 'failed');
    }
  });
  owner.once('closed', () => {
    ipcMain.removeHandler('cloud:action');
    stop();
  });
}

module.exports = { installCloud, tunnel, targetOf, sshArgs, sshFailure };
