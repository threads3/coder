'use strict';

const fs = require('node:fs');
const test = require('node:test');
const assert = require('node:assert/strict');
const vm = require('node:vm');

const scope = vm.createContext({
  t: (key, params) => key.replace('{count}', params?.count),
  transcriptMessage: e => e.type === 'message' ? e.data : e.type === 'injected' ? e.data.message : null,
  approvalPrompt: prompt => !!prompt?.tool && Array.isArray(prompt.allowed),
});
const { sessionLogEvents, logInputSections } = vm.runInContext(
  fs.readFileSync(__dirname + '/console_logs.js', 'utf8') + '\n({sessionLogEvents,logInputSections})', scope);

test('the event fallback selects public messages and paired decisions without exposing private step data', () => {
  const text = text => ({type:'text', text});
  const message = (id, role, ...content) => ({id, type:'message', data:{role, content}});
  const entries = [
    message('1','user',text('internal prefix'),text('private suffix')),
    message('2','assistant',{type:'thinking',thinking:'private'}, {type:'tool_use',tool_name:'bash',input:{command:'whoami'}}),
    {id:'3', type:'await', data:{key:'a',prompt:{tool:'bash',allowed:['approve'],internal:'private'}}},
    {id:'4', type:'resume',data:{key:'b',value:{type:'private'}}},
    {id:'5', type:'resume',data:{key:'a',value:{decision:'edit',payload:'private'}}},
    message('6','user',{type:'tool_result',input:{command:'pwd'},content:[text('/work'),{type:'image',data:'private'}]}),
    {id:'7',type:'step',data:{output:'private'}},
    message('other', 'internal', text('private message')),
    {id:'8',type:'injected',data:{message:{role:'user',content:[text('amend')]}}},
    message('9','assistant',text('done')),
  ];
  const rows = sessionLogEvents(entries, new Map([['1', {text:'original request'}]]));
  assert.deepEqual(Array.from(rows, r => r.title), [
    'Saved reply', 'Task input', 'Tool result', 'Approval decision', 'Approval requested', 'Tool request', 'You',
  ]);
  assert.equal(rows.at(-1).body, 'original request');
  assert.equal(rows[3].body, 'bash · Approved with edits');
  assert.match(rows[2].body, /pwd/);
  assert.match(rows[2].body, /\/work/);
  assert.match(rows[5].body, /whoami/);
  assert.doesNotMatch(JSON.stringify(rows), /private|internal/);
  assert.equal(new Set(rows.map(r => r.id)).size, rows.length);
});

test('model input reading groups keep system, latest user, tool arguments, results and provider parameters distinct', () => {
  const raw = JSON.stringify({
    model:'example', temperature:0.125, tools:[{name:'read'}],
    messages:[
      {role:'system', content:'instructions'},
      {role:'user', content:'old question'},
      {role:'user', content:[{type:'text',text:'<img src=x onerror=alert(1)>'}]},
      {role:'assistant', tool_calls:[{function:{name:'read',arguments:'{"file":"thing"}'}}]},
      {role:'tool', tool_call_id:'one', content:'result'},
    ],
  });
  const groups = logInputSections(raw);
  assert.deepEqual(Array.from(groups, g => g.label), [
    'System instructions','User input','User input','Tool request','Tool result','Tool definitions (1)','Request parameters',
  ]);
  assert.deepEqual(Array.from(groups, g => g.show), [false,false,true,true,true,false,false]);
  assert.equal(groups[2].text, '<img src=x onerror=alert(1)>');
  assert.equal(JSON.parse(groups[3].text).tool_calls[0].function.arguments.file, 'thing');
  assert.equal(JSON.parse(groups[4].text).tool_call_id, 'one');
  assert.equal(JSON.parse(groups[6].text).temperature, 0.125);
});

test('other provider payloads retain instructions and unrecognized data or fall back to raw text', () => {
  for (const [system, input] of [['system','messages'],['instructions','input'],['systemInstruction','contents']]) {
    const groups = logInputSections(JSON.stringify({[system]:'policy', [input]:[{role:'user', parts:[{text:'hello'}]}], vendor:{x:1}}));
    assert.equal(groups[0].text, 'policy');
    assert.match(groups[1].text, /hello/);
    assert.equal(groups[1].show, true);
    assert.equal(JSON.parse(groups[2].text).vendor.x, 1);
  }
  for (const body of ['','[redacted]','{"partial":','[]','null','data: {}']) assert.equal(logInputSections(body).length,0);
});
