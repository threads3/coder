'use strict';

const { test } = require('node:test');
const assert = require('node:assert/strict');
const { EventEmitter } = require('node:events');
const fs = require('node:fs');
const http = require('node:http');
const { sshArgs, targetOf, tunnel, installCloud, sshFailure } = require('./cloud');

const target = { host: 'dev.example.com', user: 'coder', port: 2222, service: 7788 };

test('plain destinations only; never hand arguments to a shell', () => {
  for (const host of ['dev.example.com', '192.0.2.12', '2001:db8::1']) {
    assert.equal(targetOf({ ...target, host }).host, host);
  }
  for (const bad of [{ host: '-F' }, { host: 'user@host' }, { host: '2001:db8::1%zone' },
    { host: 'foo bar' }, { host: 'https://host' }, { user: 'two words' }, { user: '-F' },
    { port: 0 }, { port: '22' }, { service: 1.5 }, { service: 65536 }]) {
    assert.throws(() => targetOf({ ...target, ...bad }), /invalid/);
  }
  const args = sshArgs(target, '/tmp/example');
  for (const entry of ['-N', '-a', '-T', '-x', 'StrictHostKeyChecking=yes', 'BatchMode=yes',
    'ExitOnForwardFailure=yes', 'UpdateHostKeys=no']) assert.ok(args.includes(entry));
  assert.deepEqual(args.slice(-7), ['-L', '/tmp/example:127.0.0.1:7788', '-p', '2222', '-l', 'coder', 'dev.example.com']);
});

// Exercise the real loopback listener and Unix socket with a disposable HTTP
// fixture in place of OpenSSH. No home directory, agent, key or host required.
function fixture(t, marker) {
  const child = new EventEmitter();
  const server = http.createServer((req, res) => {
    assert.equal(req.headers.authorization, undefined);
    res.writeHead(200, { 'X-Coder-Service': marker });
    res.end('cloud console');
  });
  child.exitCode = null;
  child.kill = () => { child.killed = true; server.close(); };
  let socket;
  let reason;
  const link = tunnel(target, value => { reason = value; }, (command, args, options) => {
    assert.equal(command, '/usr/bin/ssh');
    assert.equal(options.shell, false);
    socket = args[args.indexOf('-L') + 1].split(':')[0];
    server.listen(socket);
    return child;
  });
  t.after(() => { link.close(); server.close(); });
  return { child, link, socket, reason: () => reason };
}

test('only a Coder service gets an isolated loopback endpoint, closing releases it', async t => {
  const { link, child, socket } = fixture(t, 'coder');
  const url = await link.ready;
  assert.equal(url.hostname, '127.0.0.1');
  assert.equal(url.pathname, '/coder/console/');
  assert.equal(await (await fetch(url)).text(), 'cloud console');
  link.close();
  link.close();
  assert.equal(child.killed, true);
  assert.equal(fs.existsSync(socket), false);
  await assert.rejects(fetch(url));
});

test('unrecognized services never open a console', async t => {
  const { link, child } = fixture(t, 'unrelated');
  await assert.rejects(link.ready, /wrong-service/);
  assert.equal(child.killed, true);
});

test('connection loss cancels the forwarding endpoint and reports the exit', async t => {
  const { link, child, reason } = fixture(t, 'coder');
  const url = await link.ready;
  child.emit('exit', 255);
  assert.equal(reason(), 'ssh-exit');
  await assert.rejects(fetch(url));
});

test('only the verified owner can request a native confirmation, cancellation opens nothing', async () => {
  const origin = 'http://127.0.0.1:7788';
  const owner = new EventEmitter();
  const frame = { url: origin + '/coder/console/#tasks' };
  const replies = [];
  owner.isDestroyed = () => false;
  owner.webContents = { mainFrame: frame, send: (_, data) => replies.push(data) };
  let action;
  let confirmations = 0;
  const ipcMain = {
    handle: (_, fn) => { action = fn; },
    removeHandler: () => { action = null; },
  };
  const dialog = { showMessageBox: async () => { confirmations++; return { response: 0 }; } };
  installCloud({ ipcMain, dialog }, owner, origin);
  const event = { sender: owner.webContents, senderFrame: frame };
  await assert.rejects(action({ ...event, sender: {} }, 'connect', target), /untrusted/);
  await assert.rejects(action({ ...event, senderFrame: { ...frame } }, 'connect', target), /untrusted/);
  await action(event, 'connect', { ...target, host: '' });
  assert.equal(confirmations, 0);
  await action(event, 'connect', target);
  assert.equal(confirmations, 1);
  assert.deepEqual(replies, [{ phase: 'invalid' }, { phase: 'closed' }]);
  owner.emit('closed');
  assert.equal(action, null);
});

test('SSH failures suggest distinct remedies and never include raw diagnostics', () => {
  for (const [sample, phase] of [
    ['REMOTE HOST IDENTIFICATION HAS CHANGED!\nHost key verification failed.', 'key-changed'],
    ['Host key verification failed.', 'unverified-host'],
    ['Load key "/private/fixture": bad permissions\nPermission denied (publickey).', 'identity-file'],
    ['Permission denied (publickey).', 'auth-denied'],
    ['channel 2: open failed: administratively prohibited: open failed', 'forward-denied'],
    ['channel 2: open failed: connect failed: Connection refused', 'no-service'],
    ['connect to host fixture port 22: Connection refused', 'ssh-refused'],
    ['Could not resolve hostname fixture', 'dns'],
    ['Operation timed out', 'timeout'],
    ['random server banner with a private account path', 'ssh-exit'],
  ]) assert.equal(sshFailure(sample), phase);
});

test('identity files use one argument selected in the main process', () => {
  const file = '/tmp/test key.pem';
  const args = sshArgs(target, '/tmp/forward', file);
  assert.ok(args.includes('IdentitiesOnly=yes'));
  assert.equal(args[args.indexOf('-i') + 1], file);
  const plain = sshArgs({ ...target, identity: file, privateKey: 'ignored' }, '/tmp/forward');
  assert.equal(plain.includes('-i'), false);
  assert.equal(plain.join(' ').includes(file), false);
});

test('failed forwarding closes the private listener during startup', async t => {
  const child = new EventEmitter();
  child.stderr = new EventEmitter();
  child.exitCode = null;
  child.kill = () => { child.killed = true; };
  let socket;
  const reasons = [];
  const link = tunnel(target, reason => reasons.push(reason), (_cmd, args, options) => {
    assert.equal(options.stdio[2], 'pipe');
    socket = args[args.indexOf('-L') + 1].split(':')[0];
    return child;
  });
  t.after(link.close);
  child.stderr.emit('data', 'channel 2: open failed: connect failed: ');
  child.stderr.emit('data', 'Connection refused\n');
  child.emit('exit', 255);
  await assert.rejects(link.ready, /closed/);
  assert.deepEqual(reasons, ['no-service']);
  assert.equal(child.killed, true);
  assert.equal(fs.existsSync(require('node:path').dirname(socket)), false);
});

test('key chooser returns a basename only and a cancelled confirmation never starts a tunnel', async () => {
  const origin = 'http://127.0.0.1:7788';
  const owner = new EventEmitter();
  const frame = { url: origin + '/coder/console/#tasks' };
  const events = [];
  owner.isDestroyed = () => false;
  owner.webContents = { mainFrame: frame, send: (_, data) => events.push(data) };
  let action, request, opens = 0;
  const ipcMain = { handle: (_, fn) => { action = fn; }, removeHandler() {} };
  const dialog = {
    showOpenDialog: async () => { opens++; return { filePaths: [__filename], canceled: false }; },
    showMessageBox: async (_parent, options) => { request = options; return { response: 0 }; },
  };
  installCloud({ ipcMain, dialog }, owner, origin);
  const event = { sender: owner.webContents, senderFrame: frame };
  await assert.rejects(action({ ...event, senderFrame: { ...frame } }, 'choose-key'), /untrusted/);
  assert.equal(opens, 0);
  await action(event, 'connect', { ...target, useSelectedKey: true, path: __filename });
  assert.deepEqual(events, [{ phase: 'identity-file' }]);
  assert.deepEqual(await action(event, 'choose-key', 'en'), { name: 'cloud_test.js' });
  await action(event, 'connect', { ...target, useSelectedKey: true, path: '/ignored-file' });
  assert.ok(request.detail.includes(__filename));
  assert.ok(!request.detail.includes('/ignored-file'));
  assert.equal(JSON.stringify(events).includes(__dirname), false);
  await action(event, 'clear-key');
  await action(event, 'connect', { ...target, useSelectedKey: true });
  assert.equal(events.at(-1).phase, 'identity-file');
  owner.emit('closed');
});
