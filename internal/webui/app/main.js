// The mailbox pages: letters, board, agents. Moving between them changes the address and the
// elements, never the document.
import { effect } from './vendor/signals-core.mjs';
import { el, scope, watch, when } from './dom.js';
import { about, accept, beforeLeaving, go, isLearned, lastOf, load, outdated, parse, path, places, problem, read, route, save, stale, tick, wide } from './store.js';
import { chosen, inbox, news, noteSeen, talk, toLast } from './inbox.js';
import { board, post } from './board.js';
import { agentsPage } from './agents.js';
import { link } from './parts.js';

const main = document.querySelector('main');
const first = JSON.parse(document.getElementById('first').textContent);
accept(route.peek(), first);

const tabs = { inbox: ['', '受信箱'], board: ['/board', '掲示板'], agents: ['/agents', '相手と設定'] };
const pages = { inbox, board, agents: agentsPage };

// A tab leads back to where it was left, and from there to its start.
const tab = ([name, [start, title]]) => link(() => route.value.tab === name ? start : lastOf.value[name] ?? start, { 'aria-current': () => route.value.tab === name && 'page' }, title);

scope(() => {
  watch(noteSeen);
  watch(() => {
    const n = route.value.page === 'inbox' ? news() : 0;
    document.title = (n ? '(' + n + ') ' : '') + tabs[route.value.tab][1];
  });
  // A wide screen shows the newest conversation at first, and keeps it when a newer letter comes.
  watch(() => {
    const newest = route.value.page === 'inbox' && !route.value.letter && wide.value && read('inbox')?.threads[0];
    if (newest) queueMicrotask(() => { if (route.peek().key === '') go('/letters/' + newest.letter, true); });
  });
  main.replaceChildren(
    el('div', { class: 'above' },
      el('nav', { class: 'tabs', 'aria-label': '受信箱の中の画面' }, Object.entries(tabs).map(tab)),
      when(() => outdated.value, on => on && el('div', { class: 'banner' }, el('span', null, 'この画面の新しい版があります。'), el('button', { type: 'button', onclick: () => { save(); location.reload(); } }, '読み直す'))),
      when(() => !!stale.value, on => on && el('section', { class: 'stale', role: 'status' }, () => stale.value)),
      when(() => !!problem.value, on => on && el('section', { role: 'alert' }, el('span', { class: 'problem' }, () => problem.value)))),
    el('div', { id: 'view', tabindex: -1, class: () => 'view ' + (route.value.page === 'inbox' ? 'letters' : 'page') }, when(() => route.value.page === 'post' ? 'post ' + route.value.post : route.value.page, page => pages[page]?.() ?? post(page.slice(5)))),
  );
});

// --- the scroll positions, by what is shown and not by the element ---

const placed = new Map(); // scrolling element → name of what it shows

function spots() {
  const { page, key, letter } = route.value;
  if (page !== 'inbox') return [['view', 'page ' + key, read(key) !== undefined]];
  const list = ['list', 'list', !!read('inbox')], open = ['reading', 'talk ' + chosen.value, talk() !== undefined];
  return wide.value ? [list, open] : [letter ? open : list];
}

effect(() => {
  const now = spots();
  queueMicrotask(() => {
    // A box that is hidden loses its position.
    for (const box of placed.keys()) if (!now.some(([id]) => id === box.id)) placed.delete(box);
    for (const [id, name, ready] of now) {
      const box = document.getElementById(id);
      if (!box || placed.get(box) === name) continue;
      if (!ready) {
        placed.delete(box);
        box.scrollTop = 0;
        continue;
      }
      placed.set(box, name);
      if (places.has(name)) box.scrollTop = places.get(name);
      else if (name.startsWith('talk ') && document.querySelectorAll('#reading .said').length > 1) toLast();
      else box.scrollTop = 0;
    }
  });
});

beforeLeaving(() => {
  for (const [box, name] of placed) {
    if (!box.isConnected) { placed.delete(box); continue; }
    places.delete(name);
    places.set(name, box.scrollTop);
  }
});

// --- moving around ---

function ours(e) {
  const a = e.target.closest?.('a[href]');
  return a?.origin === location.origin && (a.pathname === path('') || a.pathname.startsWith(path('/'))) && a;
}
document.addEventListener('click', e => {
  const a = ours(e);
  if (!a || e.defaultPrevented || e.button || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  e.preventDefault();
  go(parse(a.href).key);
  if (!document.activeElement || document.activeElement === document.body || !document.activeElement.isConnected) document.getElementById(spots().at(-1)[0])?.focus({ preventScroll: true });
});

setInterval(tick, 3000);
document.addEventListener('visibilitychange', () => { if (document.hidden) save(); else tick(); });
// So that a step to another page has something to show at once: the start of each tab soon after the
// first page, and what a link leads to as soon as the pointer or the finger is on it.
const ahead = key => { const r = parse(location.origin + path(key)); if (!isLearned(r)) return load(r); };
document.addEventListener('pointerover', e => { const a = ours(e); if (a) ahead(parse(a.href).key); });
setTimeout(async () => {
  ahead('/board');
  ahead('/agents');
  if (route.peek().page !== 'inbox') await ahead('');
  const newest = wide.peek() && about('inbox').peek()?.threads[0];
  if (newest && !lastOf.peek().inbox) ahead('/letters/' + newest.letter);
}, 300);
