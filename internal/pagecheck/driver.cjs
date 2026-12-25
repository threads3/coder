'use strict';

// This is a fixed host program. Page code runs only in the Chromium renderer.
// Only the declared in-memory files are routable. There is no file:// URL,
// network listener, browser debugging port, or caller-supplied evaluator.
const fs = require('node:fs');
const crypto = require('node:crypto');
const { chromium } = require(process.argv[1]);
const input = JSON.parse(fs.readFileSync(0, 'utf8'));
const origin = 'https://offline.invalid/';
const address = name => origin + encodeURIComponent(name);
const start = address(input.path);
const files = new Map(Object.entries(input.files).map(([name, bytes]) => [address(name), Buffer.from(bytes, 'base64')]));
const policy = "default-src 'none'; base-uri 'none'; form-action 'none'; connect-src 'none'; " +
  "script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; " +
  "object-src 'none'; worker-src 'none'; frame-src 'none'; frame-ancestors 'none'; " +
  "sandbox allow-scripts allow-downloads";
const headers = {
  'Content-Security-Policy': policy,
  'Referrer-Policy': 'no-referrer',
  'Permissions-Policy': 'camera=(),microphone=(),geolocation=(),display-capture=(),payment=(),usb=()',
  'X-Content-Type-Options': 'nosniff',
};
const result = { ok: false, width: input.width || 1280, observations: [], errors: [], blocked: 0 };
const errors = result.errors;
let failure = 'browser startup';
let remaining = 10000;
function clip(text, n) {
  const count = Math.min(remaining, n);
  const sample = text.slice(0, count);
  remaining -= sample.length;
  return sample.length === text.length ? sample : sample + '…';
}
// Count complete records, not physical lines or the clipped preview. Accept
// rectangular UTF-8 comma-separated files with a first record as header.
// Return no counts on ambiguous blanks, invalid quoting or unsupported encodings.
function csvSize(bytes) {
  let text;
  try {
    text = new TextDecoder('utf-8', {fatal: true}).decode(bytes);
  } catch { return; }
  if (!text || text.includes('\0')) return;
  let records = 0, columns = 0, i = 0;
  while (i < text.length) {
    if (text[i] === '\r' || text[i] === '\n') return;
    let fields = 0;
    for (;;) {
      fields++;
      if (text[i] === '"') {
        i++;
        for (;;) {
          i = text.indexOf('"', i);
          if (i < 0) return;
          i++;
          if (text[i] !== '"') break;
          i++;
        }
      } else {
        while (i < text.length && text[i] !== ',' && text[i] !== '\r' && text[i] !== '\n') {
          if (text[i] === '"') return;
          i++;
        }
      }
      if (text[i] !== ',') break;
      i++;
    }
    if (records === 0) columns = fields;
    if (fields !== columns) return;
    records++;
    if (i === text.length) break;
    if (text[i] === '\r') i++;
    if (text[i] !== '\n') return;
    i++;
  }
  return {data_rows: records - 1, columns};
}
function problem(value) {
  if (errors.length < 4) errors.push(clip(value, 200));
}
function format(url) {
  if (url === start) return 'text/html;charset=utf-8';
  if (/\.css$/i.test(url)) return 'text/css;charset=utf-8';
  return 'text/javascript;charset=utf-8';
}
async function run() {
  const browser = await chromium.launch({
    executablePath: process.argv[2], headless: true, chromiumSandbox: true, timeout: 9000,
    args: ['--disable-background-networking', '--disable-component-update', '--disable-extensions',
      '--disable-sync', '--disable-quic', '--no-pings', '--host-resolver-rules=MAP * ~NOTFOUND',
      '--force-webrtc-ip-handling-policy=disable_non_proxied_udp',
      '--proxy-server=http://disabled.invalid:9', '--proxy-bypass-list=<-loopback>'],
  });
  const timer = setTimeout(() => { void browser.close(); }, 21000);
  try {
    const context = await browser.newContext({
      // The CSP sandbox gives the page an opaque origin. Reading
      // navigator.serviceWorker already throws there. Playwright's optional
      // registration shim would itself trigger that error on every page.
      viewport: {width: result.width, height: 850},
      offline: true, acceptDownloads: true, permissions: [], reducedMotion: 'reduce',
    });
    await context.routeWebSocket('**/*', ws => {
      result.blocked++;
      return ws.close();
    });
    context.on('serviceworker', () => problem('unexpected service worker'));
    await context.addInitScript(() => {
      window.addEventListener('securitypolicyviolation', () => console.error('coder-blocked-resource'));
      for (const key of ['RTCPeerConnection', 'webkitRTCPeerConnection', 'WebTransport', 'Worker', 'SharedWorker']) {
        Object.defineProperty(window, key, {value: undefined, configurable: false});
      }
    });
    let loaded = false;
    await context.route('**/*', async route => {
      const request = route.request();
      const url = request.url();
      const document = request.isNavigationRequest();
      const allowed = document ? !loaded && url === start :
        url !== start && ['script', 'stylesheet'].includes(request.resourceType());
      if (request.method() !== 'GET' || !allowed || !files.has(url)) {
        result.blocked++;
        return route.abort();
      }
      if (document) loaded = true;
      await route.fulfill({ status: 200, headers, contentType: format(url), body: files.get(url) });
    });
    const page = await context.newPage();
    page.setDefaultTimeout(2500);
    const downloads = [];
    let accepting = false;
    page.on('pageerror', e => problem(e.message));
    page.on('console', message => {
      if (message.type() === 'error' && message.text() === 'coder-blocked-resource') result.blocked++;
    });
    page.on('popup', p => { result.blocked++; void p.close(); });
    page.on('dialog', d => { problem('unexpected dialog'); void d.dismiss(); });
    page.on('download', d => {
      if (!accepting || downloads.length >= 5) {
        problem('unexpected download');
        void d.cancel();
        return;
      }
      downloads.push(d);
    });
    failure = 'loading the page and its declared assets';
    await page.goto(start, {waitUntil: 'load', timeout: 5500});
    const width = () => page.evaluate(() => document.documentElement.scrollWidth);
    const body = page.locator('body');
    // The document can fit a phone while useful columns are off screen.
    // Capture a small sample of nested scrollers and clipped regions.
    const regions = () => page.evaluate(() => {
      const found = [];
      const nodes = document.body.getElementsByTagName('*');
      for (let i = 0; i < Math.min(nodes.length, 2000) && found.length < 4; i++) {
        const el = nodes[i];
        if (!el.clientWidth || el.scrollWidth <= el.clientWidth + 1) continue;
        const overflow = getComputedStyle(el).overflowX;
        if (overflow === 'visible' || getComputedStyle(el).visibility === 'hidden') continue;
        const name = el.localName + (el.id ? '#' + el.id : el.classList.length ? '.' + el.classList[0] : '');
        found.push({ element: name.slice(0, 80), width: el.clientWidth, contentWidth: el.scrollWidth, overflow });
      }
      return found;
    });
    result.initial = { scrollWidth: await width(), text: clip(await body.evaluate(el => el.innerText.slice(0, 960)), 950) };
    const initialRegions = await regions();
    if (initialRegions.length) result.initial.horizontalOverflow = initialRegions;
    for (const [i, action] of (input.steps || []).entries()) {
      const target = action.action === 'resize' ? null : page.locator('css=' + action.selector);
      failure = 'step ' + (i + 1) + ' (' + action.action + ')';
      const entry = { step: i + 1, action: action.action };
      const value = action.value || '';
      switch (action.action) {
        case 'resize': {
          // Keep the existing document, including the user's filter and any
          // responsive event listeners. A resize is not a fresh page load.
          await page.setViewportSize({ width: action.width, height: page.viewportSize().height });
          await page.evaluate(() => new Promise(done => requestAnimationFrame(() => requestAnimationFrame(() => done()))));
          const clipped = await regions();
          if (clipped.length) entry.horizontalOverflow = clipped;
          break;
        }
        case 'select': {
          const option = await target.evaluate((el, text) =>
            [...el.options].find(opt => opt.value === text || opt.label === text)?.value, value);
          if (option === undefined) throw new Error('missing option');
          await target.selectOption({ value: option });
          break;
        }
        case 'check': await target.check(); break;
        case 'uncheck': await target.uncheck(); break;
        case 'fill': await target.fill(value); break;
        case 'click': await target.click(); break;
        case 'inspect': {
          const found = await target.evaluateAll(els => ({
            matches: els.length,
            // innerText on a select lists every option. Report the current
            // public label separately, without exposing hidden option values.
            selection: els[0] instanceof HTMLSelectElement ? {
              index: els[0].selectedIndex, count: els[0].selectedOptions.length,
              label: (els[0].selectedOptions[0]?.label || '').slice(0, 180),
            } : undefined,
            // A row can fit the window even if the rightmost cells are
            // outside a scrollable parent. Measure the first matched row.
            firstRow: els[0] instanceof HTMLTableRowElement ? (() => {
              const row = els[0];
              let left = 0, right = document.documentElement.clientWidth;
              for (let p = row.parentElement; p; p = p.parentElement) {
                if (getComputedStyle(p).overflowX === 'visible') continue;
                const start = p.getBoundingClientRect().left + p.clientLeft;
                left = Math.max(left, start);
                right = Math.min(right, start + p.clientWidth);
              }
              const cells = [];
              for (let i = 0; i < Math.min(12, row.cells.length); i++) {
                const cell = row.cells[i];
                const box = cell.getBoundingClientRect();
                cells.push({ column: i + 1, x: Math.round(box.left), width: Math.round(box.width),
                  fitsWidth: box.width > 0 && box.height > 0 && box.left >= left - 1 && box.right <= right + 1 &&
                    cell.scrollWidth <= cell.clientWidth + 1 && getComputedStyle(cell).visibility !== 'hidden' });
              }
              return { totalCells: row.cells.length, cells };
            })() : undefined,
            firstBounds: els.length ? (() => {
              const { x, y, width, height } = els[0].getBoundingClientRect();
              return { x: Math.round(x), y: Math.round(y), width: Math.round(width), height: Math.round(height) };
            })() : undefined,
            visible: els.filter(el => el.getClientRects().length && getComputedStyle(el).visibility !== 'hidden').length,
            text: els.slice(0, 30).map(el => (el.innerText || '').slice(0, 1100)).join('\n').slice(0, 1400),
          }));
          if (found.selection) found.selection.label = clip(found.selection.label, 160);
          Object.assign(entry, found, { text: clip(found.text, 1200) });
          break;
        }
        case 'download': {
          const before = downloads.length;
          accepting = true;
          const [download] = await Promise.all([page.waitForEvent('download'), target.click()]);
          await page.waitForTimeout(240);
          accepting = false;
          const saved = await download.path();
          if (!saved || fs.statSync(saved).size > 2097152) throw new Error('missing or large download');
          const bytes = fs.readFileSync(saved);
          const bom = bytes.length >= 3 && bytes[0] === 239 && bytes[1] === 187 && bytes[2] === 191;
          const name = download.suggestedFilename();
          entry.download = {
            count: downloads.length - before, name: clip(name, 120),
            csv: /\.csv$/i.test(name) ? csvSize(bytes) ?? {unavailable: true} : undefined,
            bytes: bytes.length, sha256: crypto.createHash('sha256').update(bytes).digest('hex'), utf8_bom: bom,
            sample: clip(bytes.subarray(0, 2600).toString('utf8'), 1250),
          };
          if (entry.download.count !== 1) problem('more than one download for one click');
          break;
        }
        default: throw new Error('unknown action');
      }
      entry.viewportWidth = page.viewportSize().width;
      entry.scrollWidth = await width();
      result.observations.push(entry);
    }
    await page.waitForTimeout(100);
    const finalRegions = await regions();
    if (JSON.stringify(finalRegions) !== JSON.stringify(initialRegions)) result.finalHorizontalOverflow = finalRegions;
    if (!loaded || page.url() !== start) problem('the page navigated away');
    result.ok = !errors.length && !result.blocked;
  } finally {
    clearTimeout(timer);
    await browser.close();
  }
}
run().catch(() => problem('Could not complete ' + failure + '. Check the selector, assets and browser installation.'))
  .finally(() => process.stdout.write(JSON.stringify(result)));
