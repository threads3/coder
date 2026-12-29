'use strict';

const { app, BrowserWindow, dialog, session, shell } = require('electron');
const { spawn } = require('node:child_process');
const crypto = require('node:crypto');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const DEFAULT_SERVE_URL = 'http://127.0.0.1:7788';
const STARTUP_TIMEOUT_MS = 15000;
const STARTUP_POLL_MS = 150;

let serviceProcess = null;
let serviceStartError = null;
let bootPromise = null;
let quitting = false;

function coderStateDir() {
  if (process.env.CODER_HOME) return path.resolve(process.env.CODER_HOME);
  if (process.env.XDG_STATE_HOME && path.isAbsolute(process.env.XDG_STATE_HOME)) {
    return path.join(process.env.XDG_STATE_HOME, 'coder');
  }
  return path.join(os.homedir(), '.local', 'state', 'coder');
}

function tokenFilePath() {
  return process.env.CODER_TOKEN_FILE
    ? path.resolve(process.env.CODER_TOKEN_FILE)
    : path.join(coderStateDir(), 'threads3', 'sessions', 'service', 'operator-token');
}

function serviceBinaryPath() {
  if (process.env.CODER_BINARY) return path.resolve(process.env.CODER_BINARY);
  const packaged = path.join(process.resourcesPath || '', process.platform === 'win32' ? 'coder.exe' : 'coder');
  if (fs.existsSync(packaged)) return packaged;
  const besideApp = path.join(path.dirname(app.getAppPath()), process.platform === 'win32' ? 'coder.exe' : 'coder');
  if (fs.existsSync(besideApp)) return besideApp;
  return '';
}

function parseLoopbackURL(raw) {
  let url;
  try {
    url = new URL(raw);
  } catch (_) {
    throw new Error('CODER_SERVE_URL must be a valid loopback HTTP URL');
  }
  const hostname = url.hostname.toLowerCase();
  const loopback = hostname === 'localhost' || hostname === '::1' || hostname === '[::1]' || /^127\./.test(hostname);
  if ((url.protocol !== 'http:' && url.protocol !== 'https:') || !loopback) {
    throw new Error('coder desktop only connects to loopback coder service URLs');
  }
  url.hash = '';
  url.search = '';
  return url;
}

function readOperatorToken(file) {
  const stat = fs.statSync(file);
  if (!stat.isFile()) throw new Error('operator token path is not a regular file');
  const token = fs.readFileSync(file, 'utf8').trim();
  if (!token) throw new Error('operator token file is empty');
  return token;
}

async function serviceReachable(url) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), 900);
  try {
    const response = await fetch(new URL('/coder/console/', url), { signal: controller.signal, redirect: 'manual' });
    return response.status >= 200 && response.status < 500 && response.headers.get('x-coder-service') === 'coder';
  } catch (_) {
    return false;
  } finally {
    clearTimeout(timer);
  }
}

function desktopProof(token, challengeHex) {
  return crypto.createHmac('sha256', token).update(Buffer.from(challengeHex, 'hex')).digest('hex');
}

// serviceReachable is only a cheap service-looking check: the marker is
// intentionally non-secret and can be copied by another local process. Before
// attaching the operator credential, require the listener to answer a random
// HMAC challenge derived from the same operator token file. The proof never
// transmits the token itself, so a spoofed loopback listener cannot turn
// desktop startup into a credential handoff.
async function verifyDesktopService(url, token) {
  const challenge = crypto.randomBytes(32).toString('hex');
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), 1200);
  try {
    const response = await fetch(new URL('/coder/console/desktop-proof', url), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ challenge }),
      signal: controller.signal,
    });
    if (!response.ok) return false;
    const data = await response.json();
    const expected = Buffer.from(desktopProof(token, challenge), 'hex');
    if (typeof data.proof !== 'string' || !/^[0-9a-f]{64}$/.test(data.proof)) return false;
    const actual = Buffer.from(data.proof, 'hex');
    return crypto.timingSafeEqual(actual, expected);
  } catch (_) {
    return false;
  } finally {
    clearTimeout(timer);
  }
}

async function waitForService(url, deadline) {
  while (Date.now() < deadline) {
    if (await serviceReachable(url)) return true;
    // spawn(2) reports a missing or non-executable binary asynchronously. A
    // readiness loop must not hide that exact startup error behind fifteen
    // seconds of polling and then report only a timeout.
    if (serviceStartError) return false;
    await new Promise((resolve) => setTimeout(resolve, STARTUP_POLL_MS));
  }
  return false;
}

function appendServiceLog(chunk) {
  try {
    fs.appendFileSync(path.join(app.getPath('userData'), 'coder-service.log'), chunk);
  } catch (_) {
    // Logging must never keep the desktop shell or the service process alive.
  }
}

function startService(url) {
  const binary = serviceBinaryPath();
  if (!binary) {
    throw new Error('coder service is not running and no coder binary was found; set CODER_BINARY or connect an existing service');
  }
  const listen = url.host;
  const workers = process.env.CODER_DESKTOP_WORKERS || '4';
  const child = spawn(binary, ['serve', '--addr', listen, '--workers', workers], {
    env: process.env,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  child.stdout.on('data', appendServiceLog);
  child.stderr.on('data', appendServiceLog);
  child.on('error', (error) => {
    serviceStartError = error;
    appendServiceLog('coder service failed to start: ' + error.message + '\n');
  });
  child.on('exit', (code, signal) => {
    if (!quitting) {
      appendServiceLog(`coder service exited early (code ${code}, signal ${signal})\n`);
    }
  });
  serviceProcess = child;
}

// The desktop shell owns only the service process it spawned itself. Closing
// or terminating the shell must not leave a hidden embedded control plane
// behind, while an independently started service (serviceProcess == null)
// remains untouched because the desktop app never owned its lifecycle.
function stopEmbeddedService() {
  if (serviceProcess && !serviceProcess.killed) serviceProcess.kill();
}

function installLoopbackAuth(window, url, token) {
  const serviceOrigin = url.origin;
  const contents = window.webContents;
  // The same listener now hosts team documents. Commit the authority of a
  // top-level document only on a full navigation, never on history.pushState.
  let personal = false;
  contents.on('did-start-navigation', ({isSameDocument, isMainFrame}) => {
    if (isMainFrame && !isSameDocument) personal = false;
  });
  contents.on('did-navigate', (_event, address) => {
    personal = address.split(/[?#]/)[0] === serviceOrigin + '/coder/console/';
  });
  session.defaultSession.webRequest.onBeforeSendHeaders((details, callback) => {
    let target;
    try {
      target = new URL(details.url);
    } catch (_) {
      callback({ requestHeaders: details.requestHeaders });
      return;
    }
    const apiPath = target.pathname.startsWith('/coder/v1/') || target.pathname.startsWith('/v1/');
    if (personal && target.origin === serviceOrigin && apiPath && !contents.isDestroyed() &&
        details.webContentsId === contents.id && details.frame === contents.mainFrame) {
      details.requestHeaders.Authorization = 'Bearer ' + token;
    }
    callback({ requestHeaders: details.requestHeaders });
  });
}

function installNavigationGuard(window, url) {
  const allowedOrigin = url.origin;
  window.webContents.setWindowOpenHandler((details) => {
    // Chat links intentionally use target=_blank so model output can never
    // replace the trusted console surface. Denying the Electron window is the
    // correct containment decision, but by itself it makes safe transcript
    // links dead. Open only the same protocol family the Markdown renderer
    // allows in the user's system browser/mail client; every other scheme is
    // dropped rather than handed to the OS.
    try {
      const target = new URL(details.url);
      if (target.protocol === 'https:' || target.protocol === 'http:' || target.protocol === 'mailto:') {
        shell.openExternal(target.href).catch((error) => {
          if (!window.isDestroyed()) {
            window.webContents.send('coder-desktop:link-error', {
              url: target.href,
              error: error && error.message ? error.message : String(error || 'unknown error'),
            });
          }
        });
      }
    } catch (_) {}
    return { action: 'deny' };
  });
  window.webContents.on('will-navigate', (event, target) => {
    try {
      if (new URL(target).origin !== allowedOrigin) event.preventDefault();
    } catch (_) {
      event.preventDefault();
    }
  });
}

async function boot() {
  const serveURL = parseLoopbackURL(process.env.CODER_SERVE_URL || DEFAULT_SERVE_URL);
  if (!(await serviceReachable(serveURL))) {
    serviceStartError = null;
    startService(serveURL);
    if (!(await waitForService(serveURL, Date.now() + STARTUP_TIMEOUT_MS))) {
      const detail = serviceStartError ? ': ' + serviceStartError.message : '';
      throw new Error('coder service did not become ready on ' + serveURL.origin + detail);
    }
  }

  const token = readOperatorToken(tokenFilePath());
  if (!(await verifyDesktopService(serveURL, token))) {
    throw new Error('loopback service could not prove possession of the coder operator token; refusing desktop credential injection');
  }

  const window = new BrowserWindow({
    width: 1440,
    height: 960,
    minWidth: 1080,
    minHeight: 700,
    title: 'coder',
    icon: path.join(__dirname, 'icon.png'),
    backgroundColor: '#070b14',
    autoHideMenuBar: true,
    webPreferences: {
      preload: path.join(__dirname, 'preload.js'),
      contextIsolation: true,
      nodeIntegration: false,
      sandbox: true,
      webSecurity: true,
      allowRunningInsecureContent: false,
    },
  });
  installLoopbackAuth(window, serveURL, token);
  installNavigationGuard(window, serveURL);
  if (process.platform === 'linux' || process.platform === 'darwin') {
    require('./cloud').installCloud({ BrowserWindow, dialog, ipcMain: require('electron').ipcMain }, window, serveURL.origin);
  }
  await window.loadURL(new URL('/coder/console/', serveURL).toString());
}

function showStartupError(error) {
  dialog.showErrorBox('coder desktop failed to start', error && error.message ? error.message : String(error));
}

function ensureDesktopWindow() {
  const existing = BrowserWindow.getAllWindows()[0];
  if (existing) {
    if (existing.isMinimized()) existing.restore();
    existing.focus();
    return Promise.resolve();
  }
  // macOS keeps the application alive after its last window closes, so Dock
  // activation and relaunch must be able to construct another window. Serialize
  // that path with startup: concurrent activate/second-instance events share
  // one boot instead of installing duplicate request hooks or racing service
  // startup.
  if (!bootPromise) {
    bootPromise = boot().finally(() => {
      bootPromise = null;
    });
  }
  return bootPromise;
}

const gotLock = app.requestSingleInstanceLock();
if (!gotLock) {
  app.quit();
} else {
  app.whenReady().then(() => ensureDesktopWindow().catch((error) => {
    showStartupError(error);
    app.quit();
  }));

  app.on('second-instance', () => {
    ensureDesktopWindow().catch(showStartupError);
  });

  app.on('activate', () => {
    if (BrowserWindow.getAllWindows().length === 0) {
      ensureDesktopWindow().catch(showStartupError);
    }
  });

  app.on('before-quit', () => {
    quitting = true;
    stopEmbeddedService();
  });

  // Desktop integration tests and OS session managers commonly stop Electron
  // with a signal rather than a graceful window close. Handle those signals as
  // an application quit so the embedded service follows the same lifecycle as
  // it does when the user chooses Quit; the exit hook is a final synchronous
  // fallback when the runtime is already tearing down.
  for (const signal of ['SIGINT', 'SIGTERM']) {
    process.on(signal, () => {
      quitting = true;
      stopEmbeddedService();
      app.quit();
    });
  }
  process.on('exit', stopEmbeddedService);

  app.on('window-all-closed', () => {
    if (process.platform !== 'darwin') app.quit();
  });
}
