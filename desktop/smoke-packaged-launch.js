'use strict';

// Launch the packaged Linux desktop artifact and verify that it starts the
// embedded coder service end to end. smoke-dist.js checks files in isolation;
// this script catches integration regressions in process.resourcesPath,
// Electron startup, token-file creation, loopback readiness, and cleanup of the
// shell-owned service process. It uses an isolated CODER_HOME/XDG config home
// so the smoke never reads or modifies the operator's real coder state.

const { spawn } = require('node:child_process');
const crypto = require('node:crypto');
const fs = require('node:fs');
const net = require('node:net');
const os = require('node:os');
const path = require('node:path');

const distDir = process.env.CODER_DESKTOP_DIST_DIR
  ? path.resolve(process.env.CODER_DESKTOP_DIST_DIR)
  : path.join(__dirname, 'dist', 'linux-unpacked');

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function fail(message, output) {
  const suffix = output ? '\n--- packaged desktop output ---\n' + output : '';
  throw new Error(message + suffix);
}

function appendLimited(parts, chunk) {
  parts.push(String(chunk));
  const joined = parts.join('');
  if (joined.length > 20000) parts.splice(0, parts.length, joined.slice(-20000));
}

function outputText(parts) {
  return parts.join('').trim();
}

async function reserveLoopbackPort() {
  const server = net.createServer();
  await new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', resolve);
  });
  const address = server.address();
  await new Promise((resolve) => server.close(resolve));
  if (!address || typeof address !== 'object' || !address.port) throw new Error('could not reserve a loopback port');
  return address.port;
}

async function canConnect(url) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), 700);
  try {
    const response = await fetch(url, { signal: controller.signal, redirect: 'manual' });
    return response.status > 0;
  } catch (_) {
    return false;
  } finally {
    clearTimeout(timer);
  }
}

async function postDesktopProof(baseURL, token) {
  const challenge = crypto.randomBytes(32).toString('hex');
  const response = await fetch(new URL('/coder/console/desktop-proof', baseURL), {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ challenge }),
  });
  if (!response.ok) throw new Error('desktop proof endpoint returned HTTP ' + response.status);
  const data = await response.json();
  const expected = crypto.createHmac('sha256', token).update(Buffer.from(challenge, 'hex')).digest('hex');
  if (data.proof !== expected) throw new Error('embedded service desktop proof did not match the isolated operator token');
}

function stopProcessGroup(child, signal) {
  try {
    process.kill(-child.pid, signal);
  } catch (error) {
    if (!error || error.code !== 'ESRCH') throw error;
  }
}

function processGroupAlive(child) {
  try {
    process.kill(-child.pid, 0);
    return true;
  } catch (error) {
    if (error && error.code === 'ESRCH') return false;
    throw error;
  }
}

function processExited(child) {
  return child.exitCode !== null || child.signalCode !== null;
}

async function stopDirectProcess(child) {
  if (processExited(child)) return;
  try { child.kill('SIGTERM'); } catch (_) {}
  const deadline = Date.now() + 2500;
  while (!processExited(child) && Date.now() < deadline) await sleep(50);
  if (!processExited(child)) {
    try { child.kill('SIGKILL'); } catch (_) {}
  }
}

// Start Xvfb directly instead of hiding the process tree behind xvfb-run.
// That distinction matters for the lifecycle assertion: the smoke sends
// SIGTERM only to the desktop executable, exactly like an OS session manager,
// so a passing test cannot accidentally depend on the Go service receiving the
// same broadcast signal from a process-group cleanup.
async function startXvfb(tempRoot) {
  const failures = [];
  for (let attempt = 0; attempt < 20; attempt += 1) {
    const display = 100 + Math.floor(Math.random() * 900);
    const logPath = path.join(tempRoot, 'xvfb-' + display + '.log');
    const logFD = fs.openSync(logPath, 'w');
    const xvfb = spawn('Xvfb', [':' + display, '-screen', '0', '1024x768x24', '-nolisten', 'tcp'], {
      stdio: ['ignore', logFD, logFD],
    });
    fs.closeSync(logFD);
    let xvfbSpawnError = null;
    xvfb.on('error', (error) => {
      xvfbSpawnError = error;
    });

    const deadline = Date.now() + 2500;
    while (!xvfbSpawnError && !processExited(xvfb) && Date.now() < deadline) {
      if (fs.existsSync('/tmp/.X11-unix/X' + display)) {
        // Socket creation and acceptance of the first client are not quite the
        // same instant. Keep this tiny settle delay deterministic rather than
        // depending on another X11 utility being installed on the host.
        await sleep(150);
        if (!processExited(xvfb)) return { process: xvfb, display };
      }
      await sleep(50);
    }
    if (!xvfbSpawnError) await stopDirectProcess(xvfb);
    const detail = xvfbSpawnError ? xvfbSpawnError.message : fs.readFileSync(logPath, 'utf8').trim();
    failures.push(':' + display + ' ' + detail);
  }
  throw new Error('could not start an isolated Xvfb display: ' + failures.join(' | '));
}

async function main() {
  if (process.platform !== 'linux') throw new Error('packaged launch smoke currently targets the Linux artifact');
  const shellPath = process.env.CODER_DESKTOP_EXECUTABLE
    ? path.resolve(process.env.CODER_DESKTOP_EXECUTABLE)
    : path.join(distDir, 'coder-desktop');
  const shellStat = fs.statSync(shellPath, { throwIfNoEntry: false });
  if (!shellStat || !shellStat.isFile()) throw new Error('packaged desktop shell is missing: ' + shellPath);

  const tempRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'coder-packaged-launch-'));
  const stateHome = path.join(tempRoot, 'state');
  const configHome = path.join(tempRoot, 'config');
  fs.mkdirSync(stateHome, { recursive: true });
  fs.mkdirSync(configHome, { recursive: true });

  const outputParts = [];
  let xvfb = null;
  let child = null;
  let exitStatus = null;
  let exited = false;

  try {
    xvfb = await startXvfb(tempRoot);
    const port = await reserveLoopbackPort();
    const serveURL = 'http://127.0.0.1:' + port;
    const env = {
      ...process.env,
      DISPLAY: ':' + xvfb.display,
      CODER_HOME: path.join(stateHome, 'coder'),
      XDG_CONFIG_HOME: configHome,
      XDG_STATE_HOME: path.join(stateHome, 'xdg'),
      CODER_SERVE_URL: serveURL,
    };
    delete env.CODER_BINARY;
    delete env.CODER_TOKEN_FILE;

    // Keep the executable in its own process group so final cleanup can reach
    // renderer/helper descendants without matching unrelated coder processes.
    // The lifecycle assertion below nevertheless signals only this direct
    // desktop process; it does not broadcast SIGTERM to the embedded service.
    child = spawn(shellPath, [], {
      env,
      detached: true,
      stdio: ['ignore', 'pipe', 'pipe'],
    });
    child.stdout.on('data', (chunk) => appendLimited(outputParts, chunk));
    child.stderr.on('data', (chunk) => appendLimited(outputParts, chunk));
    child.on('error', (error) => {
      exited = true;
      exitStatus = { error: error.message };
    });
    child.on('exit', (code, signal) => {
      exited = true;
      exitStatus = { code, signal };
    });

    const consoleURL = serveURL + '/coder/console/';
    const deadline = Date.now() + 20000;
    let ready = false;
    while (Date.now() < deadline && !ready) {
      if (exited) fail('packaged desktop exited before the embedded service became ready: ' + JSON.stringify(exitStatus), outputText(outputParts));
      const controller = new AbortController();
      const timer = setTimeout(() => controller.abort(), 700);
      try {
        const response = await fetch(consoleURL, { signal: controller.signal, redirect: 'manual' });
        ready = response.status >= 200 && response.status < 500 && response.headers.get('x-coder-service') === 'coder';
      } catch (_) {
        ready = false;
      } finally {
        clearTimeout(timer);
      }
      if (!ready) await sleep(150);
    }
    if (!ready) fail('packaged embedded service did not become ready', outputText(outputParts));

    const tokenFile = path.join(env.CODER_HOME, 'threads3', 'sessions', 'service', 'operator-token');
    const token = fs.readFileSync(tokenFile, 'utf8').trim();
    if (!token) throw new Error('embedded service created an empty isolated operator token');
    await postDesktopProof(serveURL, token);

    // Startup readiness is not enough if the shell immediately rejects its own
    // proof or fails before loading the console. Give the main process one
    // normal startup interval after the proof endpoint is live and require it
    // to remain alive.
    await sleep(1200);
    if (exited) fail('packaged desktop exited after embedded service startup: ' + JSON.stringify(exitStatus), outputText(outputParts));

    // AppImage is a container runtime around the real Electron executable:
    // its outer launcher is not the process that owns the embedded service,
    // so artifact-level cleanup must signal the launcher process group. The
    // unpacked and dpkg-payload executables use the default direct signal and
    // therefore still prove that Electron itself propagates shutdown to the
    // shell-owned service.
    if (process.env.CODER_DESKTOP_SIGNAL_GROUP === '1') {
      stopProcessGroup(child, 'SIGTERM');
    } else {
      try {
        process.kill(child.pid, 'SIGTERM');
      } catch (error) {
        if (!error || error.code !== 'ESRCH') throw error;
      }
    }
    const shutdownDeadline = Date.now() + 8000;
    while (!exited && Date.now() < shutdownDeadline) await sleep(100);
    if (!exited) fail('packaged desktop ignored SIGTERM during launch smoke', outputText(outputParts));

    const closedDeadline = Date.now() + 5000;
    while (Date.now() < closedDeadline && (await canConnect(consoleURL))) {
      await sleep(100);
    }
    if (await canConnect(consoleURL)) {
      fail('embedded service remained reachable after packaged desktop shutdown', outputText(outputParts));
    }

    process.stdout.write('packaged desktop launch smoke passed on ' + serveURL + '\n');
  } finally {
    if (child && processGroupAlive(child)) {
      try { stopProcessGroup(child, 'SIGKILL'); } catch (_) {}
    }
    if (xvfb) await stopDirectProcess(xvfb.process);
    fs.rmSync(tempRoot, { recursive: true, force: true });
  }
}

main().catch((error) => {
  console.error(error && error.stack ? error.stack : error);
  process.exitCode = 1;
});
