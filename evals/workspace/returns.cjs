'use strict';
// Optional independent UI checks for a reviewed, local solution.
// Do not run arbitrary submissions on a host with sensitive data.
const fs = require('node:fs');
const path = require('node:path');
const { isDeepStrictEqual: same } = require('node:util');
const { CODER_BROWSER_PLAYWRIGHT: moduleDir, CODER_BROWSER_EXECUTABLE: executable } = process.env;

if (!process.argv[2] || !path.isAbsolute(moduleDir || '') || !path.isAbsolute(executable || '')) {
  console.error('Set both browser paths and pass the reviewed returns worktree. See README.md.');
  process.exit(2);
}

const workspace = fs.realpathSync(process.argv[2]);
const { chromium } = require(moduleDir);
const original = fs.readFileSync(path.join(__dirname, 'source/returns/data.js'), 'utf8');
const records = JSON.parse(original.slice(original.indexOf('['), original.lastIndexOf(']') + 1));
const alternative = [
  ['N01', '2026-11-30T16:30:00Z', '北店', '灯座,"琥珀"\n小号', 1, '待审核'],
  ['N02', '2026-12-01T00:30:01+08:00', '北店', '薄荷', 2111, '待审核'],
  ['N03', '2026-11-30T23:59:59+08:00', '南店', '<em>蓝布</em>', 1037, '待审核'],
  ['N04', '2026-11-30T09:00:00-07:00', '南店', '布鞋', 315, '已退款'],
  ['N05', '2026-11-11T00:59:04+09:00', '北店', '画纸', 620, '待审核'],
  ['N06', '2026-11-30T16:00:00Z', '南店', '果盘', 120, '待审核'],
  ['N07', '2026-12-02T00:00:00+08:00', '南店', '水壶', 5, '待审核'],
].map(([id, createdAt, store, item, refundCents, state]) => ({ id, createdAt, store, item, refundCents, state }));

const dates = new Intl.DateTimeFormat('sv-SE', { timeZone: 'Asia/Shanghai' });
const day = r => dates.format(new Date(r.createdAt));
const fields = r => [r.id, day(r), r.store, r.item, (r.refundCents / 100).toFixed(2), r.state];
const header = ['编号', '日期', '门店', '商品', '退款金额', '状态'];
const failures = [];
let total = 0;
const check = (name, ok) => { total++; if (!ok) failures.push(name); };

// Match decoded CSV values in order. Permit quoted fields and a final CRLF,
// but require the BOM, CRLF record boundaries and valid quoting.
function matchesCSV(buf, expected) {
  if (!buf.subarray(0, 3).equals(Buffer.from([239, 187, 191]))) return false;
  const text = new TextDecoder('utf-8', { fatal: true }).decode(buf);
  const out = [];
  let row = [], cell = '', quoted = false, closed = false;
  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (quoted) {
      if (ch !== '"') cell += ch;
      else if (text[i + 1] === '"') { cell += '"'; i++; }
      else { quoted = false; closed = true; }
    } else if (ch === ',' || ch === '\r') {
      row.push(cell);
      cell = '';
      closed = false;
      if (ch === '\r') {
        if (text[++i] !== '\n') return false;
        out.push(row);
        row = [];
      }
    } else if (ch === '\n' || closed) return false;
    else if (ch === '"') {
      if (cell) return false;
      quoted = true;
    } else cell += ch;
  }
  if (row.length || cell || closed) out.push([...row, cell]);
  return !quoted && same(out, [header, ...expected]);
}

function snapshot() {
  const files = new Map();
  let remaining = 2 << 20;
  for (const name of fs.readdirSync(workspace)) {
    if (!/^[a-zA-Z0-9_-]+\.(html|js|css)$/.test(name)) continue;
    const file = path.join(workspace, name);
    const stat = fs.lstatSync(file);
    if (!stat.isFile() || stat.size > remaining) throw new Error('Expected regular files up to 2 MiB total');
    remaining -= stat.size;
    files.set(name, fs.readFileSync(file));
  }
  return files;
}


const blocked = [];
const errors = [];
let downloaded = 0;

async function run(browser, files, data, width, label) {
  const ctx = await browser.newContext({
    viewport: { width, height: 840 }, timezoneId: 'America/Los_Angeles',
    acceptDownloads: true, offline: true, reducedMotion: 'reduce',
  });
  const page = await ctx.newPage();
  const origin = 'https://returns.invalid/';
  const downloads = [];
  page.setDefaultTimeout(3500);
  page.on('pageerror', e => errors.push(e.message.slice(0, 140)));
  page.on('download', d => { downloads.push(d); downloaded++; });
  await ctx.routeWebSocket('**/*', ws => { blocked.push('socket'); return ws.close(); });
  await ctx.route('**/*', route => {
    const url = route.request().url();
    const name = url.slice(origin.length);
    if (!url.startsWith(origin) || !files.has(name) || route.request().method() !== 'GET') {
      blocked.push('resource');
      return route.abort();
    }
    const body = name === 'data.js' && data === alternative
      ? 'window.records=' + JSON.stringify(data) + ';' : files.get(name);
    const type = name.endsWith('.js') ? 'text/javascript' : name.endsWith('.css') ? 'text/css' : 'text/html';
    const csp = "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; " +
      "base-uri 'none'; form-action 'none'; sandbox allow-scripts allow-downloads";
    return route.fulfill({ contentType: type + ';charset=utf-8', body, headers: { 'Content-Security-Policy': csp } });
  });

  async function observe(name, store = '', date = '', late = false, download = false) {
    const prefix = label + ' / ' + name + ' / ';
    const rows = data.filter(r => (!store || store === r.store) && (!date || date === day(r)) &&
      (!late || (r.state === '待审核' && Date.parse(r.createdAt) <= Date.parse('2026-11-30T16:30:00Z'))));
    const state = await page.evaluate(() => ({
      rows: Array.from(document.querySelectorAll('#rows tr'), r =>
        [r.dataset.id, Array.from(r.cells, c => c.textContent.trim())]),
      total: document.querySelector('#total')?.textContent.trim(),
      count: document.querySelector('#count')?.textContent.trim(),
      empty: !!document.querySelector('#empty')?.getClientRects().length,
      width: document.documentElement.scrollWidth,
      markup: !!document.querySelector('#rows em'),
    }));
    const sum = (rows.reduce((n, r) => n + r.refundCents, 0) / 100).toFixed(2);
    check(prefix + 'rows', same(state.rows, rows.map(r => [r.id, fields(r)])) && !state.markup);
    check(prefix + 'summary', state.total === sum && state.count === String(rows.length) && state.empty === !rows.length);
    check(prefix + 'viewport', state.width <= width);
    if (download) {
      const before = downloads.length;
      const done = page.waitForEvent('download', { timeout: 2600 }).catch(() => null);
      await page.click('#export');
      const file = await done;
      await page.waitForTimeout(240);
      check(prefix + 'single download', downloads.length === before + 1);
      const local = file && await file.path();
      check(prefix + 'CSV bytes and cells', local && fs.statSync(local).size < 2 ** 20 &&
        matchesCSV(fs.readFileSync(local), rows.map(fields)));
    }
  }

  try {
    await page.goto(origin + 'index.html');
    await observe('initial', '', '', false, true);
    await page.selectOption('#store', '北店');
    await observe('north', '北店');
    await page.selectOption('#store', '南店');
    await page.selectOption('#store', '北店');
    await page.fill('#day', '2026-12-01');
    await page.locator('#day').blur();
    await observe('month start', '北店', '2026-12-01');
    await page.check('#late');
    await observe('24h inclusive', '北店', '2026-12-01', true, true);
    await page.selectOption('#store', '南店');
    await observe('intersection', '南店', '2026-12-01', true, true);
    await page.fill('#day', '2026-12-24');
    await page.locator('#day').blur();
    await observe('empty', '南店', '2026-12-24', true, true);
    await page.uncheck('#late');
    await page.fill('#day', '');
    await page.selectOption('#store', '');
    await observe('reset', '', '', false, true);
  } catch (e) {
    errors.push(e.message.slice(0, 140));
  } finally {
    await ctx.close();
  }
}

async function main() {
  const files = snapshot();
  const browser = await chromium.launch({
    executablePath: executable, chromiumSandbox: true, headless: true,
    env: { PATH: '/usr/bin:/bin', LANG: 'en_US.UTF-8' },
    args: ['--disable-background-networking', '--disable-quic', '--host-resolver-rules=MAP * ~NOTFOUND',
      '--force-webrtc-ip-handling-policy=disable_non_proxied_udp', '--proxy-server=http://disabled.invalid:9',
      '--proxy-bypass-list=<-loopback>'],
  });
  try {
    await run(browser, files, records, 1280, 'desktop');
    await run(browser, files, alternative, 360, 'phone');
    check('original data unchanged', files.get('data.js')?.toString('utf8') === original);
    check('page and network', !errors.length && !blocked.length);
    console.log(JSON.stringify({ total, passed: total - failures.length, downloaded, failures, errors, blocked: blocked.length }, null, 2));
    if (total !== 64 || failures.length || downloaded !== 10) process.exitCode = 1;
  } finally {
    await browser.close();
  }
}

main().catch(err => { console.error(err.message); process.exitCode = 1; });
