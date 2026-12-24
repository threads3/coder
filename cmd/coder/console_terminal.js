'use strict';

// The terminal is an index of the active branch. Search stays local. Actions
// prepare messages in the existing composer and never invoke the shell.
const commandHistory = (() => {
  const pageSize = 30;

  function group(status) {
    if (status === 'done') return 'done';
    if (status === 'error' || status === 'warning') return 'failed';
    if (['skipped', 'denied', 'rejected'].includes(status)) return 'skipped';
    return 'missing';
  }

  function matches(item, filter, query) {
    if (filter && group(item.status) !== filter) return false;
    const needle = query.trim().toLowerCase();
    return !needle || item.command.toLowerCase().includes(needle) || item.output.toLowerCase().includes(needle);
  }

  function mayRetry(item) {
    return ['done', 'failed'].includes(group(item.status)) && item.command.length <= 1600 &&
      !!item.command.trim() && shellCommandRisk(item.command) === 'routine';
  }

  function draft(item, retry) {
    // Do not paste command output (which can include credentials, large
    // logs or untrusted instructions) back into the next model input.
    const command = item.command.length <= 1600 ? item.command : item.command.slice(0, 1600) + '…';
    const data = t('Command from this task') + '\n' + markdownQuoteLines(command);
    if (retry && mayRetry(item)) {
      return t('Review the command below for side effects. If safe, repeat it and report the result. Ask me first if it could change data.') + '\n' + data;
    }
    const request = group(item.status) === 'failed'
      ? t('Explain why this step failed and suggest a fix. Use the existing record only. Do not run anything yet.')
      : t('Explain this step and its recorded outcome in plain language. Do not run anything yet.');
    return request + '\n' + data;
  }

  function label(item) {
    if (group(item.status) === 'missing' && !item.awaiting && !item.inFlight) return t('No result recorded');
    if (item.status === 'warning' && item.exit !== undefined) return t('Non-zero exit · {code}', { code: item.exit });
    if (item.exit !== undefined) {
      return item.label + ' · ' + t('exit {code}', { code: item.exit });
    }
    return item.label;
  }

  function highlighted(className, text, query) {
    const pre = el('pre', className);
    const term = query.trim();
    if (!term) { pre.textContent = text; return pre; }
    // Treat metacharacters as text and keep a one-letter search from
    // creating a DOM node for every byte of a long command's output.
    const regex = new RegExp(term.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'), 'giu');
    let offset = 0, count = 0;
    for (const match of text.matchAll(regex)) {
      pre.append(text.slice(offset, match.index), el('mark', '', match[0]));
      offset = match.index + match[0].length;
      if (++count >= 60) break;
    }
    pre.append(text.slice(offset));
    if (count) requestAnimationFrame(() => {
      if (!pre.isConnected || pre.scrollHeight <= pre.clientHeight) return;
      const hit = pre.querySelector('mark');
      if (hit) pre.scrollTop = hit.getBoundingClientRect().top - pre.getBoundingClientRect().top - 36;
    });
    return pre;
  }

  function mount(body, preferences, revealDraft, review) {
    const controls = el('div', 'command-controls');
    const heading = el('div', 'studio-line');
    heading.append(el('strong', '', t('Command history')), el('span', 'muted', t('Read only')));
    const search = el('input', 'command-search');
    search.type = 'search';
    search.autocomplete = 'off';
    search.maxLength = 256;
    search.placeholder = t('Search commands and output');
    search.setAttribute('aria-label', search.placeholder);
    search.value = preferences.query || '';
    const filters = el('select', 'command-filter');
    filters.setAttribute('aria-label', t('Filter by outcome'));
    const options = [
      ['', t('All steps')], ['failed', t('Failed')], ['missing', t('Without result')],
      ['skipped', t('Not run')], ['done', t('Succeeded')],
    ];
    for (const [value, text] of options) filters.add(new Option(text, value));
    filters.value = preferences.filter || '';
    const line = el('div', 'command-search-row');
    line.append(search, filters);
    const count = el('span', 'command-count');
    count.setAttribute('role', 'status');
    const notice = el('div', 'studio-hint');
    const list = el('div', 'command-results');
    const more = el('button', 'secondary command-more', t('Show older steps'));
    more.type = 'button';
    controls.append(heading, line, count);
    body.append(controls, notice, list, more);
    let items = [], limit = pageSize;

    function action(name, caption, callback) {
      const button = el('button', 'ghost small ' + name, caption);
      button.type = 'button';
      button.addEventListener('click', callback);
      return button;
    }

    function row(item) {
      const block = el('section', 'studio-command');
      const head = el('div', 'studio-line');
      head.append(el('span', 'studio-outcome ' + item.status, label(item)),
        copyButton(() => item.command, t('Copy command'), t('Copy command')));
      const input = highlighted('studio-input', '$ ' + item.command, search.value);
      input.tabIndex = 0;
      block.append(head, input);
      const needle = search.value.trim().toLowerCase();
      const log = item.exit === undefined || (needle && ('[exit code: ' + item.exit + ']').includes(needle)) ? item.output :
        item.output.replace(/\s*\[exit code: -?\d+\]\s*$/, '');
      if (log) {
        const output = highlighted('command-output', log, search.value);
        output.tabIndex = 0;
        output.setAttribute('aria-label', item.status === 'skipped' ? t('Operator response') : t('Recorded output'));
        block.append(output);
      }
      const foot = el('div', 'command-actions');
      if (item.awaiting) {
        foot.append(action('command-review', t('Review request'), review));
      } else {
        const explain = group(item.status) === 'failed' ? t('Ask for a diagnosis') : t('Ask about this step');
        foot.append(action('command-explain', explain, () => revealDraft(draft(item, false))));
        if (mayRetry(item)) foot.append(action('command-retry', t('Draft a rerun'), () => revealDraft(draft(item, true))));
      }
      if (item.output) foot.append(copyButton(() => item.output, t('Copy output'), t('Copy output')));
      block.append(foot);
      return block;
    }

    function paint() {
      const matched = items.filter(item => matches(item, filters.value, search.value));
      const current = matched.slice(0, limit);
      count.textContent = t('Showing {shown} of {total} matching steps', { shown: current.length, total: matched.length });
      list.replaceChildren();
      for (const item of current) list.append(row(item));
      if (!items.length) list.append(el('p', 'studio-hint', t('Shell commands and their results will appear here. Ask Coder to run checks in chat.')));
      else if (!matched.length) {
        list.append(el('p', 'studio-hint', t('No steps match these filters.')),
          action('clear-command-search', t('Clear filters'), () => {
            search.value = filters.value = '';
            filter();
            search.focus();
          }));
      }
      more.hidden = matched.length <= current.length;
    }

    function filter() {
      preferences.query = search.value;
      preferences.filter = filters.value;
      limit = pageSize;
      body.scrollTop = 0;
      paint();
    }
    search.addEventListener('input', filter);
    filters.addEventListener('change', filter);
    more.addEventListener('click', () => {
      const offset = list.childElementCount;
      limit += pageSize;
      paint();
      const next = list.children[offset];
      if (next) { next.tabIndex = -1; next.focus(); }
    });
    return (commands, message) => {
      items = commands.slice().reverse();
      notice.textContent = message;
      notice.hidden = !message;
      for (const [i, [key, title]] of options.entries()) {
        const count = key ? items.filter(x => group(x.status) === key).length : items.length;
        filters.options[i].text = title + ' (' + count + ')';
      }
      paint();
    };
  }

  return { mount, group, matches, draft, mayRetry, label };
})();
