'use strict';

// Build the coder service binary that is embedded in the Electron package.
// This script intentionally uses Node rather than a shell fragment so service
// compilation is portable across future desktop checkout hosts. Distribution
// v0 only wires the Linux output into electron-builder; the GOOS/GOARCH mapping
// and Windows executable naming are present so adding that installer matrix
// later does not require rediscovering platform rules. The binary is compiled
// without CGO because the packaged artifact must be a portable service
// executable rather than depend on the builder's local C library layout.
// Normal development validation still covers the CGO-enabled build separately.

const { spawnSync } = require('node:child_process');
const fs = require('node:fs');
const path = require('node:path');

const desktopDir = __dirname;
const repoRoot = path.resolve(desktopDir, '..');
const buildDir = path.join(desktopDir, 'build');

function goTarget() {
  const goos = process.env.CODER_PACKAGE_GOOS || {
    linux: 'linux',
    darwin: 'darwin',
    win32: 'windows',
  }[process.platform];
  const goarch = process.env.CODER_PACKAGE_GOARCH || {
    x64: 'amd64',
    arm64: 'arm64',
  }[process.arch];
  if (!goos) throw new Error('unsupported desktop packaging platform: ' + process.platform);
  if (!goarch) throw new Error('unsupported desktop packaging architecture: ' + process.arch);
  return { goos, goarch };
}

const target = goTarget();
const binaryName = target.goos === 'windows' ? 'coder.exe' : 'coder';
const output = path.join(buildDir, binaryName);
fs.rmSync(buildDir, { recursive: true, force: true });
fs.mkdirSync(buildDir, { recursive: true });

const args = [
  'build',
  '-trimpath',
  '-buildvcs=false',
  // Release binaries should not carry local paths or unwind metadata they do
  // not need. This is packaging hygiene only; it does not change the service's
  // durable behavior or hide operator-facing errors.
  '-ldflags', '-s -w',
  '-o', output,
  './cmd/coder',
];
const env = {
  ...process.env,
  GOOS: target.goos,
  GOARCH: target.goarch,
  CGO_ENABLED: '0',
};
const result = spawnSync('go', args, {
  cwd: repoRoot,
  env,
  encoding: 'utf8',
  stdio: 'inherit',
});
if (result.error) throw result.error;
if (result.status !== 0) process.exit(result.status || 1);

const stat = fs.statSync(output);
if (!stat.isFile() || stat.size === 0) throw new Error('packaged coder service binary was not produced');
if (target.goos !== 'windows') fs.chmodSync(output, 0o755);
process.stdout.write('built packaged coder service: ' + output + ' (' + target.goos + '/' + target.goarch + ', ' + stat.size + ' bytes)\n');
