'use strict';

// Validate the unpacked Linux desktop artifact without launching a graphical
// shell. This is deliberately a packaging smoke test rather than a UI test:
// console_e2e.js already exercises the shared browser/Electron product, while
// this script catches the distinct release failure mode where the shell was
// packaged but the embedded coder service was missing, empty, or not executable.

const { spawnSync } = require('node:child_process');
const fs = require('node:fs');
const path = require('node:path');

const distDir = process.env.CODER_DESKTOP_DIST_DIR
  ? path.resolve(process.env.CODER_DESKTOP_DIST_DIR)
  : path.join(__dirname, 'dist', 'linux-unpacked');

function requireExecutable(relativePath, minimumSize) {
  const filePath = path.join(distDir, relativePath);
  const stat = fs.statSync(filePath, { throwIfNoEntry: false });
  if (!stat || !stat.isFile()) throw new Error('packaged file is missing: ' + relativePath);
  if (stat.size < minimumSize) throw new Error('packaged file is unexpectedly small: ' + relativePath);
  if (process.platform !== 'win32' && (stat.mode & 0o111) === 0) {
    throw new Error('packaged file is not executable: ' + relativePath);
  }
  return filePath;
}

requireExecutable('coder-desktop', 10 * 1024 * 1024);
const servicePath = requireExecutable(path.join('resources', process.platform === 'win32' ? 'coder.exe' : 'coder'), 1024 * 1024);
const asarPath = path.join(distDir, 'resources', 'app.asar');
const asarStat = fs.statSync(asarPath, { throwIfNoEntry: false });
if (!asarStat || !asarStat.isFile() || asarStat.size < 1024) throw new Error('packaged app.asar is missing or empty');
const licensePath = path.join(distDir, 'LICENSE');
const licenseStat = fs.statSync(licensePath, { throwIfNoEntry: false });
if (!licenseStat || !licenseStat.isFile() || licenseStat.size < 1024) throw new Error('packaged project LICENSE is missing or empty');

// Running `serve --help` proves that the embedded binary is not only present
// but is an executable service build for this platform. The process exits
// before binding a socket or touching operator state.
const help = spawnSync(servicePath, ['serve', '--help'], {
  encoding: 'utf8',
  timeout: 15000,
});
if (help.error) throw help.error;
if (help.status !== 0) throw new Error('embedded coder serve --help exited with ' + help.status + ': ' + help.stderr);
const helpOutput = help.stdout + help.stderr;
if (!helpOutput.includes('-addr') || !helpOutput.includes('-workers')) {
  throw new Error('embedded coder serve --help did not expose the expected service flags');
}

process.stdout.write('packaged desktop smoke passed: ' + distDir + '\n');
