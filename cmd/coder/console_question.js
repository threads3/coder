'use strict';

// Only a plain assistant reply from the active branch is eligible. Never
// silently append tool output, private thinking, attachments or a transcript.
function questionExcerpt(branch) {
  for (let i = branch.length - 1; i >= 0; i--) {
    const entry = branch[i];
    const message = entry?.type === 'message' && entry.data;
    if (message?.role !== 'assistant' || !Array.isArray(message.content)) continue;
    if (message.content.some(block => ['tool_use', 'tool_result'].includes(block?.type))) continue;
    const text = message.content.filter(block => block?.type === 'text' && typeof block.text === 'string')
      .map(block => block.text).join('\n').trim();
    if (text) return text;
  }
  return '';
}

// One paid POST, including against an older JSON-only server. Partial output
// is never a successful answer, even if the last chunk ends on a full line.
async function readQuestionAnswer(response, onText) {
  if (response.headers.get('Content-Type')?.split(';')[0].trim() !== 'application/x-ndjson') {
    return response.json();
  }
  const reader = response.body.getReader();
  const decoder = new TextDecoder('utf-8', { fatal: true });
  let pending = '', total = 0;
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) throw new Error('Question stream ended early');
      pending += decoder.decode(value, { stream: true });
      const lines = pending.split('\n');
      pending = lines.pop();
      if (pending.length > 512 * 1024) throw new Error('Question frame too large');
      for (const line of lines) {
        if (!line.trim()) continue;
        const frame = JSON.parse(line);
        if (frame?.type === 'answer') return frame.answer;
        if (frame?.type !== 'delta' || typeof frame.text !== 'string') throw new Error('Question interrupted');
        total += frame.text.length;
        if (total > 64 * 1024) throw new Error('Question preview too large');
        onText(frame.text);
      }
    }
  } finally {
    await reader.cancel().catch(() => {});
  }
}

function createSideQuestion() {
  const trigger = $('askOnly');
  const caption = trigger.querySelector('span');
  let panel;

  function clear() {
    panel?.destroy();
    panel = null;
    caption.textContent = t('Ask only');
    trigger.classList.remove('question-ready', 'question-pending');
  }

  function scope(detail) {
    return JSON.stringify([detail?.task_id, detail?.thread_id, detail?.model]);
  }

  function sync(detail) {
    const eligible = !!(detail?.task_id && detail.task_id === state.selected && detail.thread_id &&
      detail.model && !detail.remote && detail.session_backend === 'shared-sql');
    trigger.hidden = !eligible;
    if (panel && (!eligible || panel.key !== scope(detail))) clear();
  }

  trigger.addEventListener('click', () => {
    const detail = state.selectedDetail;
    sync(detail);
    if (trigger.hidden) return;
    panel ||= create(detail);
    panel.open();
  });

  function create(detail) {
    const key = scope(detail);
    const dialog = el('dialog', 'question-dialog');
    dialog.setAttribute('aria-label', t('Ask only'));
    const makeButton = (style, name, action) => {
      const b = el('button', style, name);
      b.type = 'button';
      b.addEventListener('click', action);
      return b;
    };
    let pending, lastAnswer = '';
    const head = el('div', 'question-line');
    const close = makeButton('ghost question-close', t('Close'), () => dialog.close());
    head.append(el('h2', '', t('Ask only')), close);
    const lead = el('p', 'question-help', t('Get an explanation without sending instructions to the task. No tools or files are available to this request.'));
    const field = el('label', 'question-field', t('Your question'));
    const question = el('textarea', 'question-text');
    question.rows = 3;
    question.maxLength = 4000;
    question.placeholder = t('What would you like to understand?');
    field.append(question);
    const add = el('div', 'question-sources');
    const quote = el('textarea', 'question-quote');
    quote.maxLength = 8000;
    quote.rows = 4;
    quote.setAttribute('aria-label', t('Reference text to include'));
    const source = el('section', 'question-source');
    const quoteHead = el('div', 'question-line');
    const sourceLabel = el('span');
    const remove = makeButton('ghost small question-remove', t('Remove reference'), () => {
      quote.value = '';
      source.hidden = true;
      controls();
      question.focus();
    });
    source.hidden = true;
    quoteHead.append(sourceLabel, remove);
    source.append(quoteHead, quote);

    function excerpt() {
      return questionExcerpt(activeTranscriptBranch(state.transcripts.get(detail.task_id)?.items || []).branch);
    }
    function include(text) {
      if (!text || !source.hidden || pending) return;
      const clipped = text.length > quote.maxLength;
      quote.value = clipped ? text.slice(0, quote.maxLength - 1).replace(/[\ud800-\udbff]$/, '') + '…' : text;
      sourceLabel.textContent = clipped ? t('Shortened reference · review before sending') : t('Reference text to include');
      source.hidden = false;
      controls();
      quote.focus();
      quote.setSelectionRange(0, 0);
      quote.scrollTop = 0;
    }
    const latest = makeButton('secondary small question-latest', t('Include latest reply'), () => include(excerpt()));
    const draft = makeButton('secondary small question-draft', t('Include task draft'), () => include($('revisionPrompt').value));
    const previous = makeButton('secondary small question-previous', t('Include last explanation'), () => include(lastAnswer));
    add.append(latest, draft, previous);
    const notice = el('p', 'question-cost', t('Separate request to {model}. Only the question and reference shown here are sent as your input. Provider charges may apply.', { model: detail.model }));
    const actions = el('div', 'question-line');
    const status = el('span', 'question-status');
    status.setAttribute('role', 'status');
    const send = makeButton('question-send', t('Send question'), submit);
    const stop = makeButton('secondary question-stop', t('Stop waiting'), () => {
      pending?.abort();
      pending = null;
      discardPreview();
      status.textContent = t('Stopped waiting. The provider may still bill this request.');
      controls();
    });
    actions.append(status, stop, send);
    const preview = el('section', 'question-result question-preview');
    preview.hidden = true;
    preview.setAttribute('aria-busy', 'true');
    const partial = document.createTextNode('');
    const text = el('div', 'transcript-text');
    text.append(partial);
    preview.append(text);
    const result = el('section', 'question-result');
    result.hidden = true;
    const memory = el('p', 'question-retention', t('The last explanation stays here until you leave this task or reload.'));
    dialog.append(head, lead, field, add, source, notice, actions, result, preview, memory);
    document.body.append(dialog);

    function discardPreview() {
      preview.hidden = true;
      partial.data = '';
      result.hidden = !lastAnswer;
    }

    function controls() {
      const busy = !!pending;
      trigger.classList.toggle('question-pending', busy);
      send.hidden = busy;
      stop.hidden = !busy;
      question.disabled = quote.disabled = remove.disabled = busy;
      send.disabled = busy || !question.value.trim();
      latest.hidden = !excerpt();
      draft.hidden = !($('revisionPrompt').value.trim()) || !!state.editingOperatorMessage;
      previous.hidden = !lastAnswer;
      add.hidden = busy || !source.hidden || (latest.hidden && draft.hidden && previous.hidden);
      caption.textContent = busy ? t('Asking…') : t('Ask only');
    }
    question.addEventListener('input', () => {
      send.disabled = !question.value.trim() || !!pending;
      if (!pending) status.textContent = '';
    });

    function renderAnswer(prompt, answer) {
      lastAnswer = answer.text;
      const bar = el('div', 'question-line');
      bar.append(el('strong', '', t('Last explanation')), copyButton(() => lastAnswer, t('Copy answer'), t('Copy answer')));
      result.replaceChildren(bar, el('p', 'question-asked', prompt));
      appendTranscriptMarkdown(result, lastAnswer);
      const usage = answer.usage;
      if (usage?.known) {
        const input = usage.input_tokens + (usage.cache_read_tokens || 0) + (usage.cache_write_tokens || 0);
        result.append(el('div', 'question-usage', t('{input} input tokens · {output} output tokens', { input, output: usage.output_tokens })));
      }
      if (answer.truncated) result.append(el('p', 'question-warning', t('The response reached its length limit.')));
      if (answer.refused) result.append(el('p', 'question-warning', t('The model declined this question.')));
      result.append(makeButton('secondary question-cite', t('Quote in task draft'), () => {
        if (state.editingOperatorMessage || state.queueingRevision) {
          status.textContent = t('Finish editing or sending your current message before adding a reference.');
          return;
        }
        dialog.close();
        setDetailTab('chat');
        studio.revealDraft(t('Explanation from a separate question') + '\n' + markdownQuoteLines(lastAnswer) + '\n');
      }));
      result.hidden = false;
    }

    async function submit() {
      const prompt = question.value.trim();
      if (pending || !prompt || key !== scope(state.selectedDetail)) return;
      const request = pending = new AbortController();
      const connection = state.connection;
      const current = () => request === pending && !connection.signal.aborted &&
        state.selected === detail.task_id && key === scope(state.selectedDetail);
      const body = { question: prompt, thread_id: detail.thread_id, model: detail.model };
      if (!source.hidden && quote.value.trim()) body.quoted_context = quote.value;
      result.hidden = true;
      controls();
      status.textContent = t('Waiting for the model. You can close this window.');
      try {
        const response = await api('/coder/v1/tasks/' + encodeURIComponent(detail.task_id) + '/question?stream=1', {
          method: 'POST', body, signal: request.signal, rawResponse: true,
        });
        const answer = await readQuestionAnswer(response, delta => {
          if (!current()) throw new Error('Question changed');
          const first = preview.hidden;
          const follow = dialog.open && consolePrefs.enabled('streaming') &&
            (first || dialog.scrollHeight - dialog.scrollTop - dialog.clientHeight < 48);
          partial.appendData(delta);
          if (!consolePrefs.enabled('streaming')) return;
          if (first) {
            preview.hidden = false;
            status.textContent = t('Writing an explanation…');
          }
          if (follow) dialog.scrollTop = dialog.scrollHeight;
        });
        if (!current()) return;
        if (typeof answer?.text !== 'string' || !answer.text.trim()) throw new Error('Invalid answer');
        const follow = preview.hidden || dialog.scrollHeight - dialog.scrollTop - dialog.clientHeight < 48;
        discardPreview();
        renderAnswer(prompt, answer);
        status.textContent = t('Explanation ready');
        trigger.classList.toggle('question-ready', !dialog.open);
        question.value = quote.value = '';
        source.hidden = true;
        if (dialog.open && follow) result.scrollIntoView({ block: 'nearest' });
      } catch (error) {
        if (current()) status.textContent = preview.hidden
          ? t('No answer received. Check the model connection before trying again. Your question is still here.')
          : t('The explanation was interrupted. Your question is still here.');
      } finally {
        if (request === pending) {
          discardPreview();
          pending = null;
          controls();
        }
      }
    }

    return {
      key,
      open() {
        controls();
        trigger.classList.remove('question-ready');
        if (!dialog.open) dialog.showModal();
        if (!preview.hidden) preview.scrollIntoView({ block: 'nearest' });
        else if (lastAnswer && !pending && !question.value) result.scrollIntoView({ block: 'nearest' });
        else if (!pending) question.focus();
      },
      destroy() {
        pending?.abort();
        pending = null;
        dialog.close();
        dialog.remove();
      },
    };
  }

  return { sync, clear };
}
