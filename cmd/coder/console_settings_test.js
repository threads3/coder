'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = fs.readFileSync(__dirname + '/console_settings.js', 'utf8');
const { createConsolePreferences, sendsMessage } = vm.runInNewContext(
  source + '\n;({createConsolePreferences, sendsMessage})',
  { window:{}, document:{body:{dataset:{}}} },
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
  for (const mode of ['enter','modifier']) {
    for (const modifier of [{ctrlKey:true},{metaKey:true}]) {
      const chord = {...enter, ...modifier};
      assert.equal(sendsMessage(chord, mode), true);
      for (const extra of [{shiftKey:true},{altKey:true},{isComposing:true},{keyCode:229},{defaultPrevented:true},{key:'x'}]) {
        assert.equal(sendsMessage({...chord, ...extra}, mode), false);
      }
    }
  }
});
