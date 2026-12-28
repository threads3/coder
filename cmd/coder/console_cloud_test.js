'use strict';

const fs = require('node:fs');
const path = require('node:path');
const os = require('node:os');
const { spawnSync } = require('node:child_process');
const test = require('node:test');
const assert = require('node:assert/strict');
const vm = require('node:vm');

const source = fs.readFileSync(path.join(__dirname, 'console_cloud.js'), 'utf8');
const setup = vm.runInNewContext(source + '\nlinuxSetupCommand', { URL });
const address = { host:'example.test', user:'alice', port:2202, service:8877 };

test('the operator can choose a read-only terminal check or an explicit private installation', () => {
  assert.equal(setup(address), 'bash scripts/setup-linux-agent.sh --install --host example.test --user alice --ssh-port 2202 --port 8877');
  assert.equal(setup(address,true), setup(address).replace('--install','--check'));
  assert.equal(setup({...address, host:'2001:db8::5'}).includes('--host 2001:db8::5 '),true);
  for (const change of [
    { user:'root' }, { user:'--user' }, { service:80 }, { service:7788.5 }, { port:65536 },
    { host:'-option' }, { host:'a.b/other' }, { host:'ab\ncd' }, { host:'user@dev' },
    { user:'a b' }, { host:'host;date' }, { port:'22' }, { service:NaN },
  ]) {
    assert.equal(setup({...address,...change}), '');
    assert.equal(setup({...address,...change},true), '');
  }
  assert.equal(setup(null),'');
});

test('Linux setup rejects ambiguous modes, unsafe destinations and malformed values before SSH', {skip:process.platform === 'win32'}, () => {
  const file = path.resolve(__dirname, '../../scripts/setup-linux-agent.sh');
  const run = (...args) => spawnSync('bash',[file,...args],{ encoding:'utf8',timeout:3000 });
  assert.equal(run('--help').status,0);
  // All examples are invalid, even on a machine with a configured SSH agent.
  for (const args of [
    [], ['--install','--check'], ['--check','--user','-bad','--host','example.test'],
    ['--check','--user','root','--host','example.test'],
    ['--install','--user','alice','--host','a;b'], ['--check','--user','alice','--host','x','--port','-1'],
    ['--check','--host','x','--user','alice','--port','014'],
    ['--install','--host','x','--user','alice','--directory','/tmp/a/../b'],
    ['--install','--host','x','--user','alice','--directory',"/tmp/a'b"],
  ]) {
    const result = run(...args);
    assert(result.status === 1 || result.status === 2, result.stderr);
    assert.doesNotMatch(result.stdout,/Checking/);
  }
});

// Run both halves of the real installer with a private test HOME and command
// shims. No network, credentials, build, or system service is used.
test('Linux setup only starts a checked upload and never replaces an installation', {skip:process.platform === 'win32'}, t => {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), 'coder-host-guide-'));
  t.after(() => fs.rmSync(home, { recursive:true, force:true }));
  const bin = path.join(home, 'bin');
  const dest = path.join(home, '.coder-agent-8877');
  fs.mkdirSync(bin);
  const shim = (name, script) => fs.writeFileSync(path.join(bin,name), '#!/bin/bash\nset -eu\n' + script + '\n', { mode:0o700 });
  shim('ssh', String.raw`
    [[ "$*" == *"StrictHostKeyChecking=yes"* && "$*" == *"ClearAllForwardings=yes"* ]]
    [[ "$*" == *"-p 2202 -l alice example.test "* ]]
    while (( $# > 1 )); do shift; done
    if [[ "$CORRUPT" == 1 && "$1" == *"coder.upload"* ]]; then
      { cat; printf broken; } | /bin/sh -c "$1"
    else
      exec /bin/sh -c "$1"
    fi`);
  shim('go', String.raw`
    if [[ "$1" == version ]]; then exit 0; fi
    [[ "$1" == build && "$GOOS/$GOARCH" == linux/amd64 && "$CGO_ENABLED" == 0 ]]
    while [[ "$1" != -o ]]; do shift; done
    printf 'test executable' > "$2"`);
  shim('uname', 'echo Linux x86_64');
  shim('id', 'echo 1000');
  shim('bwrap', 'exit 1');
  shim('git', 'exit 1');
  shim('ss', 'printf %s "$BUSY"');
  shim('curl', '[[ "$*" == *"http://127.0.0.1:8877/coder/console/"* ]]');
  shim('systemctl', '[[ "$*" == *"show --property=Version"* || -s "$HOME/started" ]]');
  shim('systemd-run', String.raw`
    [[ "$*" == *"--unit=coder-agent-8877"* && "$*" == *"--approve-mode ask"* ]]
    [[ "$*" == *"--addr 127.0.0.1:8877"* && "$*" != *"--independent-agent"* ]]
    [[ "$*" == *"--setenv=CODER_HOME=$PWD/state"* && "$*" == *"--setenv=THREADS3_CONFIG_DIR=$PWD/config"* ]]
    [[ -x coder && "$(cat coder)" == 'test executable' ]]
    mkdir -p state/threads3/sessions/service
    echo fixture > state/threads3/sessions/service/operator-token
    echo started >> "$HOME/started"`);
  if (spawnSync('sha256sum',['--version']).error?.code === 'ENOENT') shim('sha256sum','exec shasum -a 256 "$@"');
  const file = path.resolve(__dirname, '../../scripts/setup-linux-agent.sh');
  const run = (mode, extra) => spawnSync('bash',[file,mode,'--host','example.test','--user','alice',
    '--ssh-port','2202','--port','8877'], { encoding:'utf8', timeout:10000,
    env:{ HOME:home, TMPDIR:home, PATH:bin+path.delimiter+process.env.PATH, BUSY:'', CORRUPT:'', ...extra } });
  const check = run('--check');
  assert.equal(check.status,0,check.stderr);
  assert.equal(fs.existsSync(dest),false);
  assert.match(run('--install',{BUSY:'LISTEN'}).stderr,/Port 8877 is in use/);
  assert.match(run('--install',{CORRUPT:'1'}).stderr,/Incomplete upload/);
  assert.equal(fs.existsSync(dest),false);
  assert.equal(fs.existsSync(path.join(home,'started')),false);
  const install = run('--install');
  assert.equal(install.status,0,install.stderr);
  assert.match(install.stdout,/Console ready/);
  assert.equal(fs.statSync(dest).mode & 0o777,0o700);
  assert.equal(fs.statSync(path.join(dest,'coder')).mode & 0o777,0o700);
  assert.match(run('--install').stderr,/Destination already exists/);
  assert.equal(fs.readFileSync(path.join(home,'started'),'utf8'),'started\n');
});
test('the second SSH terminal issues one pinned invitation without fetching the host token', () => {
  const command = vm.runInNewContext(source + '\ncloudPairCommand', { URL });
  const start = "ssh -F /dev/null -Tax -o StrictHostKeyChecking=yes -o ClearAllForwardings=yes -p 2202 -l alice example.test ";
  assert.equal(command(address), start + "'coder pair-device --port 8877'");
  assert.equal(command(address,true), start + "'CODER_HOME=\"$HOME/.coder-agent-8877/state\" \"$HOME/.coder-agent-8877/coder\" pair-device --port 8877'");
  for (const change of [
    {user:'-o'}, {user:'$(anything)'}, {port:'23'}, {service:81}, {host:'-v'}, {host:"host'"},
    {host:'a b'}, {host:'xyz\n'}, {service:'1234;echo'}, {service:1.5}, {service:Infinity}
  ]) assert.equal(command({...address, ...change}, true), '');
});
