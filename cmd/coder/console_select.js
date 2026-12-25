'use strict';

// Keep the actual form controls, value, labels and change handlers. Draw one
// list at a time, including for pickers created after the console starts.
(() => {
  if (document.body.classList.contains('browser-unverified')) return;
  const selector = 'select:not([multiple], [aria-hidden="true"], .hidden), input[data-suggestions]';
  const list = el('div', 'console-select-list');
  list.id = 'consoleSelectList';
  list.tabIndex = -1;
  list.setAttribute('role', 'listbox');
  if (list.showPopover) list.popover = 'manual';
  let menu = null;
  let committing = false;

  // Short explanations live beside each choice. Approval checks remain in
  // the existing permission protocol, never in the presentation layer.
  const modes = {
    plan: ['M4 6h3m4 0h9M4 12h3m4 0h9M4 18h3m4 0h9', t('Review and plan without edits.')],
    ask: ['M12 3 4 6v6q0 5 8 9 8-4 8-9V6zM9 12l2 2 4-4', t('Ask before file edits or commands.')],
    auto: ['M13 2 4 14h7l-1 8 10-12h-8z', t('Allow routine steps. Ask about risks.')],
    yolo: ['M12 4 2 21h20L12 4ZM12 10v4m0 3h.01', t('Skip prompts even for risky actions.')],
    '': ['M4 7h4m4 0h8M4 17h8m4 0h4M8 4v6m8 4v6', t('Use the service’s permission settings.')],
  };
  const delivery = {
    input: ['M3 6h13M3 12h7m-7 6h7m7-8v10m-4-4 4 4 4-4', t('Send after the current reply finishes.')],
    steer: ['M3 8h6a8 8 0 0 1 8 8v4m-4-4 4 4 4-4M3 14h5', t('Guide this turn or queue for the next.')],
  };

  function eligible(field) {
    return field instanceof HTMLElement && field.matches(selector) && (!(field instanceof HTMLSelectElement) || field.size <= 1) && !field.matches(':disabled, [readonly]');
  }

  // Polls can change the active task or its permission while the menu is
  // open. Require a fresh choice against the new value in that case.
  function currentField() {
    const { field, task, initialValue } = menu;
    return field.isConnected && eligible(field) && task === state.selected && field.value === initialValue;
  }

  function close(restoreFocus = false) {
    if (!menu) return;
    const { field, observer, frame } = menu;
    menu = null;
    cancelAnimationFrame(frame);
    observer.disconnect();
    field.setAttribute('aria-expanded', 'false');
    field.removeAttribute('aria-controls');
    field.removeAttribute('aria-activedescendant');
    list.removeAttribute('aria-activedescendant');
    list.remove();
    list.replaceChildren();
    if (restoreFocus && field.isConnected) field.focus({ preventScroll: true });
  }

  // The trigger can move while the answer grows or a phone keyboard opens.
  // Check its geometry only while open, and write styles only when it moves.
  function position() {
    const { field } = menu;
    const rect = field.getBoundingClientRect();
    if (!list.isConnected || !rect.width || !currentField()) {
      close();
      return;
    }
    const view = window.visualViewport;
    const x = view?.offsetLeft || 0, y = view?.offsetTop || 0;
    const width = view?.width || window.innerWidth, height = view?.height || window.innerHeight;
    if (rect.bottom < y || rect.top > y + height || rect.right < x || rect.left > x + width) {
      close();
      return;
    }
    const geometry = [rect.left, rect.top, rect.width, rect.height, x, y, width, height].join(',');
    if (geometry !== menu.geometry) {
      menu.geometry = geometry;
      const above = rect.top - y - 14, below = y + height - rect.bottom - 14;
      const up = above > below;
      const size = Math.min(width - 16, Math.max(menu.rich ? 324 : 224, rect.width));
      list.style.width = size + 'px';
      list.style.left = Math.max(x + 8, Math.min(rect.left, x + width - size - 8)) + 'px';
      list.style.maxHeight = Math.min(380, Math.max(above, below, 0)) + 'px';
      list.style.top = (up ? rect.top - 6 : rect.bottom + 6) + 'px';
      list.style.transform = up ? 'translateY(-100%)' : '';
      reveal();
    }
    menu.frame = requestAnimationFrame(position);
  }

  function reveal() {
    const current = menu.active;
    if (!current) return;
    // scrollIntoView can also scroll the page and move the original trigger.
    const top = current.offsetTop - 5, end = current.offsetTop + current.offsetHeight + 5;
    if (top < list.scrollTop) list.scrollTop = top;
    else if (end > list.scrollTop + list.clientHeight) list.scrollTop = end - list.clientHeight;
  }

  function highlight(row) {
    menu.active?.classList.remove('is-active');
    menu.active = row;
    const focus = menu.editable ? menu.field : list;
    if (!row) return focus.removeAttribute('aria-activedescendant');
    row.classList.add('is-active');
    focus.setAttribute('aria-activedescendant', row.id);
    reveal();
  }

  function populate() {
    const { field, source, editable, rich } = menu;
    const filter = editable && menu.filter ? field.value.toLocaleLowerCase() : '';
    const rows = [];
    const options = [];
    let current;
    for (const option of source.options) {
      if (option.hidden || option.parentElement.hidden || (editable && option.disabled)) continue;
      const label = editable ? option.value : option.label;
      if (filter && !label.toLocaleLowerCase().includes(filter)) continue;
      const row = el('div', 'console-select-row');
      row.id = 'consoleSelectItem' + rows.length;
      row.dataset.value = option.value;
      row.setAttribute('role', 'option');
      const checked = editable ? option.value === field.value : option.selected;
      row.setAttribute('aria-selected', String(checked));
      const disabled = option.matches(':disabled');
      if (disabled) row.setAttribute('aria-disabled', 'true');
      const text = el('span', 'console-select-copy');
      text.append(el('span', 'console-select-label', label));
      if (rich && Object.hasOwn(rich, option.value)) {
        const [path, summary] = rich[option.value];
        const icon = workIcon('check');
        icon.firstElementChild.setAttribute('d', path);
        icon.classList.add('console-select-symbol');
        row.append(icon);
        if (option.value === 'yolo') row.classList.add('is-risk');
        const hint = disabled && option.value === 'steer' ? t('Unavailable in remote workspaces.') : summary;
        text.append(el('span', 'console-select-hint', hint));
      }
      row.append(text);
      if (checked) {
        const check = workIcon('check');
        check.classList.add('console-select-check');
        row.append(check);
        if (!disabled) current = row;
      }
      if (!disabled) options.push(row);
      rows.push(row);
      menu.values.set(row, option);
    }
    if (!rows.length) return close(!editable);
    list.replaceChildren(...rows);
    menu.options = options;
    // Worker and model suggestions can be replaced while navigating.
    const active = options.find(row => row.dataset.value === menu.active?.dataset.value);
    highlight(active || (editable ? null : current || options[0]));
  }

  function choose(row) {
    if (!menu || !row) return;
    const { field, editable, source } = menu;
    const option = menu.values.get(row);
    // A task switch or a refreshed list must not retarget a stale click.
    if (!currentField() || !field.getClientRects().length ||
        !option || !source.contains(option) || option.value !== row.dataset.value) return close();
    if (option.matches(':disabled') || row.hasAttribute('aria-disabled')) return;
    const changed = editable ? field.value !== option.value : !option.selected;
    if (editable) field.value = option.value;
    else field.selectedIndex = option.index;
    close(true);
    if (changed) {
      committing = true;
      try {
        field.dispatchEvent(new Event('input', { bubbles: true }));
        field.dispatchEvent(new Event('change', { bubbles: true }));
      } finally { committing = false; }
    }
  }

  function open(field, filter = false) {
    close();
    const editable = field instanceof HTMLInputElement;
    const source = editable ? document.getElementById(field.dataset.suggestions) : field;
    if (!source?.options.length) return;
    const permission = field.id === 'approvalModeSelect' || field.name === 'approval_mode';
    const rich = permission ? modes : field.id === 'deliveryModeSelect' ? delivery : null;
    const observer = new MutationObserver(records => {
      // Re-applying the same disabled state during a stream is a no-op.
      if (records.some(r => r.type !== 'attributes' || r.oldValue !== r.target.getAttribute(r.attributeName))) populate();
    });
    menu = { field, source, editable, filter, rich, observer, task: state.selected, initialValue: field.value, values: new WeakMap() };
    list.setAttribute('aria-label', field.getAttribute('aria-label') ||
      field.labels?.[0]?.firstChild?.textContent.trim() || t('Options'));
    list.classList.toggle('is-rich', !!rich);
    list.classList.remove('by-keyboard');
    // Keep popovers nested in their owner so choosing a value doesn't dismiss
    // Task options, and a modal dialog's contents remain interactive.
    const host = field.closest('dialog, [popover], #studioBody') || document.body;
    host.append(list);
    if (list.showPopover) list.showPopover();
    list.scrollTop = 0;
    position();
    if (!menu) return;
    populate();
    if (!menu) return;
    observer.observe(source, {
      childList: true, subtree: true, characterData: true, attributeOldValue: true,
      attributeFilter: ['disabled', 'label', 'value', 'hidden'],
    });
    field.setAttribute('aria-expanded', 'true');
    field.setAttribute('aria-controls', list.id);
    if (!editable) list.focus({ preventScroll: true });
  }

  function navigate(key) {
    const { options, active } = menu;
    if (!options.length) return;
    const i = options.indexOf(active), last = options.length - 1;
    if (key === 'Home') return highlight(options[0]);
    if (key === 'End') return highlight(options[last]);
    if (key === 'ArrowDown') return highlight(options[Math.min(i + 1, last)]);
    if (key === 'ArrowUp') return highlight(options[i < 0 ? last : Math.max(0, i - 1)]);
    const now = performance.now();
    menu.prefix = (now - menu.typed < 700 ? menu.prefix : '') + key.toLocaleLowerCase();
    menu.typed = now;
    const match = options.find(row => row.querySelector('.console-select-label').textContent.toLocaleLowerCase().startsWith(menu.prefix));
    if (match) highlight(match);
  }

  document.addEventListener('keydown', event => {
    if (event.isComposing || event.keyCode === 229 || event.metaKey || event.ctrlKey) return;
    const { key, target } = event;
    const arrows = key === 'ArrowDown' || key === 'ArrowUp';
    if (menu && (target === list || target === menu.field)) {
      if (key === 'Tab') return close(true);
      if (key === 'Escape') close(true);
      else if (key === 'Enter' || (key === ' ' && !menu.editable)) {
        if (!menu.active && menu.editable) return close();
        choose(menu.active);
      } else if (arrows || (!menu.editable && (key === 'Home' || key === 'End' || key.length === 1))) {
        list.classList.add('by-keyboard');
        navigate(key);
      } else return;
    } else if (eligible(target) && (arrows || (target instanceof HTMLSelectElement &&
        (key === 'Enter' || key === ' ' || key === 'Home' || key === 'End' || key.length === 1)))) {
      if (event.repeat) return event.preventDefault();
      open(target);
      if (menu) {
        list.classList.add('by-keyboard');
        if (menu.editable || (!arrows && key !== 'Enter' && key !== ' ')) navigate(key);
      }
    } else return;
    event.preventDefault();
    event.stopPropagation();
  }, true);

  document.addEventListener('pointerdown', event => {
    if (menu && !list.contains(event.target) && event.target !== menu.field) close();
  }, true);
  document.addEventListener('mousedown', event => {
    if (event.button === 0 && eligible(event.target) && event.target instanceof HTMLSelectElement) event.preventDefault();
  }, true);
  document.addEventListener('click', event => {
    const field = event.target;
    if (!eligible(field)) return;
    if (field instanceof HTMLSelectElement) {
      event.preventDefault();
      if (menu?.field === field) return close(true);
    }
    open(field);
  }, true);
  document.addEventListener('focusin', event => {
    if (menu && event.target !== menu.field && !list.contains(event.target)) close();
  });
  document.addEventListener('input', ({ target }) => {
    if (!committing && target instanceof HTMLInputElement && eligible(target) && document.activeElement === target) open(target, true);
  });
  list.addEventListener('mousedown', event => event.preventDefault());
  list.addEventListener('pointermove', () => list.classList.remove('by-keyboard'));
  list.addEventListener('click', event => {
    event.stopPropagation();
    const row = event.target.closest('[role=option]');
    if (row) choose(row);
  });
  window.addEventListener('blur', () => close());

  // Editable fields retain free text. Keep native datalists as a fallback
  // when enhancement is unavailable, never display both popups at once.
  for (const input of document.querySelectorAll('input[list]')) {
    if (!input.list) continue;
    input.dataset.suggestions = input.getAttribute('list');
    input.removeAttribute('list');
    input.setAttribute('role', 'combobox');
    input.setAttribute('aria-autocomplete', 'list');
    input.setAttribute('aria-expanded', 'false');
    input.autocomplete = 'off';
  }
  document.documentElement.classList.add('custom-selects');
})();
