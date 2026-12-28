'use strict';

// This is an independent view of saved, public conversation events. Never
// synthesize a missing exchange from these entries, expose private blocks,
// or render an entire durable step (which can contain internal state).
function sessionLogEvents(branch, prompts) {
  const rows = [], approvals = new Map(), requests = new Map();
  const json = value => JSON.stringify(value, null, 2);
  for (const entry of branch) {
    let position = 0;
    const add = (title, icon, body, details = {}) => {
      if (body) rows.push({ id:entry.id + '/' + position++, time:entry.time, title, icon, body, ...details });
    };
    const data = entry.data || {};
    if (entry.type === 'await' && approvalPrompt(data.prompt)) {
      approvals.set(data.key, data.prompt.tool);
      add(t('Approval requested'), 'shield', data.prompt.tool);
    }
    if (entry.type === 'resume' && approvals.has(data.key)) {
      const decision = data.value?.decision || data.value?.type;
      const labels = new Map([
        ['approve', t('Approved')], ['reject', t('Declined')], ['edit', t('Approved with edits')],
        ['respond', t('Replied without running')], ['approve-session', t('Allowed for this task')],
      ]);
      add(t('Approval decision'), 'shield', [approvals.get(data.key), labels.get(decision)].filter(Boolean).join(' · '));
      approvals.delete(data.key);
    }
    const msg = transcriptMessage(entry);
    if (!['assistant','user'].includes(msg?.role) || !Array.isArray(msg.content)) continue;
    const prompt = prompts.get(entry.id);
    const assistant = msg.role === 'assistant';
    const title = assistant ? t('Saved reply') : entry.type === 'injected' || prompt?.text === null ? t('Task input') : t('You');
    let usedPrompt = false;
    for (const block of msg.content) {
      if (block?.type === 'text') {
        const operator = !assistant && typeof prompt?.text === 'string';
        if (!operator || !usedPrompt) add(title, assistant ? 'output' : 'input', operator ? prompt.text : block.text);
        usedPrompt = true;
      } else if (block?.type === 'tool_use') {
        const args = json(block.input);
        const id = block.tool_call_id;
        if (typeof id === 'string' && id.trim() && id !== '[redacted]') {
          requests.set(id, requests.has(id) ? null : {tool:block.tool_name, args});
        }
        add(t('Tool request'), 'terminal', [block.tool_name, args].filter(Boolean).join('\n'), {
          preview:[block.tool_name, logToolPreview(block.input)].filter(Boolean).join(' · '),
          blocks:args ? [{label:[block.tool_name, t('Tool arguments')].filter(Boolean).join(' · '), text:args, tool:block.tool_name}] : [],
        });
      } else if (block?.type === 'tool_result') {
        const request = requests.get(block.tool_call_id);
        requests.delete(block.tool_call_id);
        const linked = request && (!block.tool_name || request.tool === block.tool_name);
        const tool = block.tool_name || (linked && request.tool);
        const result = Array.isArray(block.content) ? block.content.filter(item => item?.type === 'text').map(item => item.text).join('\n') : '';
        // The approved input can differ from the model's original request.
        // A policy block has no executed input.
        const outcome = toolOutcomeState(block);
        const skipped = ['deferred','rejected','denied','skipped'].includes(outcome.status);
        const blocks = [];
        if (!skipped && !block.source && block.input && typeof block.input === 'object') {
          blocks.push({ label:t('Executed input'), text:json(block.input), tool });
        } else if (!skipped && !block.source && linked && request.args) {
          // Older and unedited results may only point to a proposal. Never
          // relabel a proposed command as recorded execution parameters.
          blocks.push({ label:t('Tool request'), text:request.args, tool });
        }
        const context = blocks.length ? blocks[0].label + '\n' + blocks[0].text + '\n\n' : '';
        const response = result || block.source || t('No text output');
        blocks.push({label:t('Tool result'), text:response});
        const notice = skipped ? t('Not run') : outcome.exitMatch ? t('exit {code}',{code:outcome.exitMatch[1]}) : '';
        const warning = skipped || outcome.status === 'error' || outcome.status === 'warning';
        add(t('Tool result'), warning ? 'warning' : 'terminal', context + response, {
          blocks, notice, tool, preview:[tool, notice || logPreview(response)].filter(Boolean).join(' · '),
        });
      }
    }
  }
  return rows.reverse();
}

// A paired service may ignore view=final and also send its wire response.
// Never use that stream as a fallback, even when a call was interrupted.
function logCallBodies(data) {
  if (typeof data?.request !== 'string') throw new Error('Invalid model log');
  return { request:data.request, final:typeof data.final === 'string' ? data.final : '' };
}

// These summaries are reading aids only. Keep the captured strings separate
// from every projection, including formatted JSON and decoded tool arguments.
function logText(value) {
  return typeof value === 'string' ? value : JSON.stringify(value, null, 2);
}

function logPreview(value) {
  return typeof value === 'string' ? value.slice(0, 240).replace(/\s+/g, ' ').trim() : '';
}

function logArguments(value) {
  if (typeof value === 'string') {
    try { return JSON.parse(value); } catch (_) { /* Show an incomplete argument literally. */ }
  }
  return value;
}

function logToolPreview(args) {
  const target = [args?.command, args?.path, args?.file_path, args?.url, args?.query].find(x => typeof x === 'string');
  return logPreview(target || logText(args));
}

// Project recognizable messages into reading blocks. Keep mixed media and
// unrecognized provider data intact in the structured fallback.
function logMessagePart(msg, label) {
  const blocks = msg?.content ?? msg?.parts;
  const text = typeof blocks === 'string' ? blocks : Array.isArray(blocks)
    ? blocks.filter(b => typeof b?.text === 'string').map(b => b.text).join('\n') : '';
  const part = { label, kind:'message', text:logText(msg), preview:logPreview(text) };
  const invoke = (tool, id, args, input = logArguments(args)) => {
    const formatted = typeof args === 'string' && typeof input === 'object' && indentedLogJSON(args);
    return { ...part, label:t('Tool request'), kind:'tool', tool, requestID:id,
      lead:text, content:formatted || logText(input), preview:logToolPreview(input) };
  };
  const result = (tool, id, value) => {
    const content = logText(value);
    return { ...part, label:t('Tool result'), kind:'result', tool, resultID:id, content, preview:logPreview(content) };
  };
  if (msg?.type === 'function_call') return invoke(msg.name, msg.call_id, msg.arguments);
  if (msg?.type === 'function_call_output') return result('', msg.call_id, msg.output);
  if (Array.isArray(msg?.tool_calls) && msg.tool_calls.length) {
    const calls = msg.tool_calls.map(call => {
      if (typeof call?.function?.arguments !== 'string') return call;
      return { ...call, function:{...call.function, arguments:logArguments(call.function.arguments)} };
    });
    part.text = logText({...msg, tool_calls:calls});
    if (calls.length <= 50 && calls.every(call => typeof call?.function?.name === 'string' && call.function.name && call.function.arguments != null)) {
      const requests = calls.map((call, i) =>
        invoke(call.function.name, call.id, msg.tool_calls[i].function.arguments, call.function.arguments));
      if (requests.length === 1) return requests[0];
      // The preamble belongs to the assistant turn, not to each parallel call.
      for (const request of requests.slice(1)) request.lead = '';
      part.parallel = requests;
    }
    return { ...part, kind:'tool', label:t('Tool request'), preview:calls.map(c => c?.function?.name).filter(Boolean).join(', ') };
  }
  if (Array.isArray(blocks)) {
    const other = blocks.filter(b => typeof b?.text !== 'string');
    if (other.length === 1) {
      const b = other[0];
      if (b?.type === 'tool_use') return invoke(b.name, b.id, b.input);
      if (b?.functionCall) return invoke(b.functionCall.name, b.functionCall.id, b.functionCall.args);
      if (b?.type === 'tool_result' && blocks.length === 1) {
        const value = Array.isArray(b.content) && b.content.every(c => c?.type === 'text')
          ? b.content.map(c => c.text).join('\n') : b.content;
        return result('', b.tool_use_id, value);
      }
      if (b?.functionResponse && blocks.length === 1) {
        return result(b.functionResponse.name, b.functionResponse.id, b.functionResponse.response);
      }
    }
    if (other.length) return part;
  }
  if (msg?.role === 'tool') return result(msg.name, msg.tool_call_id, text || blocks);
  if (msg?.role === 'system' || msg?.role === 'developer') part.kind = 'system';
  if (msg?.role === 'user') part.kind = 'user';
  if (text) part.content = text;
  if (text && Object.keys(msg).every(k => ['role','content'].includes(k))) part.text = text;
  return part;
}

function logInputSections(raw) {
  try {
    const payload = JSON.parse(raw);
    if (!payload || Array.isArray(payload) || typeof payload !== 'object') return [];
    const parts = [];
    const names = new Map([
      ['system', t('System instructions')], ['developer', t('Developer instructions')], ['user', t('User input')],
      ['model', t('Model reply')], ['assistant', t('Model reply')], ['tool', t('Tool result')],
    ]);
    for (const key of ['system', 'instructions', 'systemInstruction']) {
      if (!(key in payload)) continue;
      const value = payload[key];
      const blocks = Array.isArray(value) ? value : value?.parts;
      const content = Array.isArray(blocks) && blocks.every(b => typeof b?.text === 'string')
        ? blocks.map(b => b.text).join('\n') : logText(value);
      parts.push({ label:t('System instructions'), kind:'system', text:logText(value), content, show:false });
      delete payload[key];
    }
    for (const key of ['messages', 'input', 'contents']) {
      const messages = payload[key];
      if (key === 'input' && typeof messages === 'string') {
        parts.push({ label:t('User input'), kind:'user', text:messages, show:true });
      } else if (Array.isArray(messages)) {
        // A very long or degenerate document must not produce an unbounded DOM.
        if (messages.length > 500) return [];
        const group = messages.map(msg => {
          const role = typeof msg?.role === 'string' ? msg.role : key;
          return logMessagePart(msg, names.get(role) || role);
        });
        const latest = group.findLastIndex(p => p.kind === 'user');
        group.forEach((p, i) => {
          p.show = i === latest || i >= group.length - 2 && p.kind !== 'system';
          parts.push(p);
        });
      } else continue;
      delete payload[key];
    }
    if (Array.isArray(payload.tools)) {
      const preview = payload.tools.slice(0, 10).map(def => def?.function?.name || def?.name).filter(Boolean).join(', ');
      parts.push({ label:t('Tool definitions ({count})', {count:payload.tools.length}), kind:'settings',
        text:logText(payload.tools), preview, show:false });
      delete payload.tools;
    }
    if (Object.keys(payload).length) {
      parts.push({ label:t('Request parameters'), kind:'settings', text:logText(payload),
        preview:Object.keys(payload).slice(0,10).join(', '), show:parts.length === 0 });
    }
    return parts;
  } catch (_) { return []; }
}

// Pair adjacent requests and results only when every ID and tool agrees,
// including the ordering of parallel calls. Never infer that a tool ran.
function logReadingGroups(parts) {
  const groups = [];
  for (let i = 0; i < parts.length; i++) {
    const part = parts[i];
    const requests = part.parallel || [part];
    const paired = part.kind === 'tool' && new Set(requests.map(r => r.requestID)).size === requests.length &&
      requests.every(({ requestID, tool }, j) => {
        const result = parts[i + 1 + j];
        return typeof requestID === 'string' && requestID.trim() && requestID !== '[redacted]' &&
          result?.kind === 'result' && result.resultID === requestID && (!result.tool || result.tool === tool);
      });
    if (paired) {
      for (const request of requests) {
        const result = parts[++i];
        groups.push({ ...request, result, show:part.show || result.show });
      }
    } else if (part.parallel) {
      for (const request of requests) groups.push({ ...request, show:part.show });
    } else groups.push(part);
    if (groups.length > 500) return parts;
  }
  return groups;
}

// Only format a tool response when the logged tool name and the complete
// argument object at the end of the public output agree. Never infer a tool
// or an execution result from Markdown.
function logOutputTool(tool, text) {
  if (!tool || !text) return null;
  const prefix = tool + ' ';
  const at = text.lastIndexOf('\n' + prefix) + 1;
  if (!text.startsWith(prefix, at)) return null;
  try {
    const value = text.slice(at + prefix.length);
    const args = JSON.parse(value);
    if (!args || Array.isArray(args) || typeof args !== 'object') return null;
    return { tool, lead:text.slice(0, Math.max(0, at-1)), content:indentedLogJSON(value) || value };
  } catch (_) { return null; }
}

// Add whitespace without a JSON parse/stringify round trip. Large integers,
// duplicate keys, escapes and numeric spellings must survive inspection.
const logJSONToken = /"(?:[^"\\]|\\.)*"|[^\s"{}\[\],:]+|[{}\[\],:]/g;
function indentedLogJSON(value) {
  if (!value || value.length > 512 * 1024 || !/^\s*[{[]/.test(value)) return '';
  try { JSON.parse(value); } catch (_) { return ''; }
  let text = '', indent = 0, last = '';
  for (const [token] of value.matchAll(logJSONToken)) {
    const close = token === '}' || token === ']';
    const open = last === '{' || last === '[';
    if (close) indent--;
    if ((close || open || last === ',') && !(open && close)) text += '\n' + '  '.repeat(indent);
    text += token === ':' ? ': ' : token;
    if (token === '{' || token === '[') indent++;
    if (indent > 40 || text.length > 2 * 1024 * 1024) return '';
    last = token;
  }
  return text;
}

function logCode(pre, text, budget = {remaining:2200}) {
  // Bound syntax coloring, independently of the server-side capture limit.
  // Even multi-megabyte bodies remain searchable and copyable as one string.
  if (text.length > 160000 || !budget.remaining) {
    pre.textContent = text;
    return;
  }
  const frag = document.createDocumentFragment();
  let offset = 0;
  for (const match of text.matchAll(logJSONToken)) {
    const [word] = match;
    let color = '';
    if (word.startsWith('"')) color = /^\s*:/.test(text.slice(match.index + word.length, match.index + word.length + 16)) ? 'key' : 'string';
    else if (/^(true|false|null|-?\d[\d.eE+-]*)$/.test(word)) color = 'literal';
    if (!color) continue;
    if (!budget.remaining) {
      pre.textContent = text;
      return;
    }
    budget.remaining--;
    if (offset < match.index) frag.append(text.slice(offset, match.index));
    frag.append(el('span', 'log-'+color, word));
    offset = match.index + word.length;
  }
  frag.append(text.slice(offset));
  pre.append(frag);
}

// Reuse the console's Markdown dialect. Keep links inert in logs, including
// provider data that looks like a link to a local file or service.
function logProse(text) {
  const box = el('div', 'log-readable');
  if (text.length <= 48000 && window.coderMarkdown && /(^|\n) *(?:#{1,6} |[-*>] |\d+\. |[|])|\*\*|\x60/.test(text)) {
    appendTranscriptMarkdown(box, text);
    for (const a of box.querySelectorAll('a')) a.replaceWith(...a.childNodes);
    for (const e of box.querySelectorAll('.markdown-paragraph,.markdown-heading,.markdown-list-item,.markdown-code,td,th')) {
      e.classList.add('log-search-text');
    }
    if (box.querySelector('.log-search-text')) return box;
  }
  box.classList.add('log-plain', 'log-search-text');
  box.textContent = text;
  return box;
}

function logPartBlock(text, label, code = false, budget) {
  const wrap = el('div', 'log-block');
  const bar = el('div', 'log-block-head');
  const copy = copyButton(() => text, t('Copy {part}', {part:label}), t('Copy'), true);
  bar.append(el('span', '', label), copy);
  const pre = el('pre', 'log-section-text log-search-text');
  if (code) {
    pre.classList.add('log-code');
    if (/^\s*[{[]/.test(text)) logCode(pre, text, budget);
    else pre.textContent = text;
  } else pre.textContent = text;
  wrap.append(bar, pre);
  return wrap;
}

// When the entire argument is a single command, let people read and copy
// the command directly. Keep all fields for commands with additional options.
function logCommand(tool, text) {
  if (tool !== 'bash' || !text || text.length > 64000 ||
      !/^\s*\{\s*"command"\s*:\s*"(?:[^"\\]|\\.)*"\s*\}\s*$/.test(text)) return '';
  try { return JSON.parse(text).command; } catch (_) { return ''; }
}

// Report only explicit markers in the returned text. The session event,
// not a provider echo, is the place to verify actual execution.
function logResultHint(value) {
  if (!value) return null;
  const text = value.trim();
  if (/^tool call denied by policy\b/.test(text)) return { text:t('Policy blocked'), warning:true };
  if (/^(tool call rejected\b|This action did not run\.)/.test(text)) return { text:t('Not run'), warning:true };
  const exit = text.match(/\[exit code: (-?\d+)\]$/);
  return exit && { text:t('exit {code}', {code:exit[1]}), warning:exit[1] !== '0' };
}

function logGroup(part, budget) {
  const group = el('details', 'log-group');
  const kind = part.kind;
  group.dataset.kind = kind;
  group.open = part.show;
  const heading = el('summary');
  const icon = el('span', 'log-icon');
  icon.append(workIcon(({system:'file', user:'input', tool:'terminal', result:'output', settings:'code'})[kind] || 'output'));
  const title = part.result ? t('Tool exchange') : part.label;
  heading.append(icon, el('strong', '', title));
  if (typeof part.tool === 'string' && part.tool) heading.append(el('code', 'log-tool-name log-search-text', part.tool));
  const preview = part.preview || logPreview(part.content || part.text);
  heading.append(el('span', 'log-summary', preview));
  const hint = logResultHint(part.result?.content || (kind === 'result' && part.content));
  if (hint) {
    const outcome = el('span', 'log-hint', hint.text);
    if (hint.warning) {
      outcome.classList.add('log-caution');
      icon.classList.add('log-caution');
    }
    heading.append(outcome);
  }
  heading.append(workIcon('next'));
  group.append(heading);
  const body = el('div', 'log-group-body');
  if (part.lead) body.append(el('div', 'log-lead log-search-text', part.lead));
  const code = ['tool','result','settings'].includes(kind) || !part.content && /^\s*[{[]/.test(part.text);
  const command = kind === 'tool' && logCommand(part.tool, part.content);
  const label = command ? t('Command text') : kind === 'tool' ? t('Tool arguments') : part.label;
  body.append(logPartBlock(command || part.content || part.text, label, code, budget));
  if (part.result) body.append(logPartBlock(part.result.content || part.result.text, part.result.label, true, budget));
  group.append(body);
  return group;
}

// Match across inline markup or syntax tokens in the same logical block.
// Store offsets, never thousands of spans or range objects. Only the current
// hit is marked. Unwrapping it keeps disclosure widgets and copy controls alive.
const logHighlight = 'coder-log-current';
function logMatches(root, query) {
  const blocks = [];
  let count = 0;
  if (query) {
    for (const node of root.querySelectorAll('.log-search-text')) {
      const positions = messageReader.matches(node.textContent, query);
      if (positions.length) {
        blocks.push({node, positions, start:count});
        count += positions.length;
      }
    }
  }
  function reveal(index) {
    const block = blocks.findLast(b => b.start <= index);
    if (!block) return;
    const { node, positions, start } = block;
    const group = node.closest('details');
    if (group) group.open = true;
    const from = positions[index-start], to = from + query.length;
    // Splitting a multi-megabyte text node for a mark forces a full text
    // layout per keystroke. A CSS highlight paints the exact range in place.
    const line = node.firstChild;
    if (node.childNodes.length === 1 && line?.nodeType === Node.TEXT_NODE && line.length > 64000 &&
        globalThis.CSS?.highlights && typeof Highlight === 'function') {
      const range = new Range();
      range.setStart(line, from);
      range.setEnd(line, to);
      CSS.highlights.set(logHighlight, new Highlight(range));
      const rect = range.getBoundingClientRect();
      root.scrollTop += rect.top - root.getBoundingClientRect().top - (root.clientHeight - rect.height) / 2;
      return;
    }
    const walk = document.createTreeWalker(node, NodeFilter.SHOW_TEXT);
    let offset = 0;
    const spans = [];
    for (let child = walk.nextNode(); child && offset < to; child = walk.nextNode()) {
      if (offset + child.length > from && child.length) {
        spans.push({ child, lo:Math.max(0,from-offset), hi:Math.min(child.length,to-offset) });
      }
      offset += child.length;
    }
    let current;
    for (const { child, lo, hi } of spans) {
      const mark = el('mark', '', child.data.slice(lo,hi));
      child.replaceWith(child.data.slice(0,lo), mark, child.data.slice(hi));
      current ||= mark;
    }
    current?.scrollIntoView({block:'center', inline:'nearest'});
  }
  return {count, reveal};
}
