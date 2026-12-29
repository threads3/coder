'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const vm = require('node:vm');

const source = ['console_spaces.js','console_settings.js'].map(name=>fs.readFileSync(__dirname+'/'+name,'utf8')).join('\n');
const origin = 'http://127.0.0.1:7788';
const a = 'a'.repeat(32), b = 'b'.repeat(32);

function storage() {
  const data = Object.create(null);
  Object.defineProperties(data,{
    getItem:{value:key=>data[key] ?? null},
    setItem:{value:(key,value)=>{data[key]=String(value);}},
    removeItem:{value:key=>{delete data[key];}},
  });
  return data;
}

function load(dataset = {}, localStorage = storage(), sessionStorage = storage()) {
  const location = {origin,hash:'#tasks/task-'+'f'.repeat(24)};
  const host = {location,localStorage,sessionStorage};
  const context = {window:host,...host,document:{body:{dataset}},URL,crypto,state:{token:'test'}};
  return vm.runInNewContext(source + '\n;({parseSpaceLink,spaceRequestURL,spaceStorageKey,teamBrowserID,clearSpaceTab,rememberSpaceRoute,lastSpaceRoute,readVisitedSpaces,rememberSpaces,spaceShortcuts,updateShortcut,consolePrefs})',context);
}

test('only canonical console links may carry an invitation into a space',()=>{
  const {parseSpaceLink:parse}=load();
  const code='#join='+'s'.repeat(43);
  const path='/spaces/'+a+'/coder/console/';
  assert.equal(parse(origin+path+code,origin).href,origin+path+code);
  assert.equal(parse('https://teams.example',origin).address,'https://teams.example/coder/console/');
  assert.equal(parse('http://[::1]:7790/',origin).external,true);
  assert.equal(parse(origin+'/coder/console/'+code,origin,true).external,false);
  for(const value of [
    origin+'/coder/console/'+code,origin+'/spaces/../coder/console/',
    'http://external.example/', 'https://login:password@teams.example/', 'https://teams.example/coder/console/?join=secret',
    'https://teams.example\\@other.example/', 'javascript:alert(1)', 'data:text/plain,hi', 'file:///etc/passwd',
    origin+'/spaces/bad/coder/console/', origin+path+'#join=short',origin+path+'#jump=other', origin+path+'#tasks/../../personal',
    origin+path+'#sso=invalid',origin+'/spaces/'+a+'/coder/team/login', 'https://teams.example/anything',
  ]) assert.equal(parse(value,origin),null,value);
});

test('shortcuts retain only the chosen server address and are revalidated on read',()=>{
  const local=storage();
  const ui=load({},local);
  const target=ui.parseSpaceLink('https://team.example/coder/console/#join='+'q'.repeat(43),origin);
  ui.updateShortcut(target,true);
  ui.updateShortcut(target,true);
  assert.equal(ui.spaceShortcuts().length,1);
  assert.equal(JSON.stringify(local).includes('join='),false);
  local.setItem('coder-space:addresses',JSON.stringify([target.address,target.href,origin+'/'+a,'javascript:alert(1)',true,null]));
  assert.equal(ui.spaceShortcuts().length,1);
  ui.updateShortcut(target,false);
  assert.equal(ui.spaceShortcuts().length,0);
});

test('team routing preserves escaped thread IDs and rejects foreign and unrelated endpoints',()=>{
  const u = new URL('/v1/threads/local%2Foperator%2Ftask-a/entries?after=100',origin);
  const ui = load({team:'true',space:a});
  const here = ui.spaceRequestURL(u);
  assert.equal(here.href,origin+'/spaces/'+a+u.pathname+u.search);
  assert.equal(load({team:'true'}).spaceRequestURL(u).href,u.href);
  assert.equal(load({team:'true',accountSpace:'true'}).spaceRequestURL(u).href,origin+'/spaces/personal'+u.pathname+u.search);
  for (const url of ['https://other.example/coder/team/session','/coder/console/','/spaces/'+b+'/coder/v1/tasks','/v1/admin','/coder/team/../../secret']) {
    assert.throws(()=>ui.spaceRequestURL(new URL(url,origin)));
  }
  assert.throws(()=>load({team:'true',space:'..'}).spaceRequestURL(u));
});

test('space switching keeps drafts, nonces, last tasks and personal instructions separate',()=>{
  const local=storage(), tab=storage();
  const personal=load({},local,tab);
  personal.consolePrefs.save({theme:'light',language:'zh-CN',sendKey:'smart'});
  const first=load({team:'true',space:a},local,tab);
  const second=load({team:'true',space:b},local,tab);
  assert.notEqual(first.teamBrowserID(a),second.teamBrowserID(b));
  assert.equal(first.teamBrowserID(a),first.teamBrowserID(a));
  for (const [idx,ui] of [personal,first,second].entries()) {
    tab.setItem(ui.spaceStorageKey('coder-console-drafts-v1'),'draft-'+idx);
    ui.rememberSpaceRoute();
  }
  first.consolePrefs.account('same');
  second.consolePrefs.account('same');
  assert.equal(first.consolePrefs.get('theme'),'light');
  assert.equal(first.consolePrefs.get('sendKey'),'enter');
  first.consolePrefs.save({theme:'dark',sendKey:'modifier'});
  assert.equal(second.consolePrefs.get('theme'),'light');
  assert.equal(second.consolePrefs.get('sendKey'),'enter');
  assert.notEqual(first.consolePrefs.key('personalization-v1'),second.consolePrefs.key('personalization-v1'));
  first.rememberSpaces([{id:a,name:'Alpha',login:'owner',password:'secret'}],true);
  assert.ok(!JSON.stringify(tab).includes('secret'));
  first.clearSpaceTab(tab,a);
  assert.equal(first.lastSpaceRoute(a),'');
  assert.equal(tab.getItem(first.spaceStorageKey('coder-console-drafts-v1')),null);
  assert.equal(tab.getItem(personal.spaceStorageKey('coder-console-drafts-v1')),'draft-0');
  assert.equal(tab.getItem(second.spaceStorageKey('coder-console-drafts-v1')),'draft-2');
  assert.match(second.lastSpaceRoute(b),/^#tasks\/task-/);
  assert.equal(second.readVisitedSpaces().length,1);
  tab.setItem(first.spaceStorageKey('coder-space:last'),'#join='+'a'.repeat(43));
  assert.equal(first.lastSpaceRoute(a),'');
  const account=load({team:'true',accountSpace:'true'},local,tab);
  const team=load({team:'true'},local,tab);
  account.consolePrefs.account('same');
  team.consolePrefs.account('same');
  assert.equal(account.consolePrefs.key('theme'),team.consolePrefs.key('theme'));
  assert.notEqual(account.consolePrefs.key('personalization-v1'),team.consolePrefs.key('personalization-v1'));
});
