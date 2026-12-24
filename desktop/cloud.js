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

function sshArgs(target, socketPath) {
  const { host, user, port, service } = targetOf(target);
  return ['-F', '/dev/null', '-N', '-T', '-a', '-x',
    '-o', 'BatchMode=yes', '-o', 'StrictHostKeyChecking=yes', '-o', 'UpdateHostKeys=no',
    '-o', 'ExitOnForwardFailure=yes', '-o', 'ConnectTimeout=10',
    '-o', 'ServerAliveInterval=15', '-o', 'ServerAliveCountMax=2',
    '-L', socketPath + ':127.0.0.1:' + service, '-p', String(port), '-l', user, host];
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
function tunnel(target, onExit, start = spawn) {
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
      child = start('/usr/bin/ssh', sshArgs(target, socketPath), { stdio: 'ignore', shell: false });
      child.once('error', () => fail('ssh-missing'));
      child.once('exit', () => fail('ssh-exit'));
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
    confirming = true;
    let consent;
    try {
      consent = await dialog.showMessageBox(owner, {
        type: 'question', title: 'Coder · SSH', defaultId: 0, cancelId: 0,
        buttons: zh ? ['取消', '连接'] : ['Cancel', 'Connect'],
        message: (zh ? '使用本机 SSH 身份连接 ' : 'Use your SSH identity to connect to ') + user + '@' + host + '?',
        detail: 'SSH ' + port + ' → 127.0.0.1:' + service + '\n' +
          (zh ? '在独立窗口中登录云端 Coder。本机任务和令牌不会迁移。' :
            'Sign in separately. Local tasks and credentials stay here.'),
      });
    } finally { confirming = false; }
    if (consent.response !== 1 || !trusted(event)) return send({ phase: 'closed' });
    const connection = { status: { phase: 'connecting', target } };
    active = connection;
    send(connection.status);
    try {
      connection.tunnel = tunnel(target, reason => { if (active === connection) stop(reason); });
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
      connection.status = { phase: 'connected', target };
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

module.exports = { installCloud, tunnel, targetOf, sshArgs };
