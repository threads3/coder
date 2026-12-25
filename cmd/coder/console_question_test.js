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

const readQuestionAnswer = vm.runInNewContext(source + '\nreadQuestionAnswer;', { TextDecoder });
const streamed = body => new Response(body, { headers: { 'Content-Type': 'application/x-ndjson; charset=utf-8' } });

test('an explanation handles split UTF-8 and replaces the preview with the authoritative answer', async () => {
  const frames = [
    { type: 'delta', text: '第一段' },
    { type: 'delta', text: '\n<example>' },
    { type: 'answer', answer: { text: '最终回答', truncated: true, usage: { output_tokens: 28 } } },
  ];
  const bytes = new TextEncoder().encode(frames.map(f => JSON.stringify(f) + '\n').join(''));
  const response = streamed(new ReadableStream({
    start(controller) {
      for (let i = 0; i < bytes.length; i += 2) controller.enqueue(bytes.subarray(i, i + 2));
      controller.close();
    },
  }));
  const seen = [];
  const answer = await readQuestionAnswer(response, part => seen.push(part));
  assert.deepEqual(seen, ['第一段', '\n<example>']);
  assert.deepEqual(JSON.parse(JSON.stringify(answer)), frames[2].answer);
});

test('a JSON-only server still responds to a single question', async () => {
  const answer = { text: 'complete', refused: true };
  assert.deepEqual(await readQuestionAnswer(Response.json(answer), () => assert.fail()), answer);
});

test('an interrupted explanation never promotes partial text to a complete answer', async () => {
  for (const end of ['', '{"type":"error"}\n', '{"type":"thinking","text":"private"}\n', '{"type":"answer"']) {
    const seen = [];
    const response = streamed('{"type":"delta","text":"partial"}\n' + end);
    await assert.rejects(readQuestionAnswer(response, part => seen.push(part)));
    assert.deepEqual(seen, ['partial']);
  }
});
