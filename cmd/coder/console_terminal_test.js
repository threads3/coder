'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const source = fs.readFileSync(__dirname + '/console_terminal.js', 'utf8');
const history = vm.runInNewContext(source + '\ncommandHistory;', {
  shellCommandRisk: command => command === 'blocked' ? 'dangerous' : 'routine',
  markdownQuoteLines: text => '> ' + text,
  t: (key, args) => key.replace('{code}', args?.code),
});
const item = { command: 'go test ./...', status: 'warning', exit: '1', output: 'Failure in TestExample\n[exit code: 1]' };

test('command filters distinguish execution, missing results and explicit non-execution', () => {
  for (const status of ['error', 'warning']) assert.equal(history.group(status), 'failed');
  for (const status of ['skipped', 'denied', 'rejected']) assert.equal(history.group(status), 'skipped');
  for (const status of ['pending', 'unknown']) assert.equal(history.group(status), 'missing');
  assert.equal(history.group('done'), 'done');
  assert.equal(history.matches(item, 'failed', 'testexample'), true);
  assert.equal(history.matches(item, '', ' GO TEST '), true);
  assert.equal(history.matches(item, '', '.*'), false);
  assert.equal(history.matches(item, 'done', 'failure'), false);
  assert.equal(history.label(item), 'Non-zero exit · 1');
  assert.equal(history.label({status: 'pending'}), 'No result recorded');
  assert.equal(history.label({status: 'pending', awaiting: true, label: 'waiting'}), 'waiting');
});

test('retry drafts require an executed step and never paste tool output', () => {
  for (const status of ['skipped', 'rejected', 'denied', 'pending', 'unknown']) {
    assert.equal(history.mayRetry({ ...item, status }), false);
  }
  for (const command of ['', 'blocked', 'x'.repeat(1601)]) assert.equal(history.mayRetry({ ...item, command }), false);
  assert.equal(history.mayRetry(item), true);
  for (const retry of [true, false]) {
    const text = history.draft(item, retry);
    assert.match(text, /> go test/);
    assert.doesNotMatch(text, /TestExample/);
    assert.match(text, retry ? /side effects/ : /Do not run/);
  }
});
