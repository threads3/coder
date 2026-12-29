'use strict';

// Static integrity checks for the console dictionary. Browser E2E proves the
// visible language switch; this fast unit test catches the much more common
// maintenance failure mode: a dynamic product string missing its reviewed
// zh-CN resource, a duplicated key, or a translation dropping a variable that
// the UI interpolates into operational evidence.

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

function evaluateLiteral(source) {
  return vm.runInNewContext(source, Object.create(null), { timeout: 100 });
}

function dictionarySource() {
  const source = fs.readFileSync(__dirname + '/console_i18n.js', 'utf8');
  const start = source.indexOf('const zh = {');
  const end = source.indexOf('\n  };', start);
  assert.notEqual(start, -1, 'zh dictionary start exists');
  assert.notEqual(end, -1, 'zh dictionary end exists');
  return {
    objectSource: source.slice(start + 'const zh = '.length, end) + '}',
    lines: source.slice(start, end).split('\n'),
  };
}

function dictionary() {
  const parsed = dictionarySource();
  return evaluateLiteral('(' + parsed.objectSource + ')');
}

function literalKeys() {
  const keys = [];
  for (const line of dictionarySource().lines) {
    const match = line.match(/^\s{4}((?:'(?:\\.|[^'\\])*')|(?:"(?:\\.|[^"\\])*")):/);
    if (match) keys.push(evaluateLiteral(match[1]));
  }
  return keys;
}

function templateVars(text) {
  return [...String(text).matchAll(/\{([a-zA-Z0-9_]+)\}/g)].map((match) => match[1]).sort();
}

function consoleTKeys() {
  const source = ['console.js', 'console_spaces.js', 'console_account.js', 'console_settings.js', 'console_personalization.js', 'console_memory.js', 'console_browser.js', 'console_team.js', 'console_select.js', 'console_studio.js', 'console_acceptance.js', 'console_files.js', 'console_sources.js', 'console_table.js', 'console_table_review.js', 'console_bundle.js', 'console_question.js', 'console_log_content.js', 'console_logs.js', 'console_branches.js', 'console_brief.js', 'console_reader.js', 'console_attachments.js', 'console_receipts.js', 'console_review.js', 'console_terminal.js', 'console_preview.js', 'console_cloud.js', 'console_targets.js', 'console_projects.js', 'console_handoff.js', 'console_git.js'].map(name => fs.readFileSync(__dirname + '/' + name, 'utf8')).join('\n');
  const keys = [];
  const call = /\bt\(/g;
  let match;
  while ((match = call.exec(source))) {
    let index = match.index + match[0].length;
    while (/\s/.test(source[index])) index++;
    const quote = source[index];
    if (quote !== "'" && quote !== '"') continue;
    let end = index + 1;
    while (end < source.length) {
      if (source[end] === '\\') end += 2;
      else if (source[end] === quote) break;
      else end++;
    }
    assert.ok(end < source.length, 'unterminated t() string literal');
    keys.push(evaluateLiteral(source.slice(index, end + 1)));
    call.lastIndex = end + 1;
  }
  return keys;
}

test('zh-CN dictionary has unique non-empty canonical resources', () => {
  const keys = literalKeys();
  assert.equal(new Set(keys).size, keys.length, 'duplicate zh-CN dictionary keys');
  const zh = dictionary();
  for (const [key, value] of Object.entries(zh)) {
    assert.ok(key.trim(), 'canonical key is not empty');
    assert.ok(!/[\u3400-\u9fff]/.test(key), 'canonical key remains English source text: ' + key);
    assert.equal(typeof value, 'string', key);
    assert.ok(value.trim(), 'zh-CN value is not empty: ' + key);
    assert.deepEqual(templateVars(value), templateVars(key), 'interpolation variables match for ' + key);
  }
});

test('every literal dynamic console product string has a zh-CN resource', () => {
  const zh = dictionary();
  const missing = [...new Set(consoleTKeys())].filter((key) => !(key in zh));
  assert.deepEqual(missing, []);
});

test('critical general-agent and evidence-boundary resources are explicit', () => {
  const zh = dictionary();
  for (const key of [
    'What should coder work on?',
    'Ask coder to fix a problem, create something, organize files, or improve this workspace',
    'Project folder or Git URL (optional)',
    'Clone from Git URL',
    'Use a Git URL without credentials, query or fragment.',
    'Start task',
    'coder is working',
    'Stop',
    'Successful exact test evidence recorded',
    'Could not start the task: {error}',
  ]) {
    assert.ok(zh[key], 'missing critical resource: ' + key);
  }
  assert.equal(zh['Start task'], '开始任务');
  assert.equal(zh['Stop'], '停止');
});
