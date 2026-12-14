'use strict';

// electron-builder architecture flags and the embedded Go service build must
// not be allowed to drift apart. npm runs lifecycle scripts as separate shell
// commands, so arguments such as `npm run dist -- --arm64` would otherwise be
// seen only by electron-builder after build-service had already compiled the
// host architecture. This small orchestrator owns the fixed v0 target matrix,
// resolves one target architecture first, compiles the matching service, and
// then invokes electron-builder with aligned arguments.

const { spawnSync } = require('node:child_process');
const path = require('node:path');

function fail(message) {
  process.stderr.write('error: ' + message + '\n');
  process.exit(1);
}

const hostArch = {
  x64: 'x64',
  arm64: 'arm64',
}[process.arch];
if (!hostArch) fail('unsupported desktop packaging host architecture: ' + process.arch);

const electronToGoArch = {
  x64: 'amd64',
  arm64: 'arm64',
};
const supportedFlag = {
  '--x64': 'x64',
  '--x64=true': 'x64',
  '--arm64': 'arm64',
  '--arm64=true': 'arm64',
};
const unsupportedFlags = new Set([
  '--ia32',
  '--ia32=true',
  '--armv7l',
  '--armv7l=true',
  '--universal',
  '--universal=true',
]);
const disabledArchFlags = new Set([
  '--x64=false',
  '--no-x64',
  '--arm64=false',
  '--no-arm64',
  '--ia32=false',
  '--no-ia32',
  '--armv7l=false',
  '--no-armv7l',
  '--universal=false',
  '--no-universal',
]);

function resolveTargetArch(args) {
  const requested = [];
  for (let index = 0; index < args.length; index++) {
    const arg = args[index];
    // yargs boolean options also accept a separate true/false token. Mirror
    // that exact shape here rather than treating `--arm64 false` as positive;
    // electron-builder will see the same tokens and interpret the separated
    // value as false.
    let separatedValue = null;
    if (!arg.includes('=') && (args[index + 1] === 'true' || args[index + 1] === 'false')) {
      separatedValue = args[index + 1] === 'true';
      index++;
    }
    if (supportedFlag[arg]) {
      if (separatedValue !== false) requested.push(supportedFlag[arg]);
      continue;
    }
    if (unsupportedFlags.has(arg)) {
      if (separatedValue !== false) {
        fail(arg + ' is not supported by desktop distribution v0; supported Linux architectures are x64 and arm64');
      }
      continue;
    }
    if (disabledArchFlags.has(arg)) continue;
    if (/^(?:--linux(?:=|$)|-l(?:=|$))/.test(arg)) {
      fail('the v0 distribution scripts own the Linux target matrix; use --x64 or --arm64 to choose the single supported package architecture');
    }
    if (/^(?:--publish(?:=|$)|-p(?:=|$))/.test(arg)) {
      fail('the v0 distribution scripts always pass --publish never; do not turn a packaging smoke into a release upload');
    }
  }
  const unique = [...new Set(requested)];
  if (unique.length > 1) {
    fail('desktop distribution v0 supports one architecture per package build because it embeds one service binary');
  }
  return {
    electronArch: unique[0] || hostArch,
    explicit: unique.length === 1,
  };
}

function validateServiceOverride(name, expected) {
  const actual = process.env[name];
  if (actual && actual !== expected) {
    fail(name + '=' + actual + ' conflicts with the desktop package target ' + expected + '; remove the override or choose the matching electron-builder architecture');
  }
}

function run(command, args, env) {
  const result = spawnSync(command, args, {
    cwd: __dirname,
    env,
    stdio: 'inherit',
  });
  if (result.error) throw result.error;
  if (result.status !== 0) process.exit(result.status || 1);
}

const mode = process.argv[2];
const extraArgs = process.argv.slice(3);
const baseArgs = {
  // Even an unpacked build is a Linux distribution artifact in v0. Without an
  // explicit platform electron-builder defaults to the host OS, so running
  // dist:dir on macOS would otherwise pair a macOS shell with the Linux
  // service compiled above.
  dir: ['--linux', '--dir', '--publish', 'never'],
  full: ['--linux', 'AppImage', 'deb', '--publish', 'never'],
}[mode];
if (!baseArgs) fail('usage: node dist.js <dir|full> [--x64|--arm64] [electron-builder options]');

const target = resolveTargetArch(extraArgs);
const goArch = electronToGoArch[target.electronArch];
validateServiceOverride('CODER_PACKAGE_GOOS', 'linux');
validateServiceOverride('CODER_PACKAGE_GOARCH', goArch);

const serviceEnv = {
  ...process.env,
  CODER_PACKAGE_GOOS: 'linux',
  CODER_PACKAGE_GOARCH: goArch,
};
run(process.execPath, [path.join(__dirname, 'build-service.js')], serviceEnv);

const electronArgs = target.explicit ? [...baseArgs, ...extraArgs] : [...baseArgs, ...extraArgs, '--' + target.electronArch];
const electronBuilder = require.resolve('electron-builder/out/cli/cli.js');
run(process.execPath, [electronBuilder, ...electronArgs], process.env);
