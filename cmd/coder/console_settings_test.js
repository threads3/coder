'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = fs.readFileSync(__dirname + '/console_settings.js', 'utf8');
const profiles = fs.readFileSync(__dirname + '/console_personalization.js', 'utf8');
const { createConsolePreferences, sendsMessage, createTaskProfile, profileText, matchSettings } = vm.runInNewContext(
  source + '\n' + profiles + '\n;({createConsolePreferences, sendsMessage, createTaskProfile, profileText, matchSettings})',
  { window:{}, document:{body:{dataset:{}}}, t:text => text },
);

function storage() {
  const data = new Map();
  return {
    getItem: key => data.get(key) ?? null,
    setItem: (key, value) => data.set(key, String(value)),
    removeItem: key => data.delete(key),
    keys: () => [...data.keys()],
  };
}

test('personal settings preserve earlier choices, ignore corrupt values and only save known fields', () => {
  const localStorage = storage();
  localStorage.setItem('coder-console-theme', 'light');
  localStorage.setItem('coder-console-language', 'en');
  localStorage.setItem('coder-console-sidebar', 'collapsed');
  localStorage.setItem('coder-console-sendKey', 'unexpected');
  const prefs = createConsolePreferences({localStorage}, false);
  assert.equal(prefs.get('theme'), 'light');
  assert.equal(prefs.get('language'), 'en');
  assert.equal(prefs.get('sidebar'), 'collapsed');
  assert.equal(prefs.get('sendKey'), 'enter');
  assert.equal(prefs.save({wide:'on', token:'unsafe'}), false);
  assert.equal(prefs.save({streaming:'sometimes'}), false);
  assert.equal(prefs.save({constructor:'unsafe'}), false);
  assert.equal(prefs.enabled('wide'), false);
  assert.equal(prefs.save({language:'auto', sendKey:'modifier', theme:'system'}), true);
  assert.deepEqual(localStorage.keys().sort(), ['coder-console-sendKey','coder-console-sidebar','coder-console-theme']);
  const restored = createConsolePreferences({localStorage}, false);
  assert.equal(restored.get('sendKey'), 'modifier');
  assert.equal(restored.get('theme'), 'system');
  assert.equal(restored.get('language'), 'auto');
});

test('team settings use the signed-in account, including on shared browsers and storage events', () => {
  const localStorage = storage();
  const host = {localStorage, sessionStorage:storage()};
  localStorage.setItem('coder-console-language', 'zh-CN');
  const prefs = createConsolePreferences(host, true);
  prefs.account('a');
  assert.equal(prefs.get('language'), 'auto');
  assert.equal(prefs.save({theme:'light', language:'en', timestamps:'off'}), true);
  const other = createConsolePreferences(host, true);
  assert.equal(other.get('language'), 'en');
  other.account('b');
  assert.equal(other.get('theme'), 'system');
  assert.equal(other.enabled('timestamps'), true);
  assert.equal(other.save({theme:'dark'}), true);
  assert.equal(prefs.sync(other.key('theme')).length, 0);
  assert.equal(prefs.get('theme'), 'light');
  other.account('a');
  assert.equal(other.save({timestamps:'on'}), true);
  assert.deepEqual([...prefs.sync(other.key('timestamps'))], ['timestamps']);
  assert.equal(prefs.enabled('timestamps'), true);
  localStorage.removeItem(prefs.key('theme'));
  assert.deepEqual([...prefs.sync(null)], ['theme']);
  assert.equal(prefs.get('theme'), 'system');
  assert.equal(localStorage.getItem('coder-console-language'), 'zh-CN');
});

test('storage denial and a failed section reset never report a successful save', () => {
  const denied = createConsolePreferences({get localStorage() { throw Error('blocked'); }}, false);
  assert.equal(denied.enabled('streaming'), true);
  assert.equal(denied.save({streaming:'off'}), false);
  assert.equal(denied.enabled('streaming'), true);
  const localStorage = storage();
  const prefs = createConsolePreferences({localStorage}, false);
  assert.equal(prefs.save({wide:'on', theme:'light'}), true);
  const remove = localStorage.removeItem;
  localStorage.removeItem = key => {
    if (key === prefs.key('theme')) throw Error('storage changed');
    remove(key);
  };
  assert.equal(prefs.save({wide:'off', theme:'dark'}), false);
  assert.equal(prefs.enabled('wide'), true);
  assert.equal(createConsolePreferences({localStorage}, false).get('theme'), 'light');
  assert.equal(localStorage.getItem(prefs.key('wide')), 'on');
});

test('send shortcuts leave newlines, composition and handled events alone', () => {
  const enter = {key:'Enter'};
  assert.equal(sendsMessage(enter, 'enter'), true);
  assert.equal(sendsMessage(enter, 'modifier'), false);
  for (const mode of ['enter','modifier','smart']) {
    for (const modifier of [{ctrlKey:true},{metaKey:true}]) {
      const chord = {...enter, ...modifier};
      assert.equal(sendsMessage(chord, mode), true);
      for (const extra of [{shiftKey:true},{altKey:true},{isComposing:true},{keyCode:229},{defaultPrevented:true},{key:'x'}]) {
        assert.equal(sendsMessage({...chord, ...extra}, mode), false);
      }
    }
  }
});

test('smart sending distinguishes multi-line and single-line drafts, including a trailing line break', () => {
  for (const value of ['summary', '中文', 'one\ntwo', 'paste\r\ntwo', 'line\n']) {
    const event = {key:'Enter', currentTarget:{value}};
    assert.equal(sendsMessage(event, 'smart'), !/[\r\n]/.test(value));
    assert.equal(sendsMessage({...event, metaKey:true}, 'smart'), true);
    assert.equal(sendsMessage({...event, isComposing:true}, 'smart'), false);
    assert.equal(sendsMessage({...event, shiftKey:true}, 'smart'), false);
  }
});

test('task profiles are opt-in, account-specific, and not mixed into UI or service configuration', () => {
  const host = {localStorage:storage(), sessionStorage:storage()};
  const prefs = createConsolePreferences(host, true);
  prefs.account('a');
  const a = createTaskProfile(host, prefs.key('personalization-v1'));
  assert.equal(a.get('autoInclude'), 'off');
  assert.equal(profileText(a), '');
  assert.equal(a.save({autoInclude:'on'}), true);
  assert.equal(profileText(a), '');
  assert.equal(a.save({replyLanguage:'en', replyDetail:'concise', instructions:'List affected files.'}), true);
  const expected = profileText(a);
  assert.match(expected, /Reply in English\.\nLead with the result/);
  assert.ok(expected.endsWith('List affected files.'));
  assert.equal(prefs.get('language'), 'auto');
  assert.equal(prefs.save({instructions:'not a UI preference'}), false);
  prefs.account('b');
  const b = createTaskProfile(host, prefs.key('personalization-v1'));
  b.sync(true);
  assert.equal(profileText(b), '');
  assert.equal(b.save({instructions:'Other format'}), true);
  a.sync(false);
  assert.equal(profileText(a), '');
  a.sync(true);
  assert.equal(profileText(a), expected);
  const reset = Object.fromEntries(['instructions', 'autoInclude', 'replyLanguage', 'replyDetail'].map(name => [name, a.default(name)]));
  assert.equal(a.save(reset), true);
  assert.equal(host.localStorage.getItem(a.key), null);
  assert.deepEqual(host.localStorage.keys(), [b.key]);
});

test('invalid or unavailable profile storage never injects text, accepts grants or reports a successful write', () => {
  const localStorage = storage();
  const profile = createTaskProfile({localStorage}, 'preferences');
  const valid = {autoInclude:'on', instructions:'Check all files.', replyLanguage:'auto', replyDetail:'auto'};
  assert.equal(profile.save(valid), true);
  for (const change of [{instructions:'x'.repeat(1201)}, {instructions:null}, {role:'system'}, {approval_mode:'auto'},
      {autoInclude:true}, {replyLanguage:'invalid'}, {replyDetail:'invalid'}]) {
    assert.equal(profile.save(change), false);
    localStorage.setItem(profile.key, JSON.stringify({...valid, ...change}));
    profile.sync(true);
    assert.equal(profileText(profile), '');
    assert.equal(profile.get('autoInclude'), 'off');
  }
  localStorage.setItem(profile.key, 'invalid JSON');
  profile.sync(true);
  assert.equal(profileText(profile), '');
  assert.equal(profile.save({instructions:'First'}), true);
  localStorage.setItem = () => { throw Error('quota'); };
  assert.equal(profile.save({instructions:'Second'}), false);
  assert.equal(profile.get('instructions'), 'First');
  const denied = createTaskProfile({get localStorage() { throw Error('denied'); }}, 'profile');
  denied.sync(true);
  assert.equal(profileText(denied), '');
  assert.equal(denied.save(valid), false);
});

test('settings search prefers names to incidental descriptions and only indexes explicit public copy', () => {
  const entries = [
    {title:'Text size', search:'text size preview reply'},
    {title:'Reply language', search:'reply language english'},
    {title:'Custom instructions', search:'custom instructions', value:'private note'},
  ];
  assert.equal(matchSettings(entries, 'REPLY')[0], entries[1]);
  assert.equal(matchSettings(entries, ' english   reply ')[0], entries[1]);
  assert.equal(matchSettings(entries, 'private').length, 0);
  assert.equal(matchSettings(entries, '').length, 3);
});

test('an SSH session does not load, persist or reuse a previous connection’s profile', () => {
  let accesses = 0;
  const profile = createTaskProfile({get localStorage() { accesses++; throw Error('not a trusted origin'); }}, null);
  profile.sync(true);
  assert.equal(profile.save({instructions:'Use this format'}), true);
  profile.sync(true);
  assert.match(profileText(profile), /Use this format/);
  profile.sync(false);
  profile.sync(true);
  assert.equal(profileText(profile), '');
  assert.equal(accesses, 0);
});
