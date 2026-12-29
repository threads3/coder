'use strict';

// Decorative SVGs share one optical size and keep their text labels. Never
// feed user strings to path data, markup, ids or selectors.
function workIcon(name) {
  const paths = {
    memory: 'M6 3h12a2 2 0 0 1 2 2v16H6a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2ZM4 19a2 2 0 0 1 2-2h14M10 3v8l3-2 3 2V3',
    spark: 'M10 4c0 5-3 8-8 8 5 0 8 3 8 8 0-5 3-8 8-8-5 0-8-3-8-8Zm9-2v6m-3-3h6',
    add: 'M5 12h14M12 5v14',
    conversation: 'M6 18H4a1 1 0 0 1-1-1V5a1 1 0 0 1 1-1h16a1 1 0 0 1 1 1v12a1 1 0 0 1-1 1h-8l-6 4zM7 9h10m-10 4h6',
    account: 'M16 8a4 4 0 1 1-8 0 4 4 0 1 1 8 0ZM4 21a8 6 0 0 1 16 0',
    members: 'M13 8a4 4 0 1 1-8 0 4 4 0 1 1 8 0ZM2 20a7 5 0 0 1 14 0M17 4a4 4 0 0 1 0 8m1 3a6 5 0 0 1 4 5',
    tiles: 'M3.5 3.5H10V10H3.5zM14 3.5h6.5V10H14zM3.5 14H10v6.5H3.5zM14 14h6.5v6.5H14z',
    layers: 'm12 3 10 5-10 5L2 8zM2 12l10 5 10-5M2 16l10 5 10-5',
    web: 'M21 12a9 9 0 1 1-18 0 9 9 0 0 1 18 0ZM3 12h18M12 3c-5 4-5 14 0 18 5-4 5-14 0-18Z',
    archive: 'M3 4h18v5H3zM5 9v11h14V9m-9 4h4',
    folder: 'M3 7a2 2 0 0 1 2-2h5l2 2h7a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2ZM3 10h18',
    search: 'M17 10.5a6.5 6.5 0 1 1-13 0 6.5 6.5 0 1 1 13 0Zm-2 5 5 5',
    laptop: 'M4 5h16v12H4zM2 20h20',
    server: 'M3 4h18v6H3zM3 14h18v6H3zM7 7h1M7 17h1',
    cloudBack: 'M6 17a5 5 0 0 1-.7-9.9 7 7 0 0 1 13.4 1A4.6 4.6 0 0 1 18 17M12 11v10m-4-4 4 4 4-4',
    cloudSend: 'M6 18a5 5 0 0 1-.7-9.9 7 7 0 0 1 13.4 1A4.6 4.6 0 0 1 18 18M12 21V11m-4 4 4-4 4 4',
    gitMerge: 'M6 8v8M18 8v2c0 5-12 1-12 6M9 5.5a3 3 0 1 1-6 0 3 3 0 0 1 6 0ZM21 5.5a3 3 0 1 1-6 0 3 3 0 0 1 6 0ZM9 18.5a3 3 0 1 1-6 0 3 3 0 0 1 6 0Z',
    handoff: 'M9 15l6-6M9 6H5a2 2 0 0 0-2 2v11a2 2 0 0 0 2 2h11a2 2 0 0 0 2-2v-4M12 3h9v9M21 3l-6 6',
    terminal: 'M4 5l7 7-7 7m9 0h7',
    shield: 'M12 2.5c3 2 5.7 2.9 8 3.5v5.4c0 4.6-3 8-8 10.1-5-2.1-8-5.5-8-10.1V6c2.3-.6 5-1.5 8-3.5zM9 12l2 2 4-4',
    undo: 'M4 10a8 8 0 1 1 1.5 7M4 4v6h6',
    tune: 'M3 7h4m4 0h10M3 17h10m4 0h4M7 4v6m10 4v6',
    pencil: 'M14 5l5 5M4 20l4.5-1 12-12a1.6 1.6 0 0 0 0-2.3l-1.2-1.2a1.6 1.6 0 0 0-2.3 0l-12 12L4 20z',
    reply: 'M10 5 3 11l7 6v-4c5 0 8 1.5 11 6-.5-8-4-10-11-10V5z',
    shrink: 'M4 13h7v7M11 13l-7 7M20 11h-7V4M13 11l7-7',
    trash: 'M4 6h16M9 6V3h6v3M6 6l1 14h10l1-14M10 10v6m4-6v6',
    expand: 'M14 4h6v6M20 4l-7 7M10 20H4v-6M4 20l7-7',
    code: 'M7 6l-5 6 5 6m10-12 5 6-5 6m-3-14-4 16',
    repeat: 'M17 2l3 3-3 3M4 11V9a4 4 0 0 1 4-4h12M7 22l-3-3 3-3m13-3v2a4 4 0 0 1-4 4H4',
    input: 'M4 6h16M4 12h10M4 18h6m6-3 3 3-3 3m-3-3h6',
    output: 'M20 5v7a3 3 0 0 1-3 3H4m5-5-5 5 5 5',
    activity: 'M3 12h4l3-8 4 16 3-8h4',
    check: 'M5 12.5l4.5 4.4L19 7.3',
    minus: 'M5 12h14',
    alert: 'M12 5v8m0 4.5v.1',
    list: 'M9 5h6m-6-2h6v4H9zM9 5H6a2 2 0 0 0-2 2v12a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7a2 2 0 0 0-2-2h-3M8 13l2.5 2.5L16 10',
    passed: 'M21 12a9 9 0 1 1-18 0 9 9 0 0 1 18 0ZM8 12l2.7 2.7L16.4 9',
    failed: 'M21 12a9 9 0 1 1-18 0 9 9 0 0 1 18 0ZM9 9l6 6m0-6-6 6',
    blocked: 'M8.3 3h7.4L21 8.3v7.4L15.7 21H8.3L3 15.7V8.3ZM8 12h8',
    stale: 'M4 10a8.2 8.2 0 1 1 .8 6M4 4v6h6m2-2v4l3 2',
    pending: 'M21 12a9 9 0 1 1-18 0 9 9 0 0 1 18 0ZM12 7v5l3 1.8',
    warning: 'M10.3 4.5a2 2 0 0 1 3.4 0l7.1 12.3a2 2 0 0 1-1.7 3H4.9a2 2 0 0 1-1.7-3ZM12 9v4m0 3v.2',
    test: 'M4 4.5h16a1 1 0 0 1 1 1v13a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1v-13a1 1 0 0 1 1-1ZM7 9l3 3-3 3m6 0h4',
    page: 'M5 4h14a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2ZM3 9h18M7 6.5h.1m2.9 0h.1',
    file: 'M6 3h8l5 5v12a1 1 0 0 1-1 1H6a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1Zm8 0v5h5M9 12h6m-6 4h4',
    table: 'M5 4h14a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2ZM3 9h18M3 14h18M10 9v11',
    download: 'M12 3v12m-5-5 5 5 5-5M4 15v4a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-4',
    close: 'M6 6l12 12M18 6 6 18',
    next: 'M9 5l7 7-7 7',
    copy: 'M10 8h9a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2h-9a2 2 0 0 1-2-2v-9a2 2 0 0 1 2-2ZM4.5 15A2 2 0 0 1 3 13V5a2 2 0 0 1 2-2h8a2 2 0 0 1 2 1.5',
    branch: 'M6 8v8m0 0c0-6 12 0 12-8M8.5 5.5a2.5 2.5 0 1 1-5 0 2.5 2.5 0 0 1 5 0ZM20.5 5.5a2.5 2.5 0 1 1-5 0 2.5 2.5 0 0 1 5 0ZM8.5 18.5a2.5 2.5 0 1 1-5 0 2.5 2.5 0 0 1 5 0Z',
    send: 'M12 19V5M5.5 11.5 12 5l6.5 6.5',
    arrow: 'M4 12h16m-6-6 6 6-6 6',
    stop: 'M6 6h12v12H6z',
  };
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('class', 'work-icon');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('aria-hidden', 'true');
  svg.setAttribute('focusable', 'false');
  const path = document.createElementNS(svg.namespaceURI, 'path');
  path.setAttribute('d', paths[name] || paths.list);
  svg.append(path);
  return svg;
}

const acceptanceUI = (() => {
  const kinds = ['pending', 'passed', 'failed', 'stale', 'blocked'];
  const methods = { test: ['bash', 'execute'], page: ['check_page'], file: ['read_file'], web: ['web_fetch'] };
  const evidenceMethod = name => ({ check_page: 'page', read_file: 'file', web_fetch: 'web' })[name] || 'test';
  const methodLabel = method => ({ test: t('Test output'), page: t('Browser check'), file: t('Saved text'), web: t('Web source') })[method];
  const statusLabel = status => ({
    pending: t('Not checked yet'), passed: t('Passed'), failed: t('Did not pass'),
    blocked: t('Blocked'), stale: t('Recheck needed'), missing: t('Evidence not loaded'),
  })[status];
  const titles = row => {
    if (row.status === 'missing') return t('This part of the transcript is unavailable.');
    if (!row.reason) return '';
    if (row.status === 'blocked' && !['not_run', 'review_limit'].includes(row.reason)) return row.reason;
    return ({
      freshness: t('The publication date is missing or too old.'),
      coverage: t('Some dates or values could not be verified.'),
      source_format: t('The required fields were missing or incomplete.'),
      review: t('The independent check found a gap.'),
      review_limit: t('The independent check could not confirm this result.'),
      scope_change: t('The saved file differs from the planned edit.'),
      source: t('The original data changed or could not be checked.'),
      value: t('The saved value differs from the calculation using the original data.'),
      target: t('Read the saved report and check the target value.'),
      partial: t('The recheck left out earlier assertions. Repeat them together before delivery.'),
      changed: t('The workspace may have changed since this check.'),
      concurrent: t('This check ran alongside a possible edit. Run it again after saving.'),
      not_run: t('No tool ran. An approval response cannot verify this.'),
      tool_error: t('The check could not finish.'),
      exit: t('The command did not finish with a successful exit code.'),
      no_test: t('A successful test could not be confirmed from this command.'),
      download_required: t('Check the actual download, including its contents, before marking this complete.'),
      csv_size: t('Check the CSV row and column counts against independent data. A sample alone is insufficient.'),
      different_file: t('The download and the saved CSV could not be matched byte for byte.'),
      evidence: t('Select the recorded result that matches this check.'),
      match: t('The expected text did not match the observed result.'),
      width: t('This screen width was not tested.'),
      overflow: t('The page exceeded the screen width.'),
      count: t('The number of matches differed from the expectation.'),
      download: t('The downloaded file did not match the check.'),
      step: t('The requested browser observation was missing.'),
    })[row.reason] || '';
  };

  // Match the exact result entry and paired use. The same provider call id
  // can occur repeatedly. A tool-shaped string or approval note is never a
  // receipt. Only show the latest active turn, including after a fork.
  function project(branch, pairs) {
    const start = branch.findLastIndex(entry => {
      const m = transcriptMessage(entry);
      return ['agent/input', 'agent.inbox'].includes(entry.type) ||
        m?.role === 'user' && m.content?.some?.(b => b.type !== 'tool_result');
    });
    // The host commits the transfer marker between the operator message
    // and its input receipt. Never infer it from a pasted chat transcript.
    const prior = branch[start]?.type === 'agent/input' ? branch[start - 1] : null;
    const scope = branch.slice(start + 1);
    const handoff = (prior?.type === 'coder.acceptance' && prior.data?.kind === 'handoff') ||
      scope.some(e => e.type === 'coder.acceptance' && e.data?.kind === 'handoff');
    if (!handoff && !scope.some(e => e.type === 'coder.acceptance')) return null;
    const fetched = webSources.project(scope, pairs).receipts;
    const results = new Map();
    const calls = new Map();
    for (const [use, result] of pairs.resultByUse) calls.set(result, use);
    const failures = [];
    const pageInputs = new Map();
    const comparisons = new Map();
    let snapshot = null;
    let contract = null;
    let attempts = 0;
    let gap = '';
    let browserRan = false;
    let laterChange = false;
    let finalReply = false;
    const earlier = new Set();
    for (const entry of scope) {
      if (entry.type === 'coder.page_inputs' && Array.isArray(entry.data?.comparisons)) {
        pageInputs.set(entry.data.call, entry.data.comparisons);
      }
      if (entry.type === 'message') {
        finalReply = entry.data?.role === 'assistant' && entry.data.content?.some(b => b.type === 'text' && !['coder.review','coder.invalid_call','coder.provisional'].includes(b.source)) &&
          !entry.data.content.some(b => b.type === 'tool_use');
        for (const b of entry.data?.content || []) {
          if (b.type !== 'tool_result' || !calls.has(b)) continue;
          const use = calls.get(b);
          const name = use.tool_name;
          if (name !== b.tool_name || !Object.values(methods).some(names => names.includes(name))) continue;
          if (name === 'web_fetch' && !fetched.has(b)) continue;
          const outcome = toolOutcomeState(b);
          const item = { entry: entry.id, use, result: b, input: executedToolInput(use, b), outcome, source: fetched.get(b) };
          if (!results.has(entry.id)) results.set(entry.id, new Map());
          results.get(entry.id).set(b.tool_call_id, item);
          if (['warning','error'].includes(outcome.status)) failures.push(item);
          if (name === 'check_page' && outcome.status === 'done' && !b.source) {
            browserRan = true;
            laterChange = false;
            for (const ref of pageInputs.get(b.tool_call_id) || []) {
              const row = snapshot?.rows?.[ref?.id - 1];
              if (row?.export_file && row.export_file === ref.file && ['matched','no_match','unavailable'].includes(ref.status)) {
                comparisons.set(ref.id, { ...ref, entry:entry.id });
              }
            }
          }
        }
        pageInputs.clear();
        continue;
      }
      if (entry.type !== 'coder.acceptance') continue;
      const data = entry.data || {};
      if (data.kind === 'inspection') continue;
      if (data.kind === 'retry') { attempts++; continue; }
      if (data.kind === 'unverified') {
        gap = typeof data.reason === 'string' && data.reason || 'unobserved';
        continue;
      }
      if (data.kind === 'change') {
        if (browserRan) laterChange = true;
        if (snapshot) snapshot.review = null;
        for (const row of snapshot?.rows || []) {
          if (row.method !== 'web' && ['passed','failed'].includes(row.status)) {
            row.status = 'stale';
            row.reason = 'changed';
          }
        }
        continue;
      }
      if (!['plan','check'].includes(data.kind) || !Array.isArray(data.rows) ||
          !data.rows.length || data.rows.length > 8 ||
          data.rows.some(r => !r || typeof r.goal !== 'string' || !kinds.includes(r.status) ||
            !Object.hasOwn(methods, r.method) || r.receipts && !Array.isArray(r.receipts))) return null;
      if (data.kind === 'plan') contract = data.contract;
      snapshot = { id: entry.id, contract, review: data.review, rows: data.rows.map((r, index) => {
        const evidence = (r.receipts || []).map(ref => {
          const item = results.get(ref?.entry)?.get(ref?.call);
          if (!item || !(methods[r.method].includes(item.use.tool_name) ||
              r.method === 'test' && item.use.tool_name === 'check_page' || r.method === 'file' && methods.test.includes(item.use.tool_name))) return null;
          return { ...item, step:ref.step, width:ref.width, bom:ref.bom, count:ref.count,
            csvRows:ref.csv_rows, csvColumns:ref.csv_columns, exactFile:ref.exact_file, line:ref.line, status:ref.status };
        });
        let status = r.status;
        if (status === 'passed' && (!evidence.length || evidence.some((item, i) =>
          !item || item.outcome.status !== 'done' || item.result.source || r.receipts[i].status !== 'passed'))) status = 'missing';
        if (status === 'passed' && (r.width && !evidence.some(item => item.width === r.width) ||
            r.export_file && !evidence.some(item => item.exactFile === r.export_file))) status = 'missing';
        if (status === 'passed' && data.review?.status === 'pending') status = 'pending';
        if (status === 'failed') earlier.add(index);
        return { ...r, status, evidence: evidence.filter(Boolean), rechecked: status === 'passed' && earlier.has(index) };
      }) };
    }
    if (!snapshot) {
      if (!gap && !handoff) return null;
      snapshot = { id:scope.at(-1)?.id || prior?.id, rows:[] };
    }
    snapshot.rows.forEach((row, index) => {
      const observed = comparisons.get(index + 1);
      if (observed?.file && observed.file === row.export_file && (row.status !== 'passed' || observed.status === 'matched')) {
        row.comparison = observed;
      }
    });
    const passed = snapshot.rows.filter(r => r.status === 'passed').length;
    const status = ['failed','stale','blocked','missing','pending'].find(s => snapshot.rows.some(r => r.status === s)) ||
      (gap ? 'blocked' : !snapshot.rows.length ? 'pending' : 'passed');
    // A complete checklist can still rely on a sample. Surface that
    // distinction next to the final answer without changing its verdict.
    const sampleIds = snapshot.rows.flatMap((row, i) => row.status === 'passed' &&
      row.method === 'page' && row.download && !row.evidence.some(item => item.exactFile) ? [i + 1] : []);
    return { ...snapshot, handoff, gap, passed, status, attempts, failures, finalReply, sampleIds,
      pageUnconfirmed:laterChange && snapshot.rows.some(r => r.method === 'page' && r.status !== 'passed') };
  }


  function getCurrent(detail) {
    if (!detail?.task_id || !detail.thread_id || detail.task_id !== state.selected) return null;
    const record = state.transcripts.get(detail.task_id);
    if (!record?.loaded || record.error || record.threadID !== detail.thread_id || !record.items?.some(e => e.type === 'coder.acceptance')) return null;
    const { branch } = activeTranscriptBranch(record.items);
    const current = latestTaskRun(detail, state.runs.get(detail.task_id)?.items);
    if (detail.latest_run_id && (!current || !hasCurrentInput(detail, current, record, branch))) return null;
    if (!detail.latest_run_id && detail.branch_boundary_entry) return null;
    return project(branch, pairTranscriptTools(branch));
  }

  function csvSizeLabel(csv) {
    if (csv?.unavailable) return t('Could not determine the CSV row and column counts.');
    if (!Number.isSafeInteger(csv?.data_rows) || csv.data_rows < 0 ||
        !Number.isSafeInteger(csv.columns) || csv.columns < 1) return '';
    return t('CSV · {rows} data rows (first record as header) · {cols} columns', {rows:csv.data_rows, cols:csv.columns});
  }

  function csvObservations(row) {
    const cited = new Set();
    const facts = [];
    for (const item of row.evidence) {
      if (!item.step || item.use.tool_name !== 'check_page' || item.outcome.status !== 'done' || item.result.source) continue;
      const key = JSON.stringify([item.entry,item.result.tool_call_id,item.step]);
      if (cited.has(key)) continue;
      cited.add(key);
      try {
        const result = JSON.parse(transcriptBlockText(item.result));
        const observed = result.observations?.find(step => step.step === item.step && step.action === 'download');
        const csv = observed?.download?.csv;
        const label = csvSizeLabel(csv);
        if (result.ok && label) facts.push({ step:item.step, width:observed.viewportWidth, csv, label });
      } catch { /* Older and incomplete results have no CSV size. */ }
    }
    return facts;
  }

  function evidenceBlock(item) {
    const { use, input, result, step, outcome, width } = item;
    const text = transcriptBlockText(result).slice(item.source?.header.length || 0);
    const box = el('div', 'acceptance-proof');
    const title = el('div', 'acceptance-source');
    const method = evidenceMethod(use.tool_name);
    const subject = method === 'test' ? String(input?.command || '').split('\n')[0] : item.source?.url.href || input?.path || input?.file_path;
    title.append(workIcon(method), el('code', '', transcriptText(subject || use.tool_name, 110)));
    const exit = outcome.exitMatch?.[1];
    if (exit !== undefined) title.append(el('span', 'acceptance-exit', t('Exit {code}', {code:exit})));
    box.append(title);
    let output = text;
    if (item.lines?.size && method !== 'page') {
      const lines = text.trim().split('\n');
      const values = [...item.lines].sort((a,b) => a-b).map(n => lines[n - 1]);
      if (values.every(line => typeof line === 'string')) {
        box.append(el('div', 'acceptance-target', t('Matched lines · {n}', { n:values.length })));
        output = values.join('\n');
      }
    }
    if (method === 'page') {
      try {
        const data = JSON.parse(text);
        const observed = data.observations?.find(o => o.step === step);
        if (observed) {
          const inputStep = input?.steps?.[step - 1];
          const target = inputStep?.selector || observed.action || '';
          box.append(el('div', 'acceptance-target', t('Step {n} · {width} px · {target}',
            {n:step, width:observed.viewportWidth, target})));
          const values = [];
          if (width) values.push(t('Screen {viewport} px · Page {page} px', { viewport:observed.viewportWidth, page:observed.scrollWidth }));
          if (item.count != null) values.push(t('Expected {count}', {count:item.count}));
          if (observed.matches != null) values.push(t('{count} matched', { count:observed.matches }));
          if (observed.download) {
            values.push(observed.download.name, csvSizeLabel(observed.download.csv));
            if (Number.isSafeInteger(item.csvRows) && Number.isSafeInteger(item.csvColumns)) {
              values.push(t('Expected {rows} data rows · {cols} columns', {rows:item.csvRows, cols:item.csvColumns}));
            }
            if (item.bom) values.push(observed.download.utf8_bom ? t('UTF-8 BOM present') : t('UTF-8 BOM missing'));
            values.push(observed.download.sample);
          } else if (observed.text) values.push(observed.text);
          output = values.filter(Boolean).join('\n');
        } else if (!step && data.ok) {
          const widths = [[data.width, data.initial?.scrollWidth],
            ...(data.observations || []).map(o => [o.viewportWidth, o.scrollWidth])].filter(([screen]) => !width || width === screen);
          output = [...new Set(widths.map(([viewport, page]) => t('Screen {viewport} px · Page {page} px', {viewport, page})))].join('\n');
        }
      } catch { /* Keep the original failure text. */ }
    }
    if (item.exactFile && item.status === 'passed') box.append(el('p', 'acceptance-target', t('All bytes matched {file}',{file:item.exactFile})));
    const pre = el('pre', '', transcriptText(output.trim(), 3600));
    pre.tabIndex = 0;
    pre.setAttribute('role', 'region');
    pre.setAttribute('aria-label', methodLabel(method));
    box.append(pre);
    return box;
  }

  function verificationNote(view) {
    if (!view.gap) return t('Checks here use this workspace. Earlier replies and results are for reference only.');
    const notes = {
      source: t('No original page was verified for this lookup.'),
      edited: t('Only the edited action ran. Omitted steps have no confirmed result.'),
      not_run: t('The proposed action did not run. Check the approval decision before proceeding.'),
      unknown: t('The outcome is unknown. Inspect the existing operation before trying again.'),
      failed: t('An action failed and the result has not passed a fresh check.'),
      tests: t('There is no matching passing test result for this version.'),
      scope: t('Only the selected checks are confirmed. Full suite coverage is unverified.'),
      git: t('The Git commit or push has no matching success record.'),
      cleanup: t('The removal still needs an independent check.'),
      change: t('The saved change has not been confirmed in this workspace.'),
      handoff: t('Recheck the transferred work in this workspace before relying on it.'),
      incomplete: t('Check the outstanding items before relying on this answer.'),
    };
    return Object.hasOwn(notes, view.gap) ? notes[view.gap] : t('There is no matching execution evidence for this reply.');
  }

  const score = view => !view.rows.length ? (view.gap ? t('Unverified') : t('Awaiting evidence')) :
    view.status === 'pending' && !view.passed ?
    t('{n} awaiting verification', { n:view.rows.length }) :
    t('{n} of {total} passed', { n:view.passed, total:view.rows.length });
  const icon = status => workIcon(status === 'missing' ? 'warning' : status);
  let view = null;
  let taskID = '';
  let signature = '';
  let dialog;
  let opener;

  function renderDialog() {
    if (!dialog || !view) return;
    const head = dialog.querySelector('.acceptance-head');
    head.querySelector('p').textContent = score(view);
    const scroll = dialog.querySelector('.acceptance-body');
    const at = scroll.scrollTop;
    const which = document.activeElement?.closest('details')?.dataset.section;
    const open = new Set([...scroll.querySelectorAll('details[open]')].map(d => d.dataset.section));
    scroll.replaceChildren();
    if (view.gap || view.handoff) {
      const info = el('div', 'acceptance-context');
      info.append(workIcon(view.gap ? 'warning' : 'repeat'), el('span', '', verificationNote(view)));
      scroll.append(info);
    }
    const review = ({
      pending: t('Checking independently'), verified: t('Independent check passed'),
      revise: t('Correction needed'), insufficient: t('More evidence needed'),
    })[view.review?.status];
    if (review) {
      const note = el('div', 'acceptance-context');
      const body = el('div');
      body.append(el('strong', '', review));
      if (view.review.note) body.append(el('div', '', view.review.note));
      note.append(workIcon('shield'), body);
      scroll.append(note);
    }
    if (view.contract) {
      const sources = Object.keys(view.contract.pinned || {});
      const edits = Object.keys(view.contract.edits || {});
      const keep = view.contract.keep?.length;
      const labels = [
        keep && t('Earlier requirements · {n}', {n:keep}),
        sources.length && t('Preserve {files}', {files:sources.join(', ')}),
        edits.length && t('Check exact edits to {files}', {files:edits.join(', ')}),
      ].filter(Boolean);
      if (labels.length) scroll.append(el('div', 'acceptance-requirements', labels.join(' · ')));
    }
    view.rows.forEach((row, index) => {
      const node = el('div', 'acceptance-item');
      node.dataset.state = row.status;
      const line = el('div', 'acceptance-line');
      const label = el('strong', 'acceptance-goal');
      label.append(el('span', 'acceptance-index', '#' + (index + 1)), document.createTextNode(row.goal));
      label.dir = 'auto';
      line.append(icon(row.status), label, el('span', 'acceptance-label', row.rechecked ? t('Passed on recheck') : statusLabel(row.status)));
      node.append(line);
      const requirements = [];
      if (row.derive) requirements.push(t('Recalculate using {file}', {file:row.derive.source}));
      if (row.window?.from) requirements.push(row.window.from + ' – ' + row.window.through);
      if (row.window?.since) requirements.push(t('Published since {date}', {date:row.window.since}));
      if (row.width) requirements.push(t('{width} px screen', { width:row.width }));
      if (row.export_file) requirements.push(t('Compare download with {file}', {file:row.export_file}));
      else if (row.download && !row.export_scope) requirements.push(t('Check downloaded file'));
      if (requirements.length) node.append(el('div', 'acceptance-requirements', requirements.join(' · ')));
      if (row.export_scope) {
        const scope = el('div', 'acceptance-comparison acceptance-scope');
        const body = el('div', '');
        body.append(el('strong', '', t('Expected export')), el('div', '', row.export_scope));
        scope.append(workIcon('download'), body);
        node.append(scope);
      }
      for (const {step, label} of csvObservations(row)) {
        const fact = el('div', 'acceptance-comparison acceptance-csv');
        fact.append(workIcon('table'), el('span', '', t('Step {step} · {size}', {step, size:label})));
        node.append(fact);
      }
      if (view.sampleIds.includes(index + 1)) {
        node.dataset.sample = 'true';
        const limit = el('div', 'acceptance-comparison');
        limit.append(workIcon('warning'), el('span', '', t('No full-file comparison recorded')));
        node.append(limit);
      }
      if (row.comparison) {
        const ref = row.comparison;
        const match = ref.status === 'matched';
        const label = match ? t('Last browser check · step {step} matched every byte ({bytes} bytes)', { step:ref.step, bytes:ref.bytes }) :
          ref.status === 'unavailable' ? t('Could not read the reference file for this comparison.') :
            t('No full-file match in the last browser check. Filtered downloads may differ.');
        const fact = el('div', 'acceptance-comparison');
        fact.append(workIcon(match ? 'passed' : 'warning'), el('span','',label));
        node.append(fact);
      }
      const reason = titles(row);
      if (reason) node.append(el('div', 'acceptance-reason', reason));
      if (row.evidence.length) {
        const details = el('details', 'acceptance-details');
        details.dataset.section = String(index);
        const summary = el('summary');
        const sources = new Set(row.evidence.map(item => evidenceMethod(item.use.tool_name)));
        summary.append(workIcon('next'), el('span', '', [...sources].map(methodLabel).join(' · ')));
        details.append(summary);
        const proofs = new Map();
        for (const item of row.evidence) {
          const key = JSON.stringify([item.entry, item.result.tool_call_id, item.step, item.width, item.count,
            item.exactFile, item.bom, item.csvRows, item.csvColumns, item.status]);
          if (!proofs.has(key)) proofs.set(key, { ...item, lines:new Set() });
          if (Number.isSafeInteger(item.line) && item.line > 0) proofs.get(key).lines.add(item.line);
        }
        for (const proof of proofs.values()) details.append(evidenceBlock(proof));
        node.append(details);
      } else {
        const method = el('div', 'acceptance-method');
        method.append(workIcon(row.method), el('span', '', methodLabel(row.method)));
        node.append(method);
      }
      scroll.append(node);
    });
    if (view.failures.length) {
      const failures = el('details', 'acceptance-details acceptance-earlier');
      failures.dataset.section = 'history';
      const summary = el('summary');
      summary.append(workIcon('next'), el('span', '', t('Earlier errors · {n}', { n:view.failures.length })));
      failures.append(summary);
      if (view.rows.length) failures.append(el('p', '', t('Includes failures reproduced before edits. See the checks above for the latest results.')));
      for (const item of view.failures) failures.append(evidenceBlock(item));
      scroll.append(failures);
    }
    for (const item of scroll.querySelectorAll('details')) {
      item.open = open.has(item.dataset.section);
      if (which === item.dataset.section) item.querySelector('summary').focus({preventScroll:true});
    }
    scroll.scrollTop = at;
    const draft = dialog.querySelector('.acceptance-continue');
    const scope = view.status === 'passed';
    draft.hidden = view.active || scope && (!view.sampleIds.length || !view.finalReply || view.recoverable);
    draft.replaceChildren(scope ? t('Draft an export review') : t('Draft a recheck'), workIcon('arrow'));
    draft.disabled = !!state.editingOperatorMessage || state.queueingRevision || !!revisionReceipts.pending(state.selectedDetail);
  }

  function show(event) {
    if (!view || dialog?.open) return;
    // close() removes the open flag synchronously but dispatches close
    // later. A fast reopen must not inherit a stale dialog or opener.
    dialog?.remove();
    const panel = el('dialog', 'acceptance-dialog');
    dialog = panel;
    panel.setAttribute('aria-labelledby', 'acceptanceHeading');
    const header = el('div', 'acceptance-head');
    const group = el('div');
    const title = el('h2', '', t('Acceptance checks'));
    title.id = 'acceptanceHeading';
    const badge = el('span', 'acceptance-badge');
    badge.append(workIcon('list'));
    group.append(title, el('p'));
    const close = el('button', 'ghost acceptance-close');
    close.type = 'button';
    close.setAttribute('aria-label', t('Close checks'));
    close.title = t('Close checks');
    close.append(workIcon('close'));
    close.onclick = () => panel.close();
    header.append(badge, group, close);
    const body = el('div', 'acceptance-body');
    body.tabIndex = 0;
    body.setAttribute('role', 'region');
    body.setAttribute('aria-label', t('Check details'));
    const footer = el('div', 'acceptance-footer');
    const draft = el('button', 'acceptance-continue');
    draft.type = 'button';
    draft.onclick = () => {
      if (!view || view.active || draft.hidden || draft.disabled || taskID !== state.selected || state.editingOperatorMessage ||
          state.queueingRevision || revisionReceipts.pending(state.selectedDetail)) return;
      const editor = $('revisionPrompt');
      if (!editor.value.trim()) {
        // Keep model-provided goals and scope text out of the composer.
        if (view.gap && view.rows.every(row => row.status === 'passed')) {
          editor.value = t('Check the actual result in this workspace against my requirements. Fix problems within the approved scope and verify the saved version again. Do not repeat omitted, declined or uncertain actions. Explain any remaining gaps.');
        } else if (view.status === 'passed') {
          editor.value = t('Review the export scope in checks {ids}. Compare all rows and columns with the requirements and source data where possible. Tell me what you checked. If the scope is ambiguous, ask before changing files. Do not repeat declined or uncertain actions.', { ids:view.sampleIds.join(', ') });
        } else {
          const ids = view.rows.flatMap((row, i) => row.status === 'passed' ? [] : [i + 1]);
          editor.value = t('Revisit checks {ids} from the last request. Inspect the saved work, fix outstanding issues and verify the current version. Keep my changes. Ask before retrying anything declined or uncertain.', { ids:ids.join(', ') });
        }
        $('deliveryModeSelect').value = view.recoverable && !state.selectedDetail.remote ? 'steer' : 'input';
        if (view.recoverable && !state.selectedDetail.remote) state.recoveryDraftTask = taskID;
        editor.dispatchEvent(new Event('input'));
      }
      if (currentDetailTab() !== 'chat') setDetailTab('chat');
      opener = editor;
      panel.close();
    };
    footer.append(el('p', '', t('Coder chose these checks. A pass confirms only the recorded observations.')), draft);
    panel.append(header, body, footer);
    document.body.append(panel);
    opener = event.currentTarget;
    panel.addEventListener('close', () => {
      panel.remove();
      if (dialog !== panel) return;
      dialog = null;
      if (opener?.isConnected && taskID === state.selected) opener.focus({preventScroll:true});
      opener = null;
    }, {once:true});
    renderDialog();
    panel.showModal();
    close.focus({ preventScroll:true });
    const firstGap = body.querySelector('.acceptance-item:not([data-state="passed"])') ||
      body.querySelector('.acceptance-item[data-sample]');
    if (firstGap && firstGap.getBoundingClientRect().bottom > body.getBoundingClientRect().bottom) {
      body.scrollTop = firstGap.getBoundingClientRect().top - body.getBoundingClientRect().top;
    }
  }

  function sync(detail) {
    const bar = $('acceptanceBar');
    const resultsBar = $('artifactAcceptanceBar');
    const notice = $('acceptanceNotice');
    const next = getCurrent(detail);
    if (!next || taskID !== detail.task_id) {
      if (dialog) { opener = null; dialog.close(); }
      signature = '';
    }
    view = next;
    taskID = detail?.task_id || '';
    bar.hidden = resultsBar.hidden = !view;
    if (!view) {
      bar.replaceChildren();
      resultsBar.replaceChildren();
      notice.hidden = true;
      notice.replaceChildren();
      return null;
    }
    const thread = state.statuses.get(taskID);
    const runs = state.runs.get(taskID);
    const latest = latestTaskRun(detail, runs?.items);
    // An interrupted attempt can already have useful files and a checklist.
    // Offer the same draft-only recovery as the main chat after a known stop.
    view.recoverable = ['failed','cancelled'].includes(latest?.status) && latest.status === thread?.status;
    view.active = !thread || !runs || !!runs.error || (thread.status !== 'ready' && !view.recoverable) ||
      !!thread.pending?.length || runs.items?.some(cancelableRun);
    // A result without planned rows has a single action next to the
    // answer. Retain the entry point in Results and while still working.
    bar.hidden = !!(view.gap && !view.rows.length && view.finalReply && !view.active);
    const key = [taskID, view.id, view.handoff, view.gap, view.active, view.recoverable, view.status, view.passed, view.finalReply, view.pageUnconfirmed, view.failures.length, view.attempts,
      view.rows.map(row => row.status + row.evidence.length + (row.comparison?.entry || '')).join(','), !!state.editingOperatorMessage,
      !!state.queueingRevision, !!revisionReceipts.pending(detail), document.documentElement.lang].join('/');
    if (key === signature) return view;
    signature = key;
    bar.dataset.state = view.status;
    const meter = el('span', 'acceptance-meter');
    meter.setAttribute('aria-hidden', 'true');
    for (const row of view.rows) {
      const mark = el('span');
      mark.dataset.state = row.status;
      meter.append(mark);
    }
    const text = view.review?.status === 'pending' ? t('Checking independently') :
      view.gap && view.rows.every(row => row.status === 'passed') ? t('Result needs verification') :
      view.handoff && view.status === 'passed' ? t('Handoff checks passed here') :
      view.handoff && view.status === 'pending' ? t('Checking transferred work') : ({
      passed:t('Checks passed'), pending:t('Acceptance checks'), failed:t('Checks failed'),
      blocked:t('Checks blocked'), stale:t('Recheck needed'), missing:t('Evidence not loaded'),
    })[view.status];
    const count = el('span', 'acceptance-score', view.gap && !view.rows.length ? t('Check details') : score(view));
    count.setAttribute('aria-live', 'polite');
    meter.hidden = !view.rows.length;
    bar.replaceChildren(icon(view.status), el('strong', '', text), meter, count, workIcon('next'));
    resultsBar.replaceChildren(...[...bar.children].map(n => n.cloneNode(true)));
    resultsBar.dataset.state = view.status;
    bar.title = resultsBar.title = t('Check details');
    bar.onclick = resultsBar.onclick = notice.onclick = show;
    const scope = view.status === 'passed' && view.sampleIds.length > 0;
    notice.hidden = !!view.active || !view.finalReply || view.status === 'passed' && !scope;
    notice.replaceChildren();
    if (!notice.hidden) {
      const body = el('span', 'acceptance-notice-body');
      if (scope) {
        const ids = view.sampleIds.join(document.documentElement.lang === 'zh-CN' ? '、' : ', ');
        body.append(el('strong', '', t('No full-file comparison in checks {ids}', {ids})));
        let measured = false;
        for (const id of view.sampleIds) {
          const row = view.rows[id - 1];
          const sizes = csvObservations(row).map(({width,csv,label}) => {
            if (!Number.isSafeInteger(width) || csv.unavailable) return label;
            measured = true;
            return t('{width}px · {rows} rows × {cols} columns', {width, rows:csv.data_rows, cols:csv.columns});
          });
          const line = el('span', 'acceptance-scope-line', '#' + id + ' · ' +
            (sizes.length ? [...new Set(sizes)].join(' / ') : row.export_scope || row.goal));
          if (sizes.length) line.classList.add('acceptance-sizes');
          line.dir = 'auto';
          body.append(line);
        }
        if (measured) body.append(el('span', 'acceptance-notice-help', t('Counts exclude the header. Open to check the scope.')));
      } else if (view.gap && (!view.rows.length || view.gap !== 'incomplete')) {
        body.append(el('strong', '', t('Result needs verification')),
          el('span', '', !view.rows.length ? t('Review the evidence and draft a recheck. You decide when to send it.') : verificationNote(view)));
      } else {
        body.append(el('strong', '', t('Checks incomplete · {score}', {score:score(view)})));
        body.append(el('span', '', view.pageUnconfirmed ?
          t('More commands ran after the browser check. The current page is unverified.') :
          t('Check the outstanding items before relying on this answer.')));
      }
      notice.append(workIcon(scope ? 'download' : 'warning'), body, workIcon('next'));
    }
    renderDialog();
    return view;
  }
  return { sync, project, getCurrent };
})();
