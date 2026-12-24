'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const js = fs.readFileSync(__dirname + '/console_files.js', 'utf8');
const preview = vm.runInNewContext(js + '\nfilePreview;', Object.create(null));
const plain = value => JSON.parse(JSON.stringify(value));

test('history only includes usable checkpoints from this exact local thread', () => {
  const snap = { thread: 'one', checkpoint: 'x', boundary_entry: 'yes' };
  const detail = { thread_id: 'one', branch_snapshots: [
    snap, null, { ...snap, error: 'cannot save' }, { ...snap, thread: 'two' }, { ...snap, boundary_entry: '' },
  ] };
  assert.deepEqual(plain(preview.versions(detail)), [snap]);
  for (const key of ['in_place', 'remote']) assert.equal(preview.versions({ ...detail, [key]: true }).length, 0);
});

test('delimited preview preserves quoted fields, empty cells and record boundaries', () => {
  const values = preview.tableRows('id,title,\r\n1,"a,""b""\nnext",\r\n\r\n2,last,""\r\n', ',');
  assert.deepEqual(plain(values), { rows: [['id', 'title', ''], ['1', 'a,"b"\nnext', ''], ['2', 'last', '']], cropped: false });
  assert.deepEqual(plain(preview.tableRows('""\r\n""', ',').rows), [[''], ['']]);
  assert.deepEqual(plain(preview.tableRows('one\ttwo\nx\ty\n', '\t').rows), [['one', 'two'], ['x', 'y']]);
});

test('preview bounds both axes and advertises omitted data', () => {
  assert.deepEqual(plain(preview.tableRows('a,b,c\n1,2,3\n4,5,6', ',', 2, 2)), {
    rows: [['a', 'b'], ['1', '2']], cropped: true,
  });
  assert.equal(preview.tableRows('a\nb\n', ',', 2).cropped, false);
  assert.equal(preview.tableRows('a\nb\nc', ',', 2).cropped, true);
  assert.equal(preview.tableRows(','.repeat(60000), ',').rows[0].length, 40);
});

test('line comparison aligns inserts and retains accurate original and new numbers', () => {
  assert.deepEqual(plain(preview.changedLines('a\nb\nc\nd', 'a\nx\nb\ny\nd')), {
    added: 2, removed: 1,
    rows: [
      { minus: false, line: 2, text: 'x' },
      { minus: true, line: 3, text: 'c' },
      { minus: false, line: 4, text: 'y' },
    ],
  });
  assert.equal(preview.changedLines('a\n', 'a').removed, 1);
  assert.equal(preview.changedLines('same', 'same').rows.length, 0);
  const old = 'head\n'.repeat(1200);
  assert.equal(preview.changedLines(old, old + 'x').added, 1);
  assert.equal(preview.changedLines(old, 'x\n'.repeat(1200)), null);
  assert.equal(preview.changedLines('a'.repeat(80001), ''), null);
});

test('rendering is capped independently from full change counts', () => {
  const diff = preview.changedLines('a\n', 'a\n' + 'extra\n'.repeat(400));
  assert.equal(diff.added, 400);
  assert.equal(diff.rows.length, 150);
});

const visual = vm.runInNewContext(fs.readFileSync(__dirname + '/console_preview.js', 'utf8') + '\nstaticPreview;', Object.create(null));
test('only listed page-relative assets are supported', () => {
  const manifest = new Set(['site/style.css', 'site/a b.png', 'site/icons/a.svg', 'secret.css', 'site/.git/config']);
  const resolve = href => visual.relativeAsset('site/index.html', href, manifest);
  assert.equal(resolve('style.css'), 'site/style.css');
  assert.equal(resolve('./style.css?v=1'), 'site/style.css');
  assert.equal(resolve('./a%20b.png#tile'), 'site/a b.png');
  for (const src of ['../secret.css', '%2e%2e/secret.css', 'unlisted.css', '/site/style.css', '%2fsite/style.css', 'file:///site/style.css',
    'https://example.invalid/site/style.css', '//example.invalid', 'data:text/plain,text', '.git/config', 'bad%', 'a\\style.css', '']) {
    assert.equal(resolve(src), '', src);
  }
});

test('image display requires a recognized extension and a matching signature', () => {
  const png = new Uint8Array([137, 80, 78, 71, 13, 10, 26, 10]);
  assert.equal(visual.imageType('a.png', png), 'image/png');
  assert.equal(visual.imageType('a.jpg', png), '');
  assert.equal(visual.imageType('a.svg', png), '');
  assert.equal(visual.imageType('a.PNG', new TextEncoder().encode('<svg/>')), '');
  assert.equal(visual.imageType('a.PNG', null), '');
});

test('write review suggests a new draft only for independent line edits', () => {
  const source = fs.readFileSync(__dirname + '/console_review.js', 'utf8');
  const { combine } = vm.runInNewContext(source + '\nwriteReview;', Object.create(null));
  assert.equal(combine('A\r\nB\r\n', 'A\r\n新\r\n', '提案\r\nB\r\n'), '提案\r\n新\r\n');
  for (const [base, live, proposal] of [
    ['A\nB', 'A\nC', 'A\nD'], // overlapping edits
    ['A\nB', 'A\nC', 'A\nB'], // no proposal
    ['A\nB', 'A\nB', 'C\nB'], // no new edits
    ['A\nB', 'A\nC\nB', 'D\nB'], // insertion
    ['A\nB', 'A', 'C\nB'], // deletion
    ['A\nB\nC', 'B\nA\nC', 'A\nB\nD'], // reorder
    ['A\nB\nB', 'A\nB\nC', 'D\nB\nB'], // duplicate
    ['', 'B', 'A'], ['X'.repeat(80001), 'B', 'A'],
  ]) assert.equal(combine(base, live, proposal), null);
});
