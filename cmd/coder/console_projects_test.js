'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const { projectURL, projectPath, recentProjects, validProjectHead } = vm.runInNewContext(
  fs.readFileSync(__dirname + '/console_targets.js', 'utf8') + '\n' +
  fs.readFileSync(__dirname + '/console_projects.js', 'utf8') +
  '\n({projectURL, projectPath, recentProjects, validProjectHead})', {URL, TextEncoder});

test('worker project entries keep paths separate from clone URLs', () => {
  for (const path of ['/my repo/a', 'C:\\dev\\tools', 'E:/sources', '\\\\server\\shared\\app']) {
    assert.ok(projectPath(path), path);
    assert.equal(projectURL(path), '');
  }
  for (const url of ['https://git.example/test/repo.git', 'ssh://git@host:2222/project.git', 'file:///srv/git/mirror']) {
    assert.equal(projectURL(url), url);
    assert.equal(projectPath(url), false);
  }
  assert.equal(projectURL('git@example.org:group/my-repo.git'), 'ssh://git@example.org/group/my-repo.git');
  for (const value of ['folder', '../test','/one\ntwo', 'https://u:p@host/repo', 'https://token@git.example/test',
    'https://host/repo?token=x', 'https://host/repo#frag', 'ssh://user:password@host/repo', 'file://host/path',
    'ssh://git:@host/repo.git', 'https://example.com/' + 'a'.repeat(4096),
    'https://host/', 'http://insecure/repo', 'javascript:alert(1)', 'https://host/a\\b', 'https://host/%GG']) {
    assert.equal(projectURL(value), '', value);
    assert.equal(projectPath(value), false, value);
  }
});

test('only a full Git commit is eligible for version review', () => {
  for (const size of [40,64]) assert.ok(validProjectHead({commit:'e'.repeat(size),branch:'main'}));
  assert.ok(validProjectHead({commit:'a'.repeat(40)}));
  for (const head of [null, {}, {commit:'not a revision'}, {commit:'a'.repeat(8)},
    {commit:'e'.repeat(40),branch:42}]) assert.equal(validProjectHead(head), false);
});

test('recents use the latest record per project regardless of task ID order', () => {
  const tasks = [
    {repository:'/blue',record_updated_ms:170},
    {repository:'/gold',record_updated_ms:160},
    {repository:'/red',record_updated_ms:140},
    {repository:'/blue',record_updated_ms:110},
    {repository:'/green',record_updated_ms:120},
    {repository:'/black',record_updated_ms:130},
  ];
  for (const rows of [tasks,[...tasks].reverse()]) {
    assert.deepEqual(Array.from(recentProjects(rows,'','')), ['/blue','/gold','/red']);
    assert.deepEqual(Array.from(recentProjects(rows,'','green')), ['/green']);
  }
});

test('recents are deduplicated and limited to the selected service on older hosts', () => {
  const peer = 'a'.repeat(64);
  const tasks = [
    {repository:'/old'},
    {repository:'/same'},
    {repository:'/Team/Editor'},
    {repository:'/Team/Analyzer'},
    {repository:'/same'},
    {repository:'/host/folder', task_id:peer+'~task-1'},
    {repository:'/worker/project',remote:true},
    {repository:'/import',project_origin:{}},
    {repository:'/scratch',empty_workspace:true},
    {repository:'/archived',archived_at:'now'},
    {repository:'/transfer',file_origin:{}},
    {repository:'ssh://git@wrong-host/repo'},
  ];
  const read = (id = '', query = '') => Array.from(recentProjects(tasks,id,query));
  assert.deepEqual(read(), ['/same','/Team/Analyzer','/Team/Editor']);
  assert.deepEqual(read('', 'team'), ['/Team/Analyzer','/Team/Editor']);
  assert.deepEqual(read('', 'old'), ['/old']);
  assert.deepEqual(read(peer), ['/host/folder']);
  assert.deepEqual(read(peer, 'editor'), []);
  assert.deepEqual(read('b'.repeat(64)), []);
});
