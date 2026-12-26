// The mailbox pages: letters, board, agents. Moving between them changes the address and the
// elements, never the document.
import { effect } from './vendor/signals-core.mjs';
import { el, scope, watch, when } from './dom.js';
import { accept, beforeLeaving, go, lastOf, load, outdated, parse, path, places, problem, read, route, save, stale, tick, wide } from './store.js';
import { chosen, inbox, news, noteSeen, talk, toLast } from './inbox.js';
import { board, post } from './board.js';
import { agentsPage } from './agents.js';
import { link } from './parts.js';

const main = document.querySelector('main');
const first = JSON.parse(document.getElementById('first').textContent);
accept(route.peek(), first);

const tabs = { inbox: ['', '受信箱'], board: ['/board', '掲示板'], agents: ['/agents', '相手と設定'] };
const pages = { inbox, board, agents: agentsPage };
const styles = { inbox: 'mailbox', board: 'mailbox-board', post: 'mailbox-post', agents: 'mailbox-agents' };

// A tab leads back to where it was left, and from there to its start.
const tab = ([name, [start, title]]) => link(() => route.value.tab === name ? start : lastOf.value[name] ?? start, { 'aria-current': () => route.value.tab === name && 'page' }, title);

scope(() => {
  watch(() => { document.body.className = styles[route.value.page]; });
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
    el('div', { class: 'view' }, when(() => route.value.page === 'post' ? 'post ' + route.value.post : route.value.page, page => pages[page]?.() ?? post(page.slice(5)))),
  );
});

// --- the scroll positions, by what is shown and not by the element ---

const placed = new Map(); // scrolling element → name of what it shows

function spots() {
  const { page, key, letter } = route.value;
  if (page !== 'inbox') return [['', 'page ' + key, read(key) !== undefined]];
  const list = ['list', 'list', !!read('inbox')], open = ['reading', 'talk ' + chosen.value, talk() !== undefined];
  return wide.value ? [list, open] : [['', ...(letter ? open : list).slice(1)]];
}

effect(() => {
  const now = spots();
  queueMicrotask(() => {
    for (const [id, name, ready] of now) {
      const box = id ? document.getElementById(id) : document.scrollingElement;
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

document.addEventListener('click', e => {
  const a = e.target.closest?.('a[href]');
  if (!a || e.defaultPrevented || e.button || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || a.origin !== location.origin) return;
  if (a.pathname !== path('') && !a.pathname.startsWith(path('/'))) return;
  e.preventDefault();
  go(parse(a.href).key);
  if (!document.activeElement || document.activeElement === document.body || !document.activeElement.isConnected) main.focus({ preventScroll: true });
});

main.tabIndex = -1;
setInterval(tick, 3000);
document.addEventListener('visibilitychange', () => { if (document.hidden) save(); else tick(); });
// So that the first step to another page has something to show at once.
setTimeout(() => ['', '/board', '/agents'].filter(key => key !== route.peek().key && !(key === '' && route.peek().page === 'inbox')).forEach(key => load(parse(location.origin + path(key)))), 300);
