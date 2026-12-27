'use strict';

// Inherited rows are display provenance for keyedOperatorPrompts only. An
// ancestor's queue may never be shown, edited or cancelled from a child.
function taskOperatorMessages(detail = state.selectedDetail) {
  return (detail?.operator_messages || []).filter(row => row && (row.task
    ? row.task === detail.task_id : !detail.branch_source_task_id));
}

// A branch keeps its own snapshot at the fork point. Resolve the original
// turn number only from the source's snapshot list, never the child's list.
function branchLinks(detail, tasks) {
  if (!detail?.task_id) return [];
  const children = tasks.filter(item => item.branch_source_task_id === detail.task_id);
  if (!children.length) return [];
  const versions = filePreview.versions(detail);
  const turns = new Map(versions.map((s, i) => [s.boundary_entry, versions.length - i]));
  return children.map(item => ({
    id: item.task_id, title: taskLabel(item), turn: turns.get(item.branch_boundary_entry),
  }));
}

function renderBranchLineage(detail) {
  const box = $('branchLineage');
  const id = detail?.task_id;
  const source = detail?.branch_source_task_id;
  const children = branchLinks(detail, state.tasks);
  const copies = fileHandoffLinks(detail, state.tasks, agentHosts.serviceID());
  const projects = gitProject.links(detail);
  if (!id || (!source && !children.length && !copies.length && !projects.length)) {
    $('branchChoices')?.close();
    box.classList.add('hidden');
    box.replaceChildren();
    delete box.dataset.links;
    return;
  }
  const parent = state.tasks.find(item => item.task_id === source);
  const label = parent && taskLabel(parent);
  const start = source && detail.artifacts?.patch?.available && !detail.artifacts.patch.empty &&
    filePreview.versions(detail).some(s => s.boundary_entry === detail.branch_boundary_entry);
  const key = JSON.stringify([id, source, label, start, children, copies, projects, document.documentElement.lang]);
  // Keep keyboard focus and scroll position during background polling.
  if (box.dataset.links === key) return;
  box.dataset.links = key;
  box.replaceChildren();
  box.classList.remove('hidden');
  const button = (caption, title, action) => {
    const b = el('button', 'ghost small', caption);
    b.type = 'button';
    b.title = title;
    b.addEventListener('click', () => {
      if (state.selectedDetail?.task_id === id && state.selected === id) action();
    });
    box.append(b);
    return b;
  };
  if (projects.length === 1) {
    const project = projects[0];
    button(project.host, project.title, () => selectTask(project.id)).classList.add('git-related');
  } else if (projects.length) {
    const caption = t('Cloud tasks ({count})', {count:projects.length});
    button(caption, caption, () => openBranchChoices(id, projects, caption)).setAttribute('aria-haspopup','dialog');
  }
  if (source) {
    const title = t('Branched from {title}', { title: label || source.slice(0, 12) });
    button(t('Source task'), title, () => selectTask(source)).classList.add('branch-jump');
    if (start) button(t('Branch start'), t('View the files inherited at the branch point.'), studio.showBranchStart).classList.add('branch-start');
  }
  const origin = copies.find(link => link.original);
  const destinations = copies.filter(link => !link.original);
  function fileLink(link, caption, action) {
    const title = link.origin.name + ' · ' + link.title;
    const b = button('', title, action);
    b.classList.add(link.original ? 'handoff-original' : 'handoff-copy');
    b.setAttribute('aria-label', caption + ' · ' + title);
    b.append(el('span', '', caption), workIcon('arrow'));
  }
  if (origin) {
    fileLink(origin, t('Original · {host}', {host:origin.host}), async () => {
      await selectTask(origin.id);
      if (state.selected === origin.id) studio.showFileOrigin(origin.origin);
    });
  }
  if (destinations.length === 1) {
    const copy = destinations[0];
    fileLink(copy, t('Copy · {host}', {host:copy.host}), () => selectTask(copy.id));
  } else if (destinations.length > 1) {
    const caption = t('Copies ({count})', {count:destinations.length});
    button(caption,caption,() => openBranchChoices(id,destinations,caption)).setAttribute('aria-haspopup','dialog');
  }
  if (children.length === 1) {
    const child = children[0];
    const caption = child.turn ? t('Open branch · Turn {number}', { number: child.turn }) : t('Open branch');
    button(caption, t('Branch: {title}', { title: child.title }), () => selectTask(child.id)).classList.add('branch-jump');
  } else if (children.length > 1) {
    const caption = t('Branches ({count})', { count: children.length });
    button(caption, caption, () => openBranchChoices(id, children)).setAttribute('aria-haspopup', 'dialog');
  }
}

function openBranchChoices(id, children, caption) {
  const dialog = el('dialog', 'branch-choices');
  dialog.id = 'branchChoices';
  dialog.setAttribute('aria-labelledby', 'branchHeading');
  const header = el('div', 'studio-line');
  const heading = el('h2', '', caption || t('Open branch'));
  heading.id = 'branchHeading';
  const close = el('button', 'ghost', t('Close'));
  close.type = 'button';
  close.addEventListener('click', () => dialog.close());
  header.append(heading, close);
  dialog.append(header);
  for (const child of children) {
    const button = el('button', 'secondary branch-choice');
    button.type = 'button';
    const turn = child.project ? child.host : child.origin ? child.host + ' · ' + child.origin.name
      : child.turn ? t('From turn {number}', { number: child.turn }) : t('branch');
    button.append(el('strong', '', child.title),
      el('span', 'muted small', turn + ' · ' + child.id.split('~').at(-1).replace(/^task-/, '').slice(0, 8)));
    button.addEventListener('click', () => {
      dialog.close();
      if (state.selected === id && state.selectedDetail?.task_id === id) selectTask(child.id);
    });
    dialog.append(button);
  }
  dialog.addEventListener('close', () => dialog.remove(), { once: true });
  document.body.append(dialog);
  dialog.showModal();
}
