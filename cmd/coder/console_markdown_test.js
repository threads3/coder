'use strict';

const assert = require('node:assert/strict');
const test = require('node:test');
const markdown = require('./console_markdown.js');

function textOf(nodes) {
  return nodes.map((node) => {
    if (node.type === 'text' || node.type === 'code') return node.text;
    if (node.type === 'linebreak') return '\n';
    if (node.children) return textOf(node.children);
    return '';
  }).join('');
}

test('markdown renders headings, emphasis, links, and inline code as structured nodes', () => {
  const blocks = markdown.parseMarkdown('## Plan\nUse **careful** `git status` and [docs](https://example.com/docs).');
  assert.equal(blocks.length, 2);
  assert.equal(blocks[0].type, 'heading');
  assert.equal(blocks[0].depth, 2);
  assert.equal(textOf(blocks[0].children), 'Plan');
  assert.equal(blocks[1].type, 'paragraph');
  assert.deepEqual(blocks[1].children.filter((node) => node.type === 'strong'), [{ type: 'strong', children: [{ type: 'text', text: 'careful' }] }]);
  assert.deepEqual(blocks[1].children.filter((node) => node.type === 'code'), [{ type: 'code', text: 'git status' }]);
  const link = blocks[1].children.find((node) => node.type === 'link');
  assert.equal(link.href, 'https://example.com/docs');
  assert.equal(textOf(link.children), 'docs');
});

test('fenced code preserves literal markdown and line endings', () => {
  const blocks = markdown.parseMarkdown('Before\n\n```go\n**not bold**\nif true {\n}\n```\n\nAfter');
  assert.deepEqual(blocks.map((block) => block.type), ['paragraph', 'code', 'paragraph']);
  assert.equal(blocks[1].language, 'go');
  assert.equal(blocks[1].text, '**not bold**\nif true {\n}');
});

test('lists and blockquotes remain structured without losing text', () => {
  const blocks = markdown.parseMarkdown('- first\n- second\n  continuation\n\n1. one\n2. two\n\n> quoted **strong**');
  assert.deepEqual(blocks.map((block) => block.type), ['list', 'list', 'quote']);
  assert.equal(blocks[0].ordered, false);
  assert.equal(blocks[0].items.length, 2);
  assert.equal(textOf(blocks[0].items[1].children), 'second\ncontinuation');
  assert.equal(blocks[1].ordered, true);
  assert.equal(blocks[2].children[0].children.some((node) => node.type === 'strong'), true);
});

test('unsafe links are literal text and html is never interpreted', () => {
  const blocks = markdown.parseMarkdown('[click](javascript:alert(1)) <img src=x onerror=alert(1)>');
  assert.equal(blocks.length, 1);
  assert.equal(blocks[0].children.some((node) => node.type === 'link'), false);
  assert.equal(textOf(blocks[0].children), '[click](javascript:alert(1)) <img src=x onerror=alert(1)>');
});

test('markdown link destinations preserve balanced parentheses', () => {
  const blocks = markdown.parseMarkdown('[weighted mean](https://example.com/wiki/Mean_(weighted)) and [plain](https://example.com/docs).');
  const links = blocks[0].children.filter((node) => node.type === 'link');
  assert.equal(links.length, 2);
  assert.equal(links[0].href, 'https://example.com/wiki/Mean_(weighted)');
  assert.equal(textOf(links[0].children), 'weighted mean');
  assert.equal(links[1].href, 'https://example.com/docs');
});

test('bare urls become safe links without consuming sentence punctuation', () => {
  const blocks = markdown.parseMarkdown('See https://example.com/a,b.');
  const link = blocks[0].children.find((node) => node.type === 'link');
  assert.equal(link.href, 'https://example.com/a,b');
  assert.equal(textOf(blocks[0].children), 'See https://example.com/a,b.');
});

test('crlf input and escaped punctuation round trip visibly', () => {
  const blocks = markdown.parseMarkdown('line one\r\nline two with \\*literal\\*');
  assert.equal(blocks.length, 1);
  assert.equal(textOf(blocks[0].children), 'line one\nline two with *literal*');
});

test('underscores remain copyable code identifiers while asterisk emphasis works', () => {
  const blocks = markdown.parseMarkdown('Use snake_case and __init__ plus *real emphasis* and _literal emphasis_.');
  assert.equal(textOf(blocks[0].children), 'Use snake_case and __init__ plus real emphasis and _literal emphasis_.');
  const emphasis = blocks[0].children.filter((node) => node.type === 'emphasis');
  assert.equal(emphasis.length, 1);
  assert.equal(textOf(emphasis[0].children), 'real emphasis');
});

test('pipe tables parse header, alignment, and ragged rows', () => {
  const blocks = markdown.parseMarkdown('| 日期 | 收到 | 解决率 |\n|:---|---:|---|\n| 周一 | 100 | 80.0% |\n| 合计 | 150 |\n\nafter');
  assert.equal(blocks[0].type, 'table');
  assert.deepEqual(blocks[0].header, ['日期', '收到', '解决率']);
  assert.deepEqual(blocks[0].aligns, ['left', 'right', '']);
  assert.deepEqual(blocks[0].rows[1], ['合计', '150']);
  assert.equal(blocks[1].type, 'paragraph');
});

test('escaped pipes stay inside a cell and non-tables remain paragraphs', () => {
  const blocks = markdown.parseMarkdown('| a \\| b | c |\n|---|---|\n| 1 | 2 |');
  assert.equal(blocks[0].type, 'table');
  assert.deepEqual(blocks[0].header, ['a | b', 'c']);
  const plain = markdown.parseMarkdown('a | b\nnot a delimiter');
  assert.equal(plain[0].type, 'paragraph');
  const noPipes = markdown.parseMarkdown('some text\n---\nmore');
  assert.equal(noPipes.some((block) => block.type === 'table'), false);
});

test('thematic breaks parse as hr without eating list items', () => {
  const blocks = markdown.parseMarkdown('above\n\n---\n\n- item one\n- item two\n\n***');
  assert.deepEqual(blocks.map((block) => block.type), ['paragraph', 'hr', 'list', 'hr']);
});

test('a wide seven-column table keeps every column', () => {
  const header = '| a | b | c | d | e | f | g |';
  const delimiter = '|---|---|---|---|---|---|---|';
  const row = '| 1 | 2 | 3 | 4 | 5 | 6 | 7 |';
  const blocks = markdown.parseMarkdown(header + '\n' + delimiter + '\n' + row);
  assert.equal(blocks[0].type, 'table');
  assert.equal(blocks[0].columns, 7);
  assert.deepEqual(blocks[0].rows[0], ['1', '2', '3', '4', '5', '6', '7']);
});
