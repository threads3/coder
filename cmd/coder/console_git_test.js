'use strict';

const fs = require('node:fs');
const test = require('node:test');
const assert = require('node:assert/strict');
const vm = require('node:vm');
const scope = vm.createContext({});
const {gitProjectParent, gitReviewLines} = vm.runInContext(
  fs.readFileSync(__dirname + '/console_git.js', 'utf8') + '\n({gitProjectParent, gitReviewLines})',scope);

test('only the original computer links a project and its receiving task', () => {
  const local = 'a'.repeat(64), host = 'b'.repeat(64);
  const project = {key:'0'.repeat(32),service_id:local,sha256:'c'.repeat(64)};
  const parent = (changes={}, id=host+'~task-abcd', origin=local) =>
    gitProjectParent({task_id:id,project_origin:{...project, ...changes}}, origin);
  assert.equal(parent(), ''); // No source task for an editor checkout.
  assert.equal(parent({task_id:'task-abcd',turn:'first'}),'task-abcd');
  assert.equal(parent({task_id:'task-abcd'}),null);
  assert.equal(parent({turn:'first'}),null);
  assert.equal(parent({service_id:host}),null);
  assert.equal(parent({key:'fake'}),null);
  assert.equal(parent({sha256:''}),null);
  assert.equal(parent({},'task-abcd'),null);
  assert.equal(parent({},local+'~task-abcd'),null);
  assert.equal(parent({task_id:host+'~task-abcd',turn:'first'}),null);
});

test('line numbers reset at hunk boundaries and never hide patch-like source text', () => {
  const decorate = gitReviewLines();
  const row = line => {
    const result = {dataset:{},classList:new Set()};
    decorate(result,line);
    return [result.dataset.lines,result.classList.has('git-meta-line')];
  };
  for (const line of ['index abc..def','--- a/old','+++ b/new']) assert.deepEqual(row(line),[undefined,true]);
  for (const line of ['new mode 100755','old mode 100644','Binary files a/x and b/x differ']) {
    assert.deepEqual(row(line),[undefined,false]);
  }
  assert.deepEqual(row('@@ -1,2 +9,2 @@'),[undefined,false]);
  assert.deepEqual(row(' context'),['   1    9',false]);
  assert.deepEqual(row('--- removed'),['   2     ',false]);
  assert.deepEqual(row('+++ added'),['       10',false]);
  assert.deepEqual(row('\\ No newline at end of file'),[undefined,false]);
  row('@@ -45 +51 @@ function name');
  assert.deepEqual(row(' same'),['  45   51',false]);
});
