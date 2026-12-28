'use strict';

const fs = require('node:fs');
const test = require('node:test');
const assert = require('node:assert/strict');
const vm = require('node:vm');

const scope = vm.createContext({
  t: (key, params) => key.replace(/\{(\w+)\}/g, (_,name) => params?.[name]),
  transcriptMessage: e => e.type === 'message' ? e.data : e.type === 'injected' ? e.data.message : null,
  toolOutcomeState: block => ({status:block.source ? 'skipped' : block.is_error ? 'denied' : 'done'}),
  approvalPrompt: prompt => !!prompt?.tool && Array.isArray(prompt.allowed),
});
const { sessionLogEvents, logCallBodies, logInputSections, logReadingGroups, indentedLogJSON, logOutputTool, logResultHint, logCommand } = vm.runInContext(
  fs.readFileSync(__dirname + '/console_log_content.js', 'utf8') + '\n({sessionLogEvents, logCallBodies, logInputSections, logReadingGroups, indentedLogJSON, logOutputTool, logResultHint, logCommand})', scope);

test('log views use only the assembled public output, including on older paired services', () => {
  const request = '{"stream":true,"input":"show data:"}';
  const response = 'data: {"choices":[{"delta":{"content":"partial"}}]}\n\ndata: [DONE]\n';
  for (const final of ['你好，**世界**\n', 'bash {"command":"pwd"}', 'data: literal answer', '[redacted]']) {
    for (const data of [{request,final}, {request,response,final}]) {
      assert.deepEqual({...logCallBodies(data)}, {request,final});
    }
  }
  for (const final of [undefined, null, '', 123, {}]) {
    assert.deepEqual({...logCallBodies({request,response,final})}, {request,final:''});
  }
  assert.throws(() => logCallBodies({response}));
});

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

test('request summaries pair only adjacent matching tool IDs and distinguish requested and returned content', () => {
  const call = id => ({role:'assistant',content:'Let me check.',reasoning_content:'[redacted]',
    tool_calls:[{id,function:{name:'bash',arguments:'{"command":"ls -1"}'}}]});
  const result = id => ({role:'tool',tool_call_id:id,content:'demo.csv\n[exit code: 0]'});
  const raw = JSON.stringify({messages:[call('one'),result('one'),call('two'),result('other'),call(),result(),
    call('[redacted]'),result('[redacted]'),call('three'),{role:'user',content:'wait'},result('three')]});
  const parts = logInputSections(raw);
  const groups = logReadingGroups(parts);
  assert.equal(groups.length, 10);
  assert.equal(groups[0].tool, 'bash');
  assert.equal(groups[0].preview, 'ls -1');
  assert.equal(groups[0].lead, 'Let me check.');
  assert.equal(JSON.parse(groups[0].content).command, 'ls -1');
  assert.equal(groups[0].result.content, 'demo.csv\n[exit code: 0]');
  assert.equal(groups.filter(g => g.result).length, 1);
  assert.equal(groups.at(-1).kind, 'result');
  assert.equal(parts[0].result, undefined);
  assert.equal(logResultHint('some text\n[exit code: 1]').text, 'exit 1');
  assert.equal(logResultHint('output only'), null);
  assert.equal(logResultHint('tool call denied by policy: web_fetch').text, 'Policy blocked');
  assert.equal(logResultHint('This action did not run.').text, 'Not run');
});

test('Responses, Anthropic and Gemini keep tool results separate from the last human message', () => {
  const samples = [
    {input:[
      {role:'user',content:[{type:'input_text',text:'inspect'}]},
      {type:'function_call',name:'read',call_id:'one',arguments:'{"path":"r.md"}'},
      {type:'function_call_output',call_id:'one',output:'ok'},
    ]},
    {messages:[
      {role:'user',content:'inspect'},
      {role:'assistant',content:[{type:'tool_use',name:'read',id:'one',input:{path:'r.md'}}]},
      {role:'user',content:[{type:'tool_result',tool_use_id:'one',content:[{type:'text',text:'ok'}]}]},
    ]},
    {contents:[
      {role:'user',parts:[{text:'inspect'}]},
      {role:'model',parts:[{functionCall:{name:'read',id:'one',args:{path:'r.md'}}}]},
      {role:'user',parts:[{functionResponse:{name:'read',id:'one',response:'ok'}}]},
    ]},
  ];
  for (const sample of samples) {
    const groups = logReadingGroups(logInputSections(JSON.stringify(sample)));
    assert.equal(groups.length,2);
    assert.equal(groups[0].kind,'user');
    assert.equal(groups[0].content,'inspect');
    assert.equal(groups[0].show,true);
    assert.equal(groups[1].tool,'read');
    assert.equal(groups[1].preview,'r.md');
    assert.equal(groups[1].result.content,'ok');
  }
  const parallel = logInputSections(JSON.stringify({messages:[{role:'assistant',tool_calls:[
    {function:{name:'read',arguments:'{"file":"first"}'}}, {function:{name:'read',arguments:'{"file":"second"}'}},
  ]}]}));
  assert.equal(JSON.parse(parallel[0].text).tool_calls.length, 2);
  assert.equal(logInputSections(JSON.stringify({input:'single message'}))[0].text,'single message');
  assert.equal(logInputSections(JSON.stringify({messages:Array(501).fill({role:'user',content:'a'})})).length,0);
});

test('indentation preserves exact JSON tokens and refuses malformed, streaming and excessive inputs', () => {
  const original = '{"id":99999999999999999999999,"id":4.0e-7,"value":"\\u003c \\"} , : [", "items":[[],{},true,false,null,-0]}';
  const formatted = indentedLogJSON(original);
  assert.deepEqual(JSON.parse(formatted), JSON.parse(original));
  assert.match(formatted,/99999999999999999999999/);
  assert.match(formatted,/4\.0e-7/);
  assert.ok(formatted.includes('\\u003c \\"} , : ['));
  assert.equal(formatted.match(/"id"/g).length, 2);
  assert.ok(formatted.includes('\n  "items": [\n    []'));
  assert.match(formatted,/-0/);
  for (const text of ['data: {"ok":true}\n','null','{','[redacted]','['.repeat(80)+']'.repeat(80),'['+' '.repeat(600000)+']']) {
    assert.equal(indentedLogJSON(text),'');
  }
});

test('saved output is split only for a confirmed tool and complete arguments, never free text', () => {
  const text = 'Inspecting.\nbash {"command":"pwd"}';
  assert.equal(logOutputTool('bash',text).lead,'Inspecting.');
  assert.equal(JSON.parse(logOutputTool('bash',text).content).command,'pwd');
  assert.equal(logOutputTool('bash','bash {"command":"pwd"}').lead,'');
  for (const [tool,body] of [['',text],['read',text],['bash',text+' after'],['bash','bash {} trailing'],['bash','bash [1]']]) {
    assert.equal(logOutputTool(tool,body), null);
  }
});

test('event copy and presentation exclude unexecuted inputs for rejected or synthetic results', () => {
  const events = sessionLogEvents([{id:'one',type:'message',data:{role:'user',content:[
    {type:'tool_result',source:'deep.approval.respond',input:{command:'must not appear'},content:[{type:'text',text:'operator reply'}]},
    {type:'tool_result',is_error:true,input:{command:'must not appear'},content:[{type:'text',text:'tool call denied by policy: bash'}]},
    {type:'tool_result',input:{command:'actual edit'},content:[{type:'text',text:'result'}]},
  ]}}],new Map());
  assert.equal(events[0].blocks.length,2);
  assert.equal(events[0].blocks[0].label,'Executed input');
  assert.match(events[0].blocks[0].text,/actual edit/);
  assert.doesNotMatch(JSON.stringify(events),/must not appear/);
  assert.equal(events[1].notice, 'Not run');
  assert.equal(events[2].notice, 'Not run');
});

test('parallel tool calls match only a complete, unambiguous batch in provider order', () => {
  const request = (a,b) => ({role:'assistant', content:'Checking both.', tool_calls:[a,b].map((id,i) =>
    ({id, function:{name:'web_fetch', arguments:JSON.stringify({query:'sample '+i})}}))});
  const result = id => ({role:'tool', tool_call_id:id, content:'tool call denied by policy: web_fetch'});
  const read = messages => logReadingGroups(logInputSections(JSON.stringify({messages})));
  const groups = read([request('a','b'),result('a'),result('b')]);
  assert.equal(groups.length, 2);
  assert.equal(groups[0].lead,'Checking both.');
  assert.equal(groups[1].lead,'');
  assert.equal(groups[0].preview,'sample 0');
  assert.equal(groups[1].preview,'sample 1');
  assert.equal(groups[0].result.resultID, 'a');
  assert.equal(groups[1].result.resultID, 'b');
  for (const batch of [
    [request('a','b'), result('b'), result('a')],
    [request('a','b'), result('a')],
    [request('a','a'), result('a'), result('a')],
    [request('a','b'), result('a'), result('c')],
  ]) {
    const flat = read(batch);
    assert.equal(flat.length,batch.length+1);
    assert.equal(flat.some(g=>g.result),false);
  }
});

test('structured arguments avoid reparsing a string and retain large numeric tokens', () => {
  const part = args => logInputSections(JSON.stringify({messages:[{
    role:'assistant',tool_calls:[{function:{name:'lookup', arguments:args}}],
  }]}))[0];
  assert.equal(part('"001234"').content,'001234');
  assert.equal(part('"1.0"').content,'1.0');
  const large = '{"id":9876543210123456789}';
  assert.match(part(large).content, /9876543210123456789/);
  assert.match(logOutputTool('lookup', 'lookup ' + large).content, /9876543210123456789/);
});

test('a matching event supplies only the requested arguments unless an executed input was saved', () => {
  const request = (id,cmd) => ({type:'tool_use', tool_call_id:id, tool_name:'bash', input:{command:cmd}});
  const result = (id,input,tool='bash') => ({type:'tool_result',tool_call_id:id,tool_name:tool,input,
    content:[{type:'text',text:'[exit code: 0]'}]});
  const entries = [
    {id:'a',type:'message',data:{role:'assistant',content:[request('a','pwd'),request('b','bad'),request('c','other')]}},
    {id:'b',type:'message',data:{role:'user',content:[result('b',{command:'edited'}),result('a'),result('c',null,'read_file'),result('a')]}},
  ];
  const rows = sessionLogEvents(entries,new Map());
  assert.equal(rows[0].blocks.length,1);
  assert.equal(rows[1].blocks.length,1);
  assert.equal(rows[2].tool,'bash');
  assert.equal(rows[2].blocks[0].label,'Tool request');
  assert.match(rows[2].body,/pwd/);
  assert.equal(rows[3].blocks[0].label,'Executed input');
  assert.match(rows[3].body,/edited/);
  assert.doesNotMatch(rows[3].body,/bad/);
});

test('command reading only unwraps an unambiguous single argument', () => {
  assert.equal(logCommand('bash', '{"command":"echo \\"hello\\" \\u003e sample"}'),'echo "hello" > sample');
  assert.equal(logCommand('bash', '{"command":"ls","dir":"/work"}'),'');
  assert.equal(logCommand('bash', '{"command":"first","command":"second"}'),'');
  assert.equal(logCommand('other', '{"command":"ls"}'),'');
  assert.equal(logCommand('bash', '{"command":"unfinished'),'');
});
