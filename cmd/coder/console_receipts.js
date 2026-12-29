'use strict';

// A transport failure can happen after the service has accepted a message.
// Persist the operation before sending and look it up without submitting it
// again. The operator must explicitly request any second write.
function createRevisionReceipts() {
  const key = spaceStorageKey('coder-revision-receipts-v1');
  const records = new Map();
  const box = $('revisionReceipt');
  const checkButton = $('receiptCheck');
  const retryButton = $('receiptRetry');
  const dismiss = $('receiptDismiss');
  let epoch = 0;

  const hex = bytes => [...bytes].map(n => n.toString(16).padStart(2, '0')).join('');
  async function fingerprint(text) {
    const data = new TextEncoder().encode(text);
    return hex(new Uint8Array(await crypto.subtle.digest('SHA-256', data)));
  }

  function persist() {
    // Drafts have their own lifetime. This index needs no copy of their
    // text, provider configuration, tokens or attachment data.
    try {
      if (!records.size) sessionStorage.removeItem(key);
      else sessionStorage.setItem(key, JSON.stringify([...records.values()].map(
        ({ task, thread, delivery, request, digest, briefRevision, briefLocale, editorDigest }) =>
          ({ task, thread, delivery, request, digest, briefRevision, briefLocale, editorDigest }))));
      return true;
    } catch (_) {
      try { sessionStorage.removeItem(key); } catch (_) {}
      return false;
    }
  }

  function restore() {
    if (!state.token) return;
    try {
      const saved = JSON.parse(sessionStorage.getItem(key) || '[]');
      if (!Array.isArray(saved)) return;
      for (const info of saved) {
        const { task, thread, delivery, request, digest, briefRevision, briefLocale, editorDigest } = info || {};
        if (typeof task === 'string' && task && typeof thread === 'string' && thread &&
            typeof request === 'string' && typeof digest === 'string' &&
            ['input', 'steer'].includes(delivery) && /^[0-9a-f]{32}$/.test(request) && /^[0-9a-f]{64}$/.test(digest)) {
          records.set(task, { task, thread, delivery, request, digest, briefRevision, briefLocale, editorDigest, restored: true });
        }
      }
    } catch (_) {}
  }

  function clear() {
    epoch++;
    for (const item of records.values()) item.controller?.abort();
    records.clear();
    persist();
    box.hidden = true;
  }

  function pending(detail) {
    return records.get(detail?.task_id) || null;
  }

  function active(item) {
    return records.get(item.task) === item;
  }

  function forget(item) {
    if (!active(item)) return;
    records.delete(item.task);
    persist();
    updateRevisionControls();
  }

  function sync(detail, editing) {
    const item = pending(detail);
    box.hidden = !item || !!editing || !!item.sending;
    if (box.hidden) return false;
    const changed = item.thread !== detail.thread_id;
    const briefChanged = item.briefRevision != null && item.briefRevision !== detail.brief?.revision;
    const busy = !!item.checking || state.queueingRevision;
    const title = item.confirm ? t('Stop checking this message?') :
      item.checking ? t('Checking whether your message was saved…') : t('Message delivery is uncertain');
    let help = item.missing ? t('No receipt yet. The original request could still arrive.') :
      t('Check the receipt before sending again. This does not run the task.');
    if (item.confirm) help = t('This does not cancel the original message. Sending it as new could repeat the work.');
    else if (changed) help = t('The task thread changed. You can check the old request, but cannot retry it in this thread.');
    else if (briefChanged) help = t('The original brief has changed. Check the receipt before starting a new message.');
    else if (item.edited) help = t('The draft changed. Restore the original text to retry or check its receipt.');
    else if (!item.checking) help += ' ' + t('Retry uses the original text, delivery mode and request ID.');
    if (item.volatile) help += ' ' + t('Keep this tab open. The receipt could not be saved for reload.');
    if ($('receiptTitle').textContent !== title) $('receiptTitle').textContent = title;
    if ($('receiptHelp').textContent !== help) $('receiptHelp').textContent = help;
    checkButton.textContent = item.confirm ? t('Keep checking') : t('Check status');
    checkButton.disabled = busy;
    retryButton.hidden = changed || briefChanged || !!item.confirm;
    retryButton.disabled = busy || !$('revisionPrompt').value.trim();
    dismiss.textContent = item.confirm ? t('Forget receipt') : t('Stop checking');
    dismiss.disabled = busy;
    if (item.restored) {
      item.restored = false;
      queueMicrotask(() => check(item));
    }
    return true;
  }

  async function post(item, suffix, body, timeout) {
    const controller = item.controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), timeout);
    try {
      return await api(revisionURL(item.task) + suffix, {
        method: 'POST', body: { thread_id: item.thread, idempotency_key: item.request, ...body },
        signal: controller.signal,
      });
    } finally {
      clearTimeout(timer);
      item.controller = null;
    }
  }

  async function accept(item, receipt, prompt, recovered, position) {
    if (!active(item)) return;
    if (receipt?.task_id !== item.task || receipt.thread !== item.thread || receipt.delivery !== item.delivery ||
        !receipt.message_id || !['queued', 'admitting', 'admitted', 'failed', 'cancelled'].includes(receipt.status)) {
      throw new Error('Unexpected revision receipt');
    }
    const same = !recovered || (typeof prompt === 'string' && await fingerprint(prompt) === item.digest);
    // The saved user message includes the reviewed brief. The editor contains
    // only the user's own draft. Compare both before clearing a restored draft.
    if (recovered && same && item.editorDigest) {
      const typed = drafts.get(item.task)?.text;
      prompt = typed && await fingerprint(typed) === item.editorDigest ? typed : null;
    }
    if (!active(item)) return;
    const cancelled = receipt.status === 'cancelled';
    const failed = receipt.status === 'failed';
    const accepted = same && !cancelled && !failed;
    const current = state.selected === item.task && state.selectedDetail?.thread_id === item.thread;
    forget(item);
    if (accepted && !item.draftChanged && drafts.get(item.task)?.text === prompt) rememberDraft(item.task, '');
    if (!current) return;
    if (accepted && state.recoveryDraftTask === item.task) {
      $('deliveryModeSelect').value = 'input';
      state.recoveryDraftTask = '';
    }
    const editor = $('revisionPrompt');
    // Skip once applies to the accepted submission even if the operator
    // already started typing the next message while waiting for a reply.
    if (accepted) taskBrief.accepted();
    const clearEditor = accepted && !item.draftChanged && editor.value === prompt && !state.editingOperatorMessage;
    // Clicking Send can move focus to the button (or body). Follow the new
    // message unless the operator has moved away or started another draft.
    const follow = clearEditor && !recovered && !position.signal.aborted &&
      position.scroller === chatScroller() && $('detailPanelChat').getClientRects().length &&
      !$('detailPanelChat').inert && Math.abs(position.scroller.scrollTop - position.top) <= 1;
    if (clearEditor) {
      editor.value = '';
      editor.dispatchEvent(new Event('input'));
    }
    let message;
    if (cancelled) message = t('This message was cancelled. Nothing was sent again.');
    else if (failed) message = t('This message could not be admitted. Review its status in chat.');
    else if (!same) message = t('The saved message has been edited. Your draft is unchanged.');
    else if (recovered) message = t('Receipt found. The message was saved. Check activity for the result.');
    else if (receipt.run_id) message = ''; // The run already has its own live status.
    else if (receipt.delivery === 'steer') message = t('Guidance saved. Check the conversation to see when it takes effect.');
    else message = t('message saved; it will be sent as the next turn');
    if (!accepted || recovered) setMessage(message, !accepted);
    else if (message) showChatNotice(message);
    if (follow) {
      position.scroller.scrollTop = position.scroller.scrollHeight;
      updateScrollToBottomButton();
    }
    // Admission is final. Slow secondary panels should not lock the composer
    // or turn a display error into a second submission attempt.
    refreshDetail(false).catch(() => {});
  }

  async function check(item) {
    if (!active(item) || item.sending || item.checking) return;
    item.checking = true;
    item.missing = false;
    updateRevisionControls();
    try {
      const receipt = await post(item, '/receipt', {}, 8000);
      await accept(item, receipt, receipt?.operator_prompt, true);
    } catch (err) {
      item.missing = err.status === 404;
    } finally {
      item.checking = false;
      if (active(item)) updateRevisionControls();
    }
  }

  async function send(detail, prompt, delivery, retry) {
    const version = epoch;
    const scroller = chatScroller();
    const position = { scroller, top: scroller.scrollTop, signal: state.selectionRead.signal };
    const prepared = taskBrief.prepare(detail, prompt, retry);
    if (!prepared) return;
    const digest = await fingerprint(prepared.text);
    const editorDigest = prepared.revision == null ? undefined : await fingerprint(prompt);
    if (version !== epoch || position.signal.aborted || !state.token || state.selected !== detail.task_id || pending(detail) !== retry ||
        state.selectedDetail?.thread_id !== detail.thread_id) return;
    if (retry && (retry.thread !== detail.thread_id || retry.checking || retry.confirm)) return;
    if (retry && digest !== retry.digest) {
      retry.edited = true;
      return;
    }
    const item = retry || {
      task: detail.task_id, thread: detail.thread_id, digest, editorDigest, briefRevision: prepared.revision, briefLocale: prepared.locale,
      delivery: delivery === 'steer' ? 'steer' : 'input',
      request: hex(crypto.getRandomValues(new Uint8Array(16))),
    };
    records.set(item.task, item);
    item.sending = true;
    item.edited = false;
    item.volatile = !persist();
    updateRevisionControls();
    // Even retyping the same words is a new draft. Do not erase it when
    // the previous message is acknowledged or its receipt is recovered.
    item.draftChanged = false;
    const changed = () => {
      // The same editor serves every task, including during detail loads.
      if (state.selected === item.task && (!state.selectedDetail || state.selectedDetail.thread_id === item.thread)) {
        item.draftChanged = true;
      }
    };
    $('revisionPrompt').addEventListener('input', changed);
    try {
      const receipt = await post(item, '', {
        prompt: prepared.text, delivery: item.delivery, brief_revision: item.briefRevision,
      }, 20000);
      await accept(item, receipt, prompt, false, position);
    } catch (err) {
      if (!active(item)) return;
      if (!retry && [400, 403, 404, 409, 413, 422].includes(err.status)) {
        // A rejected first submission cannot be mistaken for a lost reply.
        forget(item);
        if (state.selected === item.task && err.code === 'brief_changed') {
          taskBrief.conflict();
          await refreshDetail(false);
        } else if (state.selected === item.task) setMessage(err.message);
        return;
      }
      item.sending = false;
      await check(item);
    } finally {
      $('revisionPrompt').removeEventListener('input', changed);
    }
  }

  checkButton.addEventListener('click', () => {
    const item = pending(state.selectedDetail);
    if (!item) return;
    if (item.confirm) {
      item.confirm = false;
      updateRevisionControls();
    } else check(item);
  });
  retryButton.addEventListener('click', event => {
    const item = pending(state.selectedDetail);
    if (item && !item.checking && !item.confirm) submitRevision(event, item);
  });
  dismiss.addEventListener('click', () => {
    const item = pending(state.selectedDetail);
    if (!item || item.checking) return;
    if (item.confirm) {
      forget(item);
      $('revisionPrompt').focus();
    } else {
      item.confirm = true;
      updateRevisionControls();
      checkButton.focus();
    }
  });

  return { send, pending, sync, restore, clear };
}

// A background resume can be queued (or leased) while the log still shows
// an ordinary wait. Derive the controls from each fresh service snapshot so
// another tab sees the same state and a cancelled answer can be retried.
function projectDecisionState(thread) {
  if (!Array.isArray(thread?.pending) || !thread.pending.length) return thread;
  const unavailable = thread.submitted_answers_unavailable === true;
  const keys = new Set(Array.isArray(thread.submitted_answers) ? thread.submitted_answers : []);
  if (!unavailable && !keys.size) return thread;
  const pending = thread.pending.filter(item =>
    item.unknown || !item.key || (!unavailable && !keys.has(item.key)));
  if (pending.length === thread.pending.length) return thread;
  const status = !pending.length && thread.status === 'paused'
    ? unavailable ? 'unavailable' : 'queued'
    : thread.status;
  return {
    ...thread, status, pending, answerLookupFailed: unavailable,
    submittedCount: unavailable ? 0 : thread.pending.length - pending.length,
  };
}
