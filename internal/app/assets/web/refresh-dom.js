const routes = new WeakMap();
const templates = new WeakMap();
const liveNodes = new WeakMap();
const baselines = new WeakMap();

const earlyEdits = new WeakSet();
const editable = 'input:not([type="button"], [type="submit"], [type="reset"], [type="hidden"]), textarea, select, [contenteditable="true"]';

document.addEventListener('input', event => {
  if (event.target.matches?.(editable) && !baselines.has(event.target)) earlyEdits.add(event.target);
}, true);

export function editorActive(scope) {
  const active = scope.ownerDocument.activeElement;
  return scope.contains(active) && active.matches(editable) ||
    Boolean(scope.querySelector('.select-trigger[aria-expanded="true"]'));
}

export function setText(node, text) {
  text = String(text ?? '');
  if (node.textContent !== text) node.textContent = text;
}

// A readback can update clean inputs without overwriting edits made since the last read.
export function syncValue(control, value, force = false) {
  const property = control.type === 'checkbox' || control.type === 'radio' ? 'checked' : 'value';
  const next = property === 'checked' ? Boolean(value) : String(value ?? '');
  const previous = baselines.get(control);
  const dirty = previous === undefined ? earlyEdits.has(control) : control[property] !== previous;
  if (!force && dirty && control[property] !== next) {
    if (previous === undefined) baselines.set(control, next);
    return false;
  }
  if (control[property] !== next) control[property] = next;
  earlyEdits.delete(control);
  baselines.set(control, control[property]);
  return true;
}

export function syncOptions(select, values) {
  const snapshot = option => [option.value, option.text, option.disabled, option.getAttribute('label')];
  const before = Array.from(select.options, snapshot);
  const after = values.map(snapshot);
  if (JSON.stringify(before) === JSON.stringify(after)) return;
  const current = select.value;
  syncList(select, values, option => option.value, option => option, (live, option) => {
    setText(live, option.text);
    live.disabled = option.disabled;
    const label = option.getAttribute('label');
    if (live.getAttribute('label') !== label) {
      if (label === null) live.removeAttribute('label');
      else live.label = label;
    }
  });
  if (values.some(option => option.value === current)) select.value = current;
  else if (baselines.get(select) === current) baselines.set(select, select.value);
}

// The container contains only rows from this list. A row's handlers and controls
// stay attached while its data changes.
export function syncList(container, items, key, create, update) {
  const desired = new Map(items.map(item => [String(key(item)), item]));
  const rows = new Map();
  for (const row of container.children) rows.set(row.dataset.refreshKey ?? row.value, row);
  for (const [id, row] of rows) {
    if (!desired.has(id)) row.remove();
  }
  let position = container.firstElementChild;
  for (const [id, item] of desired) {
    let row = rows.get(id);
    if (!row) {
      row = create(item);
      row.dataset.refreshKey = id;
    }
    if (row !== position) container.insertBefore(row, position);
    position = row.nextElementSibling;
    update(row, item);
  }
}

function identity(node) {
  if (node.nodeType !== Node.ELEMENT_NODE) return '';
  if (node.id) return 'id:' + node.id;
  if (node.classList.contains('sms-card')) {
    const message = node.querySelector('details[id^="message-"]');
    if (message) return 'sms:' + message.id;
  }
  if (node.classList.contains('client-card')) {
    const mac = node.textContent.match(/(?:[a-f\d]{2}:){5}[a-f\d]{2}/i);
    if (mac) return 'client:' + mac[0].toLowerCase();
  }
  if (node.tagName === 'OPTION') return 'option:' + node.value;
  if (node.matches(editable) && node.name) return 'field:' + node.name + ':' + node.type;
  if (node.dataset.submit) return 'form:' + node.dataset.submit;
  if (/^(nav:|adv:group:|sms:filter:)/.test(node.dataset.action || '')) return 'action:' + node.dataset.action;
  return '';
}

function kind(node) {
  const id = identity(node);
  const structuralClass = node.classList?.[0];
  return node.nodeName + ':' + (id || (/^(panel|card|field|list|row|actions|advanced|section|stat|nav|segment|button)(-|$)/.test(structuralClass || '') ? structuralClass : ''));
}

function track(template, live) {
  liveNodes.set(template, live);
  if (live.nodeType === Node.ELEMENT_NODE) templates.set(live, template);
}

function recordChildren(template, live) {
  if (!live) return;
  track(template, live);
  for (let i = 0; i < template.childNodes.length; i++) {
    recordChildren(template.childNodes[i], live.childNodes[i]);
  }
}

function patchAttributes(live, before, after) {
  const dirty = live.dataset.dirty === 'true' || earlyEdits.has(live) || live.ownerDocument.activeElement === live;
  const changedValue = ('value' in before) && before.value !== live.value;
  const changedCheck = ('checked' in before) && before.checked !== live.checked;
  const keepOpen = before.tagName === 'DETAILS' && live.open !== before.open;
  const names = new Set([...before.getAttributeNames(), ...after.getAttributeNames()]);
  for (const attr of names) {
    const previous = before.getAttribute(attr);
    const next = after.getAttribute(attr);
    if (previous === next || (attr === 'open' && keepOpen)) continue;
    if (attr === 'class') {
      // The controls and icons added by monitor.js have their own classes.
      const old = new Set(before.classList);
      const current = new Set(after.classList);
      for (const name of old) if (!current.has(name)) live.classList.remove(name);
      for (const name of current) if (!old.has(name)) live.classList.add(name);
      continue;
    }
    if (attr === 'value' && (dirty || changedValue)) continue;
    if (attr === 'checked' && (dirty || changedCheck)) continue;
    if (next == null) live.removeAttribute(attr);
    else if (live.getAttribute(attr) !== next) live.setAttribute(attr, next);
    if (live.tagName === 'INPUT') {
      if (attr === 'checked') live.checked = after.checked;
      if (attr === 'value' && live.type !== 'file') live.value = after.value;
    }
  }
}

function patchNode(live, before, after) {
  if (!live?.isConnected) return;
  if (live.nodeType === Node.TEXT_NODE || live.nodeType === Node.COMMENT_NODE) {
    if (before.data !== after.data && live.data !== after.data) live.data = after.data;
    return;
  }
  if (live.nodeType !== Node.ELEMENT_NODE) return;
  patchAttributes(live, before, after);
  if (live.dataset.refreshContent === 'custom' || live.matches('button[data-busy-html]')) return;
  const isSelect = live.tagName === 'SELECT';
  const isTextarea = live.tagName === 'TEXTAREA';
  const preserve = (isSelect || isTextarea) &&
    (live.dataset.dirty === 'true' || live.ownerDocument.activeElement === live || live.value !== before.value);
  const previous = preserve ? live.value : null;
  patchChildren(live, before, after);
  if (isSelect || isTextarea) {
    const value = previous ?? after.value;
    if (live.value !== value) live.value = value;
  }
}

function patchChildren(parent, before, after) {
  const old = Array.from(before.childNodes);
  const existing = old.map(node => liveNodes.get(node));
  const tail = existing.findLast(node => node?.parentNode === parent)?.nextSibling ?? null;
  const groups = new Map();
  for (const node of old) {
    const key = kind(node);
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key).push(node);
  }
  const ordered = [];
  for (const node of after.childNodes) {
    const previous = groups.get(kind(node))?.shift();
    if (!previous) {
      const live = node.cloneNode(true);
      recordChildren(node, live);
      ordered.push(live);
      continue;
    }
    const live = liveNodes.get(previous);
    if (live) track(node, live);
    patchNode(live, previous, node);
    // Some native nodes are intentionally moved into a custom section.
    if (live?.parentNode === parent) ordered.push(live);
  }
  for (const unmatched of groups.values()) {
    for (const node of unmatched) liveNodes.get(node)?.remove();
  }
  const tracked = new Set(ordered);
  let next = tail?.parentNode === parent ? tail : null;
  for (let i = ordered.length - 1; i >= 0; i--) {
    const node = ordered[i];
    if (node.parentNode !== parent) parent.insertBefore(node, next);
    else if (next && tracked.has(next)) {
      let following = node.nextSibling;
      while (following && !tracked.has(following)) following = following.nextSibling;
      if (following !== next) {
        if (parent.moveBefore) parent.moveBefore(node, next);
        else parent.insertBefore(node, next);
      }
    }
    next = node;
  }
}

// Normalize before recording nodes so in-place updates keep the cards and their controls.
function expandSettingsCards(view) {
  const cards = view.querySelectorAll(`.advanced-stack > details:is(
    #advanced-wifi-radio, #advanced-wifi-security, #advanced-wifi-power, #advanced-mac,
    #advanced-lan, #advanced-ddns, #advanced-system, #advanced-password,
    #advanced-information, #advanced-reboot, #advanced-logs)`);
  for (const card of cards) {
    const summary = card.querySelector(':scope > summary');
    if (!summary) continue;
    const section = document.createElement('section');
    const heading = document.createElement('h2');
    for (const attr of card.attributes) {
      if (attr.name !== 'open') section.setAttribute(attr.name, attr.value);
    }
    heading.className = 'zte-section-title zte-settings-title';
    summary.querySelector(':scope > .disclosure-chevron')?.remove();
    heading.append(...summary.childNodes);
    summary.replaceWith(heading);
    section.append(...card.childNodes);
    card.replaceWith(section);
  }
  const stack = view.querySelector('.advanced-stack > #advanced-system')?.parentElement;
  if (!stack) return;
  const controls = document.createElement('div');
  controls.id = 'zte-device-settings-controls';
  const device = document.createElement('div');
  device.id = 'zte-device-settings-device';
  controls.className = device.className = 'zte-device-settings-column';
  for (const card of [...stack.children]) {
    (card.id === 'advanced-information' ? device : controls).append(card);
  }
  stack.append(controls, device);
}

function normalizeConsole(view) {
  for (const node of view.querySelectorAll('#more-sheet, .mobile-navigation, .navigation-glass-planes')) node.remove();
  for (const node of view.querySelectorAll('.glass')) node.classList.remove('glass');
  if (view.id === 'app') {
    for (const [input, output] of [['topbar', 'zte-console-header'], ['sidebar', 'zte-console-sidebar'], ['main', 'zte-console-main']]) {
      const shell = view.querySelector(':scope > .' + input);
      if (!shell) continue;
      // The renderer still uses .main to lock form controls during writes.
      if (input !== 'main') shell.classList.remove(input);
      shell.classList.add(output);
    }
    for (const node of view.querySelectorAll('.zte-console-sidebar > :is(.nav-caption, footer), .zte-console-header .brand small')) node.remove();
  }
  const page = view.id === 'page-content' ? view : view.querySelector('#page-content');
  if (!page) return;
  for (const details of page.querySelectorAll('details[open]')) details.open = false;
  const atCommand = page.querySelector('textarea#at-command');
  if (atCommand) {
    const input = document.createElement('input');
    input.type = 'text';
    for (const {name, value} of atCommand.attributes) input.setAttribute(name, value);
    input.defaultValue = atCommand.defaultValue;
    input.autocomplete = 'off';
    input.autocapitalize = 'off';
    atCommand.replaceWith(input);
    const response = page.querySelector('.at-panel > #at-response');
    if (response?.previousElementSibling?.matches('h3')) {
      const result = document.createElement('section');
      result.className = 'zte-device-workspace-section zte-at-section zte-at-result';
      response.before(result);
      result.append(result.previousElementSibling, response);
    }
    const instructions = page.querySelector('.form-grid:has(.at-panel) > .info-panel');
    if (instructions) {
      const section = document.createElement('section');
      section.className = 'zte-device-workspace-section zte-at-section';
      section.append(...instructions.querySelectorAll(':scope > p, :scope > .at-examples'));
      instructions.append(section);
    }
  }
  const forward = page.querySelector('form[data-submit="save-forward"]');
  if (forward) {
    const [sms, message] = forward.querySelectorAll(':scope > .form-panel');
    if (sms && message) {
      const formActions = forward.querySelector(':scope > .form-actions');
      message.querySelector(':scope > h2')?.remove();
      sms.append(...message.childNodes);
      if (formActions) sms.append(formActions);
      message.remove();
      sms.classList.add('zte-forward-card');
    }
  }
  page.querySelector('#form-apn .advanced-fields')?.classList.add('zte-apn-fields');
  const summary = page.querySelector(':scope > .network-summary');
  page.toggleAttribute('data-zte-overview', Boolean(summary));
  if (!summary) return;
  for (const node of page.querySelectorAll(':scope > :is(.network-summary, .stats-grid, .quick-grid)')) node.remove();
  if (document.documentElement.dataset.deviceFirmware === 'zte-u30air') {
    page.querySelector(':scope > .details.panel')?.remove();
  }
}

export function updateNativeHTML(target, html) {
  if (target.namespaceURI === 'http://www.w3.org/2000/svg' && html.includes('<feDisplacementMap')) return;
  const root = target.closest('#app');
  if (!root || !target.isConnected) {
    target.innerHTML = html;
    return;
  }
  const route = location.pathname + location.hash;
  const before = templates.get(target);
  const view = target.cloneNode(false);
  view.innerHTML = html;
  normalizeConsole(view);
  if (target.id === 'page-content') target.toggleAttribute('data-zte-overview', view.hasAttribute('data-zte-overview'));
  expandSettingsCards(view);
  const sameView = before && routes.get(root) === route && (target !== root ||
    Boolean(before.querySelector('#page-content')) === Boolean(view.querySelector('#page-content')));
  // The native busy state replaces the button's children directly. Its explicit
  // restore must rebuild those children even when the saved template is unchanged.
  if (sameView && !target.matches('button[data-busy-html]')) {
    if (before.isEqualNode(view)) return;
    if (target.dataset.refreshContent !== 'custom') patchChildren(target, before, view);
  } else {
    delete target.dataset.refreshContent;
    target.replaceChildren(...Array.from(view.childNodes, node => node.cloneNode(true)));
    recordChildren(view, target);
  }
  if (before && target !== root) {
    // Native setters can target #app or only part of a page. Keep the
    // enclosing template current so subsequent renders use the same nodes.
    before.replaceChildren(...view.childNodes);
    track(before, target);
  } else {
    track(view, target);
  }
  routes.set(root, route);
}
