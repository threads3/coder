'use strict';

const { test } = require('node:test');
const assert = require('node:assert/strict');
const { EventEmitter } = require('node:events');
const fs = require('node:fs');
const http = require('node:http');
const { sshArgs, targetOf, tunnel, installCloud } = require('./cloud');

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
