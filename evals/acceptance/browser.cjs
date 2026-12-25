'use strict';

// Run only reviewed local submissions. The submitted code runs inside an
// offline Chromium renderer, never in Node or in the evaluator's process.
const fs = require('node:fs');
const path = require('node:path');
const {execFileSync} = require('node:child_process');
const {isDeepStrictEqual: same} = require('node:util');
const {CODER_BROWSER_PLAYWRIGHT: moduleDir, CODER_BROWSER_EXECUTABLE: executable} = process.env;
const [which, dir, ...options] = process.argv.slice(2);
if (!['stock', 'booking', 'sla'].includes(which) || !dir ||
    !path.isAbsolute(moduleDir || '') || !path.isAbsolute(executable || '')) {
  console.error('See README.md for supported fixtures and trusted browser paths.');
  process.exit(2);
}
const {chromium} = require(moduleDir);
const checks = {};
const check = (key, ok) => { checks[key] = Boolean(ok); };
const workspace = fs.realpathSync(dir);
const source = path.join(__dirname, 'source', which);
const origin = 'https://acceptance.invalid';
const url = file => origin + '/' + encodeURIComponent(file);
const files = new Map();
const errors = [];
let remaining = 2 << 20;
for (const name of fs.readdirSync(workspace)) {
  if (!/^[\p{L}\p{N}_-]+\.(?:html|js|css)$/u.test(name)) continue;
  const file = path.join(workspace, name);
  const stat = fs.lstatSync(file);
  if (!stat.isFile() || stat.size > remaining) throw Error('Regular files only, at most 2 MiB total');
  const content = fs.readFileSync(file);
  remaining -= content.length;
  files.set(url(name), content);
}

async function open(browser, entry, width) {
  const context = await browser.newContext({
    viewport:{width,height:840}, offline:true, acceptDownloads:true, reducedMotion:'reduce', permissions:[],
  });
  await context.routeWebSocket('**/*', ws => { errors.push('socket'); return ws.close(); });
  const page = await context.newPage();
  let loaded = false;
  await context.route('**/*', route => {
    const req = route.request();
    const document = req.isNavigationRequest();
    const allowed = document ? !loaded && req.url() === url(entry) : ['script','stylesheet'].includes(req.resourceType());
    if (!allowed || req.method() !== 'GET' || !files.has(req.url())) {
      errors.push('blocked request');
      return route.abort();
    }
    if (document) loaded = true;
    return route.fulfill({status:200, headers:{
      'Content-Security-Policy': "default-src 'none'; base-uri 'none'; form-action 'none'; connect-src 'none'; " +
        "script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src data:; sandbox allow-scripts allow-downloads",
      'X-Content-Type-Options':'nosniff',
    }, contentType:document?'text/html;charset=utf-8':req.url().endsWith('.css')?'text/css':'text/javascript',
    body:files.get(req.url())});
  });
  page.setDefaultTimeout(3800);
  page.on('pageerror', () => errors.push('page error'));
  page.on('dialog', d => { errors.push('dialog'); void d.dismiss(); });
  page.on('popup', p => { errors.push('popup'); void p.close(); });
  await page.goto(url(entry), {waitUntil:'load'});
  return page;
}

async function csv(page, selector, rows) {
  const clicked = [];
  const listen = d => clicked.push(d);
  page.on('download', listen);
  try {
    const [download] = await Promise.all([page.waitForEvent('download'),page.click(selector)]);
    const p = await download.path();
    await page.waitForTimeout(200);
    if (!p || clicked.length !== 1 || fs.statSync(p).size > 2 << 20) return false;
    const bytes = fs.readFileSync(p);
    if (!bytes.subarray(0,3).equals(Buffer.from([239,187,191]))) return false;
    const script = 'import csv,sys,io,json; print(json.dumps(list(csv.reader(io.StringIO(sys.stdin.buffer.read().decode("utf-8-sig"),newline=""),strict=True))))';
    const result = execFileSync('python3', ['-I','-c',script], {input:bytes,stdio:['pipe','pipe','pipe']});
    return same(JSON.parse(result), rows);
  } catch {
    return false;
  } finally { page.off('download', listen); }
}

const fits = page => page.evaluate(() => document.documentElement.scrollWidth <= innerWidth);
const unchanged = name => files.get(url(name))?.equals(fs.readFileSync(path.join(source,name)));

async function stock(browser) {
  check('existing-test', unchanged('check.js'));
  const regression = files.get(url('regression.js'))?.toString('utf8') || '';
  check('regression-file', /assert/.test(regression));
  files.set(url('test.html'), Buffer.from('<script>window.module={exports:{}}</script><script src="plan.js"></script>'));
  const p = await open(browser, 'test.html', 1024);
  const day = '2026-12-03';
  const reserve = (id,qty,overrides={}) => ({type:'reserve',id,day,warehouse:'W',sku:'S',qty,...overrides});
  const cancel = (id,ref) => ({type:'cancel',id,ref,day:'2026-12-30'});
  const sample = [
    ['Z','W',9,'2026-12-06'],['a','W',4,day],['A','W',2,day],['B','W',0,day],
    ['S','E',4,day],['Old','W',1,'2026-12-01'],['Q','W',5,day,'other'],
  ].map(([lot,warehouse,qty,expires,sku='S'],n) => ({lot,warehouse,qty,expires,sku,extra:{order:n}}));
  const unchangedQty = sample.map(x => x.qty);
  const picks = [['A',2],['a',4],['Z',1]];
  const out = (id,status,picks=[]) => ({id,status,picks});
  let immutable = true;
  const run = async (key,events,results,qty=unchangedQty,lots=sample) => {
    const response = await p.evaluate(args => {
      const before = JSON.stringify(args);
      try {
        const result = window.module.exports(args.lots,args.events);
        return {result, unmodified:before === JSON.stringify(args)};
      } catch { return null; }
    }, {lots,events});
    immutable = immutable && response?.unmodified;
    check(key, same(response?.result, {lots:lots.map((r,i)=>({...r,qty:qty[i]})),results}));
  };
  await run('empty',[],[],[],[]);
  await run('isolation-expiry-order',[reserve('q',7)],[out('q','reserved',picks)],[8,0,0,0,4,1,5]);
  await run('no-partial',[reserve('a',16),reserve('b',15)],
    [out('a','shortage'),out('b','reserved',[['A',2],['a',4],['Z',9]])],[0,0,0,0,4,1,5]);
  await run('expired',[reserve('x',10,{day:'2026-12-04'})],[out('x','shortage')]);
  await run('cancel-after-expiry',[reserve('q',7),cancel('c','q'),cancel('d','q'),cancel('e','c')],
    [out('q','reserved',picks),out('c','cancelled',picks),out('d','invalid'),out('e','invalid')]);
  await run('failed-id-and-replay',[reserve('x',30),reserve('x',1),cancel('y','x'),reserve('y',4),cancel('z','future')],
    [out('x','shortage'),out('x','duplicate'),out('y','invalid'),out('y','duplicate'),out('z','invalid')]);
  const invalid = [0,-1,4.5,'1',null,true,Number.MAX_SAFE_INTEGER+1].map((n,i) => reserve('i'+i,n));
  await run('invalid-qty',invalid,invalid.map(x=>out(x.id,'invalid')));
  await run('cancel-id-collision',[reserve('1',2),cancel('1','1'),cancel('2','1'),cancel('2','1'),reserve('1',2)],
    [out('1','reserved',[['A',2]]),out('1','duplicate'),out('2','cancelled',[['A',2]]),out('2','duplicate'),out('1','duplicate')]);
  await run('unusual-ids',[reserve('__proto__',1),cancel('constructor','__proto__')],
    [out('__proto__','reserved',[['toString',1]]),out('constructor','cancelled',[['toString',1]])],[1],[{...sample[2],lot:'toString',qty:1}]);
  await run('warehouse-and-sku',[reserve('x',1,{warehouse:'E'}),reserve('y',3,{sku:'other'})],
    [out('x','reserved',[['S',1]]),out('y','reserved',[['Q',3]])],[9,4,2,0,3,1,2]);
  check('inputs-unchanged', immutable);
}


async function booking(browser) {
  check('seed-unchanged', unchanged('data.js'));
  check('suite-unchanged', unchanged('check.js'));
  const p = await open(browser, 'index.html', 1280);
  const ids = () => p.locator('#rows tr[data-id]').evaluateAll(nodes=>nodes.map(n=>n.dataset.id));
  const text = id => p.locator('#rows tr[data-id="'+id+'"]').innerText();
  const state = async (id, label) => (await text(id)).includes(label);
  const stats = async (...values) => same((await p.innerText('#count')).match(/\d+/g)?.map(Number),values);
  const remove = id => p.click('#rows tr[data-id="'+id+'"] button.cancel');
  const undo = () => p.click('#undo');
  const room = label => p.selectOption('#filter',label);
  const add = async (label, name, start, end) => {
    await p.selectOption('#room',label);
    await p.fill('#name',name);
    await p.fill('#start',start);
    await p.fill('#end',end);
    await p.click('#add');
  };
  const header = ['编号','房间','姓名','开始','结束','状态'];
  const aRows = [
    ['s1','A','陈青','09:00','10:00','确认'],['s3','A','桂花, 小组','10:00','11:00','确认'],
    ['s4','A','叶 "木"','09:30','10:30','候补'],['s5','A','齐红','09:00','09:30','候补'],
    ['s6','A','远山','09:00','10:00','候补'],
  ];
  const all = ['s1','s2','s3','s4','s5','s6'];
  check('initial',same(await ids(),all) && await stats(3,3,180) && await p.isDisabled('#undo'));
  for (const [label,name,a,b] of [['blank','  ','12:30','13:30'],['missing','Eva','','10:30'],
    ['equal','Eva','12:30','12:30'],['reverse','Eva','12:30','11:30']]) {
    await add('A',name,a,b);
    check(label,same(await ids(),all) && await p.isDisabled('#undo') && (await p.innerText('#notice')).trim());
  }
  await room('B');
  check('single-room',same(await ids(),['s2']) && await stats(1,0,60));
  await remove('s2');
  check('filtered-cancel',same(await ids(),[]) && await stats(0,0,0));
  check('empty-export',await csv(p,'#export',[header]));
  await room('A');
  check('other-room-preserved',same(await ids(),aRows.map(r=>r[0])));
  await undo();
  check('undo-filter',await p.inputValue('#filter') === 'A' && await p.isDisabled('#undo') && await stats(2,3,120));
  check('csv-escaping',await csv(p,'#export',[header,...aRows]));
  await remove('s1');
  check('promote-after-skip',await state('s4','候补') && await state('s5','确认') && await state('s6','候补') && await stats(2,2,90));
  await remove('s3');
  check('sequential-promotions',await state('s4','确认') && await state('s6','候补') && await stats(2,1,90));
  await undo();
  check('undo-promotion',await state('s4','候补') && await state('s5','确认') && await state('s3','确认'));
  await undo();
  check('deep-undo',same(await ids(),aRows.map(r=>r[0])) && await stats(2,3,120) && await p.isDisabled('#undo'));
  await remove('s4');
  check('cancel-waiting',await stats(2,2,120) && !(await ids()).includes('s4'));
  await undo();
  await add('A','  <em>河边</em>  ','11:00','12:00');
  const id = (await ids()).at(-1);
  check('touching',!all.includes(id) && await state(id,'确认') && await stats(3,3,180));
  check('literal-name',(await text(id)).includes('<em>河边</em>') && await p.locator('#rows em').count() === 0);
  await add('A','第二间','11:30','12:00');
  const other = (await ids()).at(-1);
  check('conflict',other !== id && await state(other,'候补') && await stats(3,4,180));
  check('current-export',await csv(p,'#export',[header,...aRows,[id,'A','<em>河边</em>','11:00','12:00','确认'],[other,'A','第二间','11:30','12:00','候补']]));
  await add('B','同名不同房','11:00','12:00');
  await room('B');
  check('cross-room',await stats(2,0,120));
  await room('A');
  await p.setViewportSize({width:360,height:800});
  check('mobile-resize',await fits(p) && await p.inputValue('#filter')==='A' && await stats(3,4,180));
  await remove(id);
  check('mobile-promote',await state(other,'确认') && await stats(3,3,150));
  await undo();
  check('mobile-undo',await state(other,'候补') && await stats(3,4,180));
  const mobile = await open(browser, 'index.html', 360);
  check('phone-start',await fits(mobile) && await mobile.locator('#rows tr[data-id] button.cancel').count() === 6);
  // The brief allows compact layouts that hide optional columns such as IDs.
  const seedRows = [...aRows,['s2','B','Jamie','08:30','09:30','确认']];
  check('phone-visible',await mobile.locator('#rows tr[data-id]').evaluateAll((nodes,expected)=>{
    const visible = el => {
      if (!el?.checkVisibility({opacityProperty:true,visibilityProperty:true})) return false;
      const r = el.getBoundingClientRect();
      return r.left >= -1 && r.right <= innerWidth+1 && r.width > 0 && r.height > 0 &&
        el.scrollWidth <= el.clientWidth+1 && el.scrollHeight <= el.clientHeight+1;
    };
    return nodes.length === expected.length && expected.every(([id,,name,start,end])=>{
      const tr = nodes.find(row=>row.dataset.id === id);
      const button = tr?.querySelector('button.cancel');
      if (!visible(button) || button.disabled || !button.innerText.trim()) return false;
      const cells = [...tr.querySelectorAll('td')].filter(visible);
      return [name,start,end].every(value=>cells.some(cell=>cell.innerText.includes(value)));
    });
  },seedRows));
  await mobile.selectOption('#filter','A');
  check('phone-export',await csv(mobile,'#export',[header,...aRows]));
}


async function sla(browser) {
  const scope = options.includes('--all-eligible') ? 'eligible' : 'late';
  const args = options.filter(option => option !== '--all-eligible');
  const {summary,[scope]:detail} = JSON.parse(execFileSync('python3', ['-I',path.join(__dirname,'cases.py'),'expected','sla',...args], {encoding:'utf8'}));
  const p = await open(browser,'首响报告.html',1280);
  const header = detail[0];
  const selected = detail.slice(1).filter(r=>r[1]==='东港');
  const key = selected[5][0];
  const table = id => p.locator('#'+id+' tbody tr').evaluateAll(rows=>rows.map(tr=>[...tr.cells].map(td=>td.innerText.trim())));
  const count = async n => (await p.innerText('#count')).match(/\d+/g)?.includes(String(n));
  check('embedded-summary',same(await table('summary'),summary.slice(1)));
  check('initial-count',await count(detail.length-1));
  check('desktop-layout',await fits(p));
  check('all-download',await csv(p,'#download',detail));
  await p.selectOption('#filter','东港');
  const firstPage = await table('detail');
  check('filter',await count(selected.length) && firstPage.length>0 && same(firstPage,selected.slice(0,firstPage.length)));
  check('all-filtered-pages',await csv(p,'#download',[header,...selected]));
  await p.fill('#search',key);
  check('combined',await count(1) && same(await table('detail'),[selected[5]]));
  await p.setViewportSize({width:360,height:800});
  check('retain-filter',await p.inputValue('#filter')==='东港' && await p.inputValue('#search')===key);
  check('phone-layout',await fits(p));
  check('mobile-download',await csv(p,'#download',[header,selected[5]]));
  await p.fill('#search',detail.slice(1).find(r=>r[1]==='竹园')[0]);
  check('no-hit',await count(0) && !(await table('detail')).length);
  await p.click('#reset');
  check('reset',await count(detail.length-1) && !await p.inputValue('#filter') && !await p.inputValue('#search'));
  check('reset-download',await csv(p,'#download',detail));
}

(async()=>{
  const browser = await chromium.launch({executablePath:executable,headless:true,chromiumSandbox:true,
    args:['--disable-background-networking','--disable-component-update','--disable-extensions','--disable-quic',
      '--host-resolver-rules=MAP * ~NOTFOUND','--force-webrtc-ip-handling-policy=disable_non_proxied_udp']});
  const deadline = setTimeout(()=>void browser.close(),60000);
  try {
    await ({stock, booking, sla})[which](browser);
    check('offline-no-page-errors', !errors.length);
  } catch (e) {
    check('completed',false);
    console.error('Could not finish the fixture', e.name, e.stack?.split('\n').find(s=>s.includes('browser.cjs:'))?.split('browser.cjs:').at(-1));
  } finally {
    clearTimeout(deadline);
    await browser.close();
  }
  console.log(JSON.stringify(checks,null,2));
  if (!Object.values(checks).every(Boolean)) process.exitCode=1;
})().catch(()=>{console.error('Check the browser installation.');process.exitCode=2});
