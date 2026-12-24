'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = fs.readFileSync(__dirname + '/console_sources.js', 'utf8');
const review = vm.runInNewContext(source + '\nsourceReview;', {
  t: (key, vars) => key.replace(/\{(\w+)}/g, (_, name) => vars[name]),
});

test('searches literal case-insensitive text across line endings with physical line numbers', () => {
  const result = review.search('C++\r\n[Cost] 2026: 3.0\rnext\n[cost] -', '[cost]');
  assert.equal(result.count, 2);
  assert.equal(result.hits[0].line, 2);
  assert.equal(result.hits[1].line, 4);
  assert.equal(result.hits[0].before, 'C++');
  assert.equal(result.hits[0].after, 'next');
  assert.equal(review.excerpt(result.hits[0]), '[Cost] 2026: 3.0');
  for (const needle of ['a.*', 'C++', '^$', '(x)', '{10}', '\\', 'a|b']) {
    const match = review.search('aabb\n' + needle + '\n\n', needle);
    assert.equal(match.count, 1);
    assert.equal(match.hits[0].line, 2);
  }
  assert.equal(review.search('empty', '  ').count, 0);
});

test('counts matching lines, limits retained excerpts and locates text beyond the preview', () => {
  const crowded = review.search('id id id\n'.repeat(5200), 'id');
  assert.equal(crowded.count, 5200);
  assert.equal(crowded.hits.length, 400);
  const text = 'x'.repeat(29000) + '😀'.repeat(160) + 'a' + 'needle' + '😀'.repeat(350);
  const [hit] = review.search(text, 'needle').hits;
  const clipped = review.excerpt(hit);
  assert.ok(clipped.includes('needle'));
  assert.ok(clipped.startsWith('…') && clipped.endsWith('…'));
  assert.equal(Buffer.from(clipped).toString(), clipped);
  assert.ok(clipped.length <= 483);
});

test('selected lines, matches, misses and unavailable files stay distinct and focused drafts exclude neighbors', () => {
  const [price] = review.search('internal comment\nprice 9.99\nextra data', 'price').hits;
  const rows = [
    { path: 'a.md', count: 1, selected: price },
    { path: 'b.md', count: 1 },
    { path: 'c.md', count: 0 },
    { path: 'd.bin', error: 'not searchable' },
  ];
  const draft = review.notes(rows, 'price', 'Saved copy 1');
  assert.match(draft, /1 of 4/);
  assert.match(draft, /Saved copy 1/);
  assert.match(draft, /"a.md" · line 2\n> "price 9.99"/);
  assert.match(draft, /"b.md" · No excerpt selected/);
  assert.match(draft, /"c.md" · No matching line/);
  assert.match(draft, /"d.bin" · not searchable/);
  assert.doesNotMatch(draft, /internal comment|extra data/);
  const single = review.focusRequest('b.md', 'price');
  assert.match(single, /"b.md" for "price"/);
  assert.doesNotMatch(single, /a\.md|c\.md|d\.bin|9\.99/);
});
