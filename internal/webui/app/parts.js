// Pieces that more than one page uses.
import { el, watch, when } from './dom.js';
import { tree } from './markdown.js';
import { clock, draft, path, press, today } from './store.js';

export const claude = 'claude';

export function time(iso) {
  const at = () => iso() ? new Date(iso()) : null;
  return el('time', { datetime: iso, title: () => at()?.toLocaleString() }, () => {
    const d = at();
    return !d ? '' : d.toDateString() === today.value ? clock(d) : d.getMonth() + 1 + '/' + d.getDate() + ' ' + clock(d);
  });
}

// The round mark of an agent: its first letter in a color that depends on its name.
function tint(name) {
  if (name === claude) return 0;
  let h = 0x811c9dc5;
  for (const c of name) h = Math.imul(h ^ c.codePointAt(0), 0x01000193) >>> 0;
  return 1 + h % 5;
}

export const mark = (name, small = false) => el('span', { 'aria-hidden': 'true', class: () => 'mark' + (small ? ' small' : '') + ' t' + tint(name()) },
  () => name().slice(0, 1).toUpperCase());

export const link = (key, attrs, ...children) => el('a', { ...attrs, href: typeof key === 'function' ? () => path(key()) : path(key) }, ...children);

const made = ([tag, attrs, ...inside]) => el(tag, attrs, ...inside.map(n => typeof n === 'string' ? n : made(n)));

// prose shows Markdown. The same text leaves the elements, and what is selected in them, alone.
export function prose(text) {
  const node = el('div', { class: 'prose' });
  let last;
  watch(() => {
    const now = text() ?? '';
    if (now === last) return;
    last = now;
    node.replaceChildren(...tree(now).map(n => typeof n === 'string' ? n : made(n)));
  });
  return node;
}

// button asks first where that is given. fields and ask are read when it is pressed.
export const button = (label, key, { fields = () => ({}), ask = () => '', done, ...attrs } = {}) =>
  el('button', { type: 'button', ...attrs, onclick: async () => { if (await press(key(), fields(), ask())) done?.(); } }, label);

export const empty = (...text) => el('p', { class: 'empty' }, ...text);
export const loading = () => el('p', { class: 'empty late' }, '読み込んでいます');

// fold is a details element that stays as the human left it.
export function fold(name, title, start, ...children) {
  const s = draft('fold:' + name);
  const open = () => s.value ?? start();
  const node = el('details', { open, ontoggle: () => { if (node.open !== open()) s.value = node.open; } }, el('summary', null, title), ...children);
  return node;
}

export const stopped = at => when(() => !!at(), on => on && el('div', { class: 'banner' },
  el('span', null, time(at), ' から、すべてのやり取りを止めています。'), button('再開する', () => '/resume')));
