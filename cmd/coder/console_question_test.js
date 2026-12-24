'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = fs.readFileSync(__dirname + '/console_question.js', 'utf8');
const excerpt = vm.runInNewContext(source + '\nquestionExcerpt;', Object.create(null));
const text = value => ({ type: 'text', text: value });
const reply = (...content) => ({ type: 'message', data: { role: 'assistant', content } });

test('a reference uses the last plain reply and excludes non-text blocks', () => {
  const previous = reply(text('previous'));
  const last = reply(text('  first paragraph'), { type: 'thinking', text: 'private' },
    { type: 'image', text: 'image' }, text('second paragraph '));
  assert.equal(excerpt([previous, last]), 'first paragraph\nsecond paragraph');
  assert.equal(excerpt([last, reply(text('   '))]), 'first paragraph\nsecond paragraph');
});

test('a tool step, injected text or user input cannot become a reply reference', () => {
  const noise = [
    reply(text('I will run a command.'), { type: 'tool_use' }),
    reply(text('Result:'), { type: 'tool_result', text: 'raw output' }),
    { ...reply(text('injected')), type: 'injected' },
    { type: 'message', data: { role: 'user', content: [text('question')] } },
    reply({ type: 'thinking', text: 'private' }), reply({ type: 'text', text: 123 }), null,
  ];
  assert.equal(excerpt(noise), '');
  assert.equal(excerpt([reply(text('safe')), ...noise]), 'safe');
});
