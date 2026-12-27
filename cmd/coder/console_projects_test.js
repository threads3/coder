'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const { projectURL, projectPath, recentProjects, validProjectHead, gitProjectName, portableGitURL, cloneProblem } = vm.runInNewContext(
  fs.readFileSync(__dirname + '/console_targets.js', 'utf8') + '\n' +
  fs.readFileSync(__dirname + '/console_projects.js', 'utf8') +
  '\n({projectURL, projectPath, recentProjects, validProjectHead, gitProjectName, portableGitURL, cloneProblem})', {
    URL, TextEncoder, t:key => key,
    agentHosts:{selected:() => peerID, info:() => capabilities},
  });

let peerID = '';
let capabilities = {git_clone:true};

test('agent project entries keep paths separate from clone URLs', () => {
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
    'https://host/', 'ssh://git@-host/group/app.git', 'git@-host:team/app.git',
    'git@host:group/' + 'a'.repeat(4077) + '.git', 'https://git.example/r%0a', 'ssh://%2duser@host/repo',
    'http://insecure/repo', 'javascript:alert(1)', 'https://host/a\\b', 'https://host/%GG']) {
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

test('only reviewed network URLs follow the task between agents', () => {
  const url = 'https://git.example/team/awesome.git';
  const ssh = 'ssh://git@git.example:2222/repos/editor.git';
  assert.equal(gitProjectName(url), 'team/awesome');
  assert.equal(gitProjectName(ssh), 'repos/editor');
  assert.equal(gitProjectName('file:///srv/mirror.git'), 'mirror');
  for (const value of [url, ssh]) assert.equal(portableGitURL(value), value);
  for (const value of ['file:///local/repo', '/var/code', 'git@host:team/app', 'https://user:p@git.example/repo',
    'https://example/app#main', 'https://example/app?token=s', 'http://invalid/unsafe']) {
    assert.equal(portableGitURL(value), '');
  }
  assert.equal(cloneProblem('file:///local/repo'), '');
  try {
    peerID = 'a'.repeat(64);
    assert.match(cloneProblem('file:///local/repo'), /HTTPS or SSH/);
    assert.equal(cloneProblem(ssh), '');
    capabilities = {};
    assert.match(cloneProblem(url), /Update Coder/);
    assert.match(cloneProblem('https://token@example/repo.git'), /without credentials/);
  } finally {
    peerID = '';
    capabilities = {git_clone:true};
  }
});

test('recent clones only reuse the address, never a private cache or another machine’s files', () => {
  const peer = 'a'.repeat(64);
  const url = 'https://git.example/org/service.git';
  const rows = [
    {repository:'/cache/1', clone_url:url, record_updated_ms:42},
    {repository:'/cache/2', clone_url:url, record_updated_ms:21},
    {repository:'/cache/3', clone_url:'https://token@git.example/exposed'},
    {repository:'/cache/4', clone_url:url, task_id:peer+'~task-one'},
    {repository:'/cache/5', clone_url:'file:///private/project', task_id:peer+'~task-two'},
    {repository:'/other', clone_url:'ssh://git@server/team/archived', archived_at:'yesterday'},
    {repository:'/server', clone_url:'ssh://git@server/team/project', remote_placement:'pool'},
  ];
  assert.deepEqual(Array.from(recentProjects(rows,'','')), [url]);
  assert.deepEqual(Array.from(recentProjects(rows,peer,'SERVICE')), [url]);
  assert.deepEqual(Array.from(recentProjects(rows,'','cache')), []);
});
