'use strict';

const fs = require('node:fs');
const test = require('node:test');
const assert = require('node:assert/strict');
const vm = require('node:vm');
const scope = vm.createContext({ URLSearchParams, t: key => key });
const ids = vm.runInContext(fs.readFileSync(__dirname + '/console_targets.js', 'utf8') + '\nagentIDs', scope);
const left = 'a'.repeat(64), right = 'b'.repeat(64);
const task = 'task-123', thread = 'local/operator/task-123';
const path = '/coder/v1/tasks/' + task;
const base = '/coder/v1/targets/' + left + '/api';
const scoped = (host, id) => host + '~' + id;

test('equal task IDs on two hosts stay isolated, including historical files, branches and briefs', () => {
  const prompt = 'Use an actual path /' + task + ', not ' + thread;
  const local = {
    task_id:task, thread_id:thread, branch_source_task_id:'task-parent',
    branch_snapshots:[{thread, boundary_entry:'entry-1', checkpoint:'abc'}],
    operator_messages:[{thread, task, operator_prompt:prompt}],
    workspace:'/' + task,
  };
  const cloud = ids.project(left, path, local);
  const other = ids.project(right, path, local);
  assert.equal(ids.project('', path, local), local);
  assert.notEqual(other.task_id, cloud.task_id);
  assert.notEqual(other.thread_id, cloud.thread_id);
  assert.equal(cloud.branch_source_task_id, scoped(left, 'task-parent'));
  assert.equal(cloud.branch_snapshots[0].thread, cloud.thread_id);
  assert.equal(cloud.branch_snapshots[0].boundary_entry, 'entry-1');
  assert.equal(cloud.operator_messages[0].thread, cloud.thread_id);
  assert.equal(cloud.operator_messages[0].task, cloud.task_id);
  assert.equal(cloud.operator_messages[0].operator_prompt, prompt);
  assert.equal(cloud.workspace, local.workspace);
  assert.equal(local.operator_messages[0].task, task);
  const rows = ids.project(left, '/coder/v1/tasks', {tasks:[local]}).tasks;
  assert.equal(rows[0].task_id, cloud.task_id);
  assert.equal(ids.project(left, path+'/revise', {task_id:task,thread}).thread, cloud.thread_id);
  assert.throws(() => ids.project(left, '/coder/v1/tasks', {tasks:[{task_id:other.task_id}]}));
});

test('route the complete user flow only to the pinned host, never a host in a file name', () => {
  const key = scoped(left, task);
  for (const suffix of ['', '/bundle?turn=entry', '/artifacts/patch.diff', '/files/a%2Fb.csv?turn=old',
    '/files/'+right+'~notes', '/revise/receipt','/write-preview','/question?stream=1']) {
    const route = ids.route('/coder/v1/tasks/'+key+suffix);
    assert.equal(route.target,left);
    assert.equal(route.path,base+path+suffix);
    assert.equal(ids.route(path+suffix).path,path+suffix);
  }
  for (const suffix of ['/resume', '/entries/stream?from=8', '/reconcile', '/runs/run-1']) {
    const url = '/v1/threads/'+encodeURIComponent(scoped(left,thread))+suffix;
    assert.equal(ids.route(url).path,base+'/v1/threads/'+encodeURIComponent(thread)+suffix);
  }
  for (const url of ['/coder/v1/uploads','/coder/v1/tasks/intake','/coder/v1/tasks/intake/receipt','/coder/v1/projects/inspect']) {
    assert.equal(ids.route(url, left).path, base+url);
  }
  const stream = '/coder/v1/tasks/' + key + '/reply-stream?thread_id=';
  assert.equal(ids.route(stream+encodeURIComponent(scoped(left,thread))).path,
    base+path+'/reply-stream?thread_id='+encodeURIComponent(thread));
  assert.throws(()=>ids.route(stream+encodeURIComponent(scoped(right, thread))));
  assert.throws(()=>ids.route(path, '127.0.0.1:8787'));
  assert.throws(()=>ids.route('/coder/v1/tasks/'+key,right));
  assert.throws(()=>ids.original(right,scoped(left,thread)));
});

test('model logs belong to the exact cloud host and thread, without rewriting request or response text', () => {
  const logs = '/coder/v1/tasks/' + scoped(left,task) + '/logs';
  const query = host => '?thread_id=' + encodeURIComponent(scoped(host,thread)) + '&call_id=attempt';
  assert.equal(ids.route(logs+query(left)).path, base+path+'/logs?thread_id='+encodeURIComponent(thread)+'&call_id=attempt');
  assert.equal(ids.route(logs+query(left)+'&view=final').path,
    base+path+'/logs?thread_id='+encodeURIComponent(thread)+'&call_id=attempt&view=final');
  assert.throws(() => ids.route(logs+query(right)));
  assert.equal(ids.route(logs+'/clear').path, base+path+'/logs/clear');
  assert.equal(ids.original(left,scoped(left,thread)), thread);
  const body = {request:JSON.stringify({thread,task}),response:'data: '+task};
  assert.equal(ids.project(left,logs+query(left),body),body);
});

test('a copied file links only the two paired endpoints, even with identical task IDs', () => {
  scope.agentHosts = { location: id => ids.identity(id) || 'local' };
  scope.taskLabel = row => row.task_id;
  const links = vm.runInContext(fs.readFileSync(__dirname + '/console_handoff.js', 'utf8') + '\nfileHandoffLinks', scope);
  const here = 'c'.repeat(64);
  const origin = { service_id:here, task_id:task, turn:'v1', name:'one.csv', size:9, sha256:'f'.repeat(64) };
  const local = { task_id:task };
  const child = { task_id:scoped(left,task), file_origin:origin };
  const back = { task_id:'task-456', file_origin:{ ...origin, service_id:left } };
  const namesake = { task_id:scoped(right,task) };
  const list = [local, child, back, namesake];
  const summary = (row, items=list, id=here) => Array.from(links(row,items,id), l => [l.id,l.original]);
  assert.deepEqual(summary(local), [[child.task_id,false]]);
  assert.deepEqual(summary(child), [[task,true],[back.task_id,false]]);
  assert.deepEqual(summary(back), [[child.task_id,true]]);
  assert.deepEqual(summary(namesake), []);
  assert.deepEqual(summary(back,[local,back,namesake]), []);
  assert.deepEqual(summary(child,list,''), []);
  for (const changes of [{ service_id:right }, { task_id:'task-123/path' }, { size:0 }, { sha256:'' }, { name:'../one.csv' }, { turn:null }]) {
    const bad = { ...child, file_origin:{ ...origin, ...changes } };
    assert.deepEqual(summary(bad,[local,namesake]), []);
    assert.deepEqual(summary(local,[bad]), []);
  }
});
