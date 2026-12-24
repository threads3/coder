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

const inspect = vm.runInNewContext(fs.readFileSync(__dirname + '/console_table.js', 'utf8') + '\ntableInspect;', { t: s => s });

test('only an entire table with corresponding checked dimensions is eligible for totals', () => {
  const table = preview.tableRows('id,total\nx,1\ny,2', ',');
  const check = { valid: true, rows: 3, columns: 2 };
  assert.ok(inspect.eligible(table, check));
  assert.equal(inspect.eligible({ ...table, cropped: true }, check), false);
  for (const changes of [{ rows: 4 }, { columns: 1 }, { valid: false }, { unchecked: true }]) {
    assert.equal(inspect.eligible(table, { ...check, ...changes }), false);
  }
  assert.equal(inspect.eligible(table, undefined), false);
  table.rows[2].pop();
  assert.equal(inspect.eligible(table, check), false);
});

test('decimal column sums exclude labeled totals and preserve precision and signs', () => {
  const values = [
    ['id', 'a', 'b', 'c', 'd'], ['x', '0.10', ' 9007199254740993 ', '-20', '-0.01'],
    ['y', '0.2', '1.2', '+9.9', '0.007'], [' 合计：', '0.30', '', '', ''], ['Grand Total', '0.30', '', '', ''],
  ];
  const result = inspect.totals(values);
  assert.deepEqual([result.count, result.excluded], [2, 2]);
  assert.deepEqual(Array.from(result.sums, s => s.value), ['', '0.30', '9,007,199,254,740,994.2', '-10.1', '-0.003']);
  assert.equal(inspect.totals(values, true).sums[1].value, '0.90');
  assert.equal(inspect.totals([['a', 'b'], ['Total', '4']]).sums[1].raw, null);
  assert.equal(inspect.totals([['a', 'b'], ['Totally', '4']]).sums[1].value, '4');
});

test('do not infer values from identifiers, formulas, missing amounts or formatted text', () => {
  const values = ['001', '-00', '1e2', '$12', '12%', '1,234', '=1+2', '1.2.3', '一', '9'.repeat(400), '0.' + '1'.repeat(19)];
  const result = inspect.totals([['id', 'v'], ...values.map(v => ['x', v]), ['y', '  '], ['z', '12']]).sums[1];
  assert.equal(result.raw, null);
  assert.equal(result.mixed, values.length);
  assert.equal(result.empty, 1);
});

test('ratios use selected column totals and round one decimal place without dividing by zero', () => {
  const sums = inspect.totals([['id', 'paid', 'billed', 'zero'], ['x', '10.1', '10', '-1'], ['y', '209.9', '270', '1']]).sums;
  assert.equal(inspect.percent(sums[1], sums[2]), '78.6%');
  assert.equal(inspect.percent(sums[0], sums[2]), null);
  assert.equal(inspect.percent(sums[1], sums[3]), null);
  assert.equal(inspect.percent(sums[3], sums[2]), '0.0%');
  const [, a, b] = inspect.totals([['id', 'a', 'b'], ['one', '1', '-16']]).sums;
  assert.equal(inspect.percent(a, b), '-6.3%');
});

test('cell citations include the exact position and bounded quoted data without adjacent fields', () => {
  assert.equal(inspect.column(0), 'A');
  assert.equal(inspect.column(26), 'AA');
  assert.equal(inspect.column(39), 'AN');
  const text = inspect.reference('test\nfile.csv', [['id', 'private', 'amount'], ['#42', 'unrelated', '589\nnext']], 1, 2);
  assert.equal(text.split('\n').length, 3);
  assert.ok(text.includes('> "test\\nfile.csv" · C2 · "amount" · "589\\nnext" · A2 = "#42"'));
  assert.ok(!text.includes('unrelated'));
  assert.ok(inspect.reference('a.csv', [['info'], ['x'.repeat(80000)]], 1, 0).length < 650);
});

test('weekly file example can be recalculated independently before and after a correction', () => {
  for (const [wednesday, count, rate] of [[120, '270', '81.5%'], [130, '280', '78.6%']]) {
    const text = `day,received,solved\nMon,100,80\nTue,50,30\nWed,${wednesday},110\nTotal,${count},220\n`;
    const result = inspect.totals(preview.tableRows(text, ',').rows);
    assert.equal(result.sums[1].value, count);
    assert.equal(result.sums[2].value, '220');
    assert.equal(inspect.percent(result.sums[2], result.sums[1]), rate);
    assert.equal(result.excluded, 1);
  }
});

const branches = vm.runInNewContext(fs.readFileSync(__dirname + '/console_branches.js', 'utf8') +
  '\n({taskOperatorMessages, branchLinks});', { filePreview: preview, taskLabel: task => task.opening_title });

test('inherited rows cannot enter queue, edit, cancel or retry controls', () => {
  const rows = [{ id: 'parent', task: 'root' }, { id: 'mine', task: 'here' }, { id: 'legacy' }];
  const detail = { task_id: 'here', branch_source_task_id: 'root', operator_messages: rows };
  assert.deepEqual(branches.taskOperatorMessages(detail), [rows[1]]);
  assert.deepEqual(branches.taskOperatorMessages({ ...detail, branch_source_task_id: '' }), [rows[1], rows[2]]);
});

test('branch navigation uses source version numbers and never guesses a missing turn', () => {
  const snap = { thread: 'one', checkpoint: 'key' };
  const detail = { task_id: 'parent', thread_id: 'one', branch_snapshots: [
    { ...snap, boundary_entry: 'latest' }, { ...snap, boundary_entry: 'original' },
  ] };
  const tasks = ['original', 'not-here', 'latest'].map(key => ({
    task_id: 'copy-' + key, branch_source_task_id: 'parent', branch_boundary_entry: key, opening_title: key,
  }));
  tasks.push({ task_id: 'unrelated', branch_source_task_id: 'other', branch_boundary_entry: 'original' });
  assert.deepEqual(plain(branches.branchLinks(detail, tasks)), [
    { id: 'copy-original', turn: 1, title: 'original' },
    { id: 'copy-not-here', title: 'not-here' },
    { id: 'copy-latest', turn: 2, title: 'latest' },
  ]);
});
