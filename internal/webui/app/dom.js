// Real elements that follow signals. There is no virtual DOM: an effect writes the one text or
// attribute that depends on a value. Strings only ever become text nodes and attributes.
import { effect, signal, untracked } from './vendor/signals-core.mjs';

// Everything made while a scope is open ends with that scope.
let owner = null;

export function scope(build) {
  const outer = owner, mine = owner = [];
  try {
    return [untracked(build), () => { for (const end of mine.splice(0).reverse()) end(); }];
  } finally { owner = outer; }
}

export const cleanup = end => { owner.push(end); };
export const watch = run => cleanup(effect(run));
export const same = (a, b) => a === b || JSON.stringify(a) === JSON.stringify(b);

function set(node, name, value) {
  if (name === 'value') {
    if (node.value !== value) node.value = value;
  } else if (value === false || value == null) {
    node.removeAttribute(name);
  } else {
    const text = value === true ? '' : String(value);
    if (node.getAttribute(name) !== text) node.setAttribute(name, text);
  }
}

// el makes an element. An attribute or a child that is a function follows the signals it reads;
// onX is a listener.
export function el(tag, attrs, ...children) {
  const node = document.createElement(tag);
  for (const [name, value] of Object.entries(attrs ?? {})) {
    if (name.startsWith('on')) node.addEventListener(name.slice(2), value);
    else if (typeof value === 'function') watch(() => set(node, name, value()));
    else set(node, name, value);
  }
  for (const child of children.flat()) {
    if (child == null || child === false) continue;
    if (typeof child !== 'function') { node.append(child); continue; }
    const text = document.createTextNode('');
    watch(() => {
      const now = String(child() ?? '');
      if (text.data !== now) text.data = now;
    });
    node.append(text);
  }
  return node;
}

function region() {
  const all = document.createDocumentFragment(), start = document.createComment(''), end = document.createComment('');
  all.append(start, end);
  return { all, start, end };
}

// when shows what build makes for the current key, and makes it anew only when the key changes.
export function when(key, build) {
  const { all, start, end } = region();
  let last = region, drop = () => {};
  cleanup(() => drop());
  watch(() => {
    const now = key();
    if (now === last) return;
    last = now;
    drop();
    while (start.nextSibling !== end) start.nextSibling.remove();
    let made;
    [made, drop] = scope(() => build(now));
    end.before(...[made].flat().filter(Boolean));
  });
  return all;
}

// each keeps one element for every id. Rows that are gone are removed and their effects ended, rows
// that changed get their new value, and the others are not touched.
export function each(items, id, build) {
  const { all, start } = region(), rows = new Map();
  cleanup(() => rows.forEach(row => row.drop()));
  watch(() => {
    const list = items() ?? [], ids = new Set(list.map(id));
    for (const [key, row] of rows) {
      if (ids.has(key)) continue;
      row.drop();
      row.node.remove();
      rows.delete(key);
    }
    let before = start;
    for (const item of list) {
      const key = id(item);
      let row = rows.get(key);
      if (!row) {
        const value = signal(item), [node, drop] = scope(() => build(() => value.value));
        rows.set(key, row = { value, node, drop });
      } else if (!same(row.value.peek(), item)) {
        row.value.value = item;
      }
      if (before.nextSibling !== row.node) {
        const focus = row.node.contains(document.activeElement) ? document.activeElement : null;
        before.after(row.node);
        focus?.focus({ preventScroll: true });
      }
      before = row.node;
    }
  });
  return all;
}
