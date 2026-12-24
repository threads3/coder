'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = fs.readFileSync(__dirname + '/console_reader.js', 'utf8');
const reader = vm.runInNewContext(source + '\nmessageReader;', {});

test('short messages keep markdown and long excerpts keep the final correction', () => {
  assert.equal(reader.excerpt('a'.repeat(6000)), null);
  const text = 'Initial note\r\n' + 'not final\r\n'.repeat(1500) + 'Final correction = 130\r\n';
  const {head, tail} = reader.excerpt(text);
  assert.equal(head, 'Initial note\nnot final\nnot final');
  assert.ok(tail.endsWith('Final correction = 130'));
  assert.ok(tail.split('\n').length <= 4);
  const edges = reader.excerpt('a'.repeat(219) + '🌱' + 'b'.repeat(9000) + '🌱' + 'c'.repeat(319));
  assert.equal(edges.head, 'a'.repeat(219));
  assert.equal(edges.tail, 'c'.repeat(319));
});

test('finds literal occurrences and quotes only the selected physical line', () => {
  const text = '🌱\n  Cost [V1]? (+)\n  COST [v1]? (+)\n';
  const offsets = reader.matches(text, '[v1]? (+)');
  assert.equal(offsets.length, 2);
  const last = reader.lineAt(text, offsets[1]);
  assert.equal(last.number, 3);
  assert.equal(last.text, '  COST [v1]? (+)');
  assert.equal(reader.lineAt(text, 0).number, 1);
  assert.equal(reader.matches('a'.repeat(50000), 'A').length, 50000);
  assert.equal(reader.matches(text, '').length, 0);
  assert.equal(reader.matches('a'.repeat(9700), 'a'.repeat(161)).length, 0);
});
