'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = fs.readFileSync(__dirname + '/console_receipts.js', 'utf8');
const project = vm.runInNewContext(source + '\nprojectDecisionState;', {});
const approval = { key: 'tool/1', prompt: { tool: 'bash' } };
const other = { key: 'agent/turn-limit/2', prompt: { max_turns: 20 } };
const paused = { status: 'paused', pending: [approval] };

test('queued decisions remove only matching waits and cancellation restores the original action', () => {
  const accepted = { ...paused, submitted_answers: [approval.key, approval.key, 'elsewhere'] };
  const display = project(accepted);
  assert.equal(display.status, 'queued');
  assert.equal(display.submittedCount, 1);
  assert.deepEqual(display.pending, []);
  assert.equal(accepted.status, 'paused');
  assert.deepEqual(accepted.pending, [approval]);
  const cancelled = { ...paused, submitted_answers: [] };
  assert.equal(project(cancelled), cancelled);
  assert.equal(project({ ...accepted, status: 'running' }).status, 'running');
});

test('another wait, unknown effects and unrelated keys never disappear with a submitted answer', () => {
  const unknown = { key: approval.key, unknown: true, effect: { call_id: 'call-1' } };
  const first = project({ ...paused, pending: [approval, other], submitted_answers: [approval.key] });
  assert.equal(first.status, 'paused');
  assert.deepEqual(first.pending, [other]);
  const audit = { status: 'outcome_unknown', pending: [approval, unknown], submitted_answers: [approval.key] };
  assert.deepEqual(project(audit).pending, [unknown]);
  assert.equal(project(audit).status, 'outcome_unknown');
  const unmatched = { ...paused, submitted_answers: [other.key] };
  assert.equal(project(unmatched), unmatched);
});

test('an unavailable lookup suppresses resubmission without inferring acceptance or hiding audits', () => {
  const unavailable = { ...paused, submitted_answers_unavailable: true };
  const display = project(unavailable);
  assert.equal(display.answerLookupFailed, true);
  assert.equal(display.submittedCount, 0);
  assert.equal(display.status, 'unavailable');
  assert.deepEqual(display.pending, []);
  const unknown = { key: 'effect/1', unknown: true };
  const mixed = project({ ...unavailable, status: 'outcome_unknown', pending: [approval, unknown] });
  assert.equal(mixed.status, 'outcome_unknown');
  assert.deepEqual(mixed.pending, [unknown]);
});

test('older services, unsupported queues and missing thread logs keep their existing projection', () => {
  for (const thread of [undefined, paused, { ...paused, submitted_answers: 'bad' }, { status: 'queued', pending: [] }]) {
    assert.equal(project(thread), thread);
  }
});
