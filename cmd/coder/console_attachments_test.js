'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = fs.readFileSync(__dirname + '/console_attachments.js', 'utf8');
const review = vm.runInNewContext(source + '\nattachmentReview;', { TextEncoder, TextDecoder, atob, btoa });
const file = data => ({ size: data.length, contentBase64: data.toString('base64') });

test('preview and mask preserve the UTF-8 BOM, line endings and literal output bytes', () => {
  const raw = '\uFEFF客户,编号\r\n🌱,Account.1\r\n张三,Account.1\r\n李四,account.1\n';
  const current = file(Buffer.from(raw));
  assert.equal(review.read(current), raw);
  const term = 'Account.1';
  assert.equal(review.matches(raw, term), 2);
  const edited = review.mask(raw, term);
  const want = '\uFEFF客户,编号\r\n🌱,***\r\n张三,***\r\n李四,account.1\n';
  assert.equal(edited, want);
  const data = review.encoded(edited);
  assert.deepEqual(Buffer.from(data.contentBase64, 'base64'), Buffer.from(want));
  assert.equal(data.size, Buffer.byteLength(want));
  assert.equal(review.read(current), raw);
  assert.equal(review.read(data), want);
});

test('matches are literal, non-overlapping and never split code units', () => {
  const text = '🌱🌱 a.*a.* $$$ ****';
  for (const term of ['', '\n', '  ', '🌱\n', '\udf31', '\ud83c', 'z'.repeat(513), 'absent']) {
    assert.equal(review.matches(text, term), 0);
    assert.equal(review.mask(text, term), null);
  }
  assert.equal(review.matches(text, 'a.*'), 2);
  assert.equal(review.mask(text, 'a.*'), '🌱🌱 ###### $$$ ****');
  assert.equal(review.mask(text, '🌱'), '****** a.*a.* $$$ ****');
  assert.equal(review.matches(text, '$$'), 1);
  assert.equal(review.mask('a#a*a•a×', 'a#a*a•a×'), null);
});

test('unreadable, binary and over-limit data never become approximate text copies', () => {
  for (const data of [Buffer.alloc(0), Buffer.from([0xc3]), Buffer.from('abc\0def'), Buffer.from([27, 91]), Buffer.alloc(524289, 65)]) {
    assert.equal(review.read(file(data)), null);
  }
  assert.equal(review.read({ size: 2, contentBase64: 'QQ==' }), null);
  const full = 'a'.repeat(524288);
  assert.equal(review.read(file(Buffer.from(full))), full);
  assert.equal(review.mask(full, 'a'), null);
  assert.equal(review.read(review.encoded(full)), full);
  assert.throws(() => review.encoded(full + 'b'));
});

test('upload names match the service byte limit, trimming and plain basename rules', () => {
  for (const invalid of ['', '\t', ' .hidden', '../escape', 'path\\item', 'one\ntwo', '文'.repeat(41)]) {
    assert.equal(review.uploadName(invalid), '');
  }
  assert.equal(review.uploadName(' a.csv  '), 'a.csv');
  assert.equal(review.uploadName('文'.repeat(40)), '文'.repeat(40));
});

test('literal search offsets and line numbers refer to the exact source bytes after decoding', () => {
  const text = '🌱\r\nabc\rx\r\nabc\nabc';
  const hits = [];
  assert.equal(review.matches(text, 'abc', hits), 3);
  assert.deepEqual(hits.map(i => review.lineNumber(text, i)), [2, 4, 5]);
  assert.ok(hits.every(i => text.slice(i, i + 3) === 'abc'));
});
