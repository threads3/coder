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
