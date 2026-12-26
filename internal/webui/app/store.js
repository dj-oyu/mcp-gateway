// What the pages know: where the human is, what the server said last, and what was typed.
import { batch, signal } from './vendor/signals-core.mjs';
import { same } from './dom.js';

const root = '/ui/mailbox';

// --- where ---

export function parse(address) {
  const url = new URL(address);
  const [, kind = '', id] = url.pathname.slice(root.length).split('/');
  const query = url.searchParams, at = { page: 'inbox', tab: 'inbox', key: '' };
  if (kind === 'letters') return { ...at, letter: id, key: '/letters/' + id };
  if (kind === 'agents') return { page: 'agents', tab: 'agents', key: '/agents' };
  if (kind !== 'board') return at;
  if (!id) {
    const q = query.get('q') ?? '';
    return { page: 'board', tab: 'board', q, key: '/board' + (q ? '?q=' + encodeURIComponent(q) : '') };
  }
  const version = query.get('version');
  return { page: 'post', tab: 'board', post: id, key: '/board/' + id + (version ? '?version=' + encodeURIComponent(version) : '') };
}

export const path = key => root + key;
export const route = signal(parse(location.href));
export const lastOf = signal({ [route.peek().tab]: route.peek().key }); // tab → where it was left

const query = matchMedia('(min-width: 860px)'); // the same width as in the style
export const wide = signal(query.matches);
query.addEventListener('change', () => { wide.value = query.matches; });

const listeners = [];
export const beforeLeaving = f => listeners.push(f);

function arrive() {
  listeners.forEach(f => f());
  const next = parse(location.href);
  batch(() => {
    problem.value = '';
    stale.value = '';
    route.value = next;
    lastOf.value = { ...lastOf.peek(), [next.tab]: next.key };
  });
  load(next);
}

export function go(key, replace = false) {
  if (path(key) !== location.pathname + location.search) history[replace ? 'replaceState' : 'pushState'](null, '', path(key));
  arrive();
}

history.scrollRestoration = 'manual';
addEventListener('popstate', arrive);

// --- what the server said ---

// One signal for each thing shown: undefined until it is known, null when it does not exist.
const known = new Map(), keep = 80;

export function about(key) {
  let s = known.get(key);
  if (!s) known.set(key, s = signal(undefined));
  return s;
}

export const read = key => about(key).value;

function learn(key, value) {
  const s = about(key);
  if (!same(s.peek(), value)) s.value = value;
  known.delete(key); // to the end: the oldest ones are forgotten first
  known.set(key, s);
}

export const stale = signal('');
export const problem = signal('');
export const outdated = signal(false);
export const today = signal(new Date().toDateString());

let csrf = '', version = '';
const learned = new Map(); // key of a route → when
export const isLearned = r => learned.has(r.key);

export function accept(r, answer) {
  csrf = answer.csrf;
  version ||= answer.app;
  batch(() => {
    outdated.value = answer.app !== version;
    const v = answer.view;
    if (r.page === 'inbox') {
      const { open, ...list } = v;
      learn('inbox', list);
      if (open) learn('talk:' + open.id, open);
      if (r.letter) learn('letter:' + r.letter, open ? open.id : null);
    } else {
      learn(r.key, v);
    }
    learned.delete(r.key);
    learned.set(r.key, new Date());
    for (const old of [...known.keys()].slice(0, Math.max(0, known.size - keep))) known.delete(old);
    for (const old of [...learned.keys()].slice(0, Math.max(0, learned.size - keep))) learned.delete(old);
  });
}

// Nothing moves away under a finger or a pressed button.
let pressed = null;
function held() {
  let resolve;
  return { promise: new Promise(r => { resolve = r; }), resolve: () => resolve() };
}
addEventListener('pointerdown', () => { pressed ??= held(); }, true);
const release = () => setTimeout(() => { pressed?.resolve(); pressed = null; });
addEventListener('pointerup', release, true);
addEventListener('pointercancel', release, true);
addEventListener('blur', release); // of the window

export function signedOut() {
  save();
  location.reload(); // the server leads through the login and back here
}

const two = n => String(n).padStart(2, '0');
export const clock = d => two(d.getHours()) + ':' + two(d.getMinutes());

let actions = 0;
const pending = new Set();

export async function load(r = route.peek(), again = false) {
  if (pending.has(r.key) && !again) return;
  pending.add(r.key);
  const started = actions;
  let failed = false;
  try {
    const res = await fetch(path('/data' + r.key), { redirect: 'manual', cache: 'no-store', signal: AbortSignal.timeout(8000) });
    if (res.status === 401) return signedOut();
    if (res.status !== 200 && res.status !== 404) throw new Error(res.status);
    const answer = await res.json();
    while (pressed) await pressed.promise;
    if (started !== actions) return; // asked before a button did its work; that one asks again
    accept(r, answer);
  } catch { failed = true; } finally { pending.delete(r.key); }
  if (r.key !== route.peek().key) return;
  const at = learned.get(r.key);
  stale.value = !failed ? '' : at ? '更新できていません。下の内容は ' + clock(at) + ' 時点のものです。' : '読み込めませんでした。つながると自動で表示します。';
}

export function tick() {
  if (document.hidden) return;
  today.value = new Date().toDateString();
  load();
}

// act does what a button says and shows the result. It returns null when the human changed their
// mind, { error } when the server refused, and otherwise what the server answered.
let acting = false;
export async function act(key, fields = {}, ask = '') {
  if (acting || ask && !confirm(ask)) return null;
  acting = true;
  problem.value = '';
  let result;
  try {
    const res = await fetch(path(key), {
      method: 'POST', redirect: 'manual', headers: { 'X-CSRF-Token': csrf }, body: new URLSearchParams(fields), signal: AbortSignal.timeout(20000),
    });
    if (res.status === 401) { signedOut(); return null; }
    if (res.status === 204) result = {};
    else if (res.headers.get('Content-Type')?.startsWith('application/json')) result = await res.json();
    else result = { error: res.status === 403 ? 'ログインが変わりました。もう一度押してください' : 'うまくいきませんでした（' + res.status + '）' };
  } catch {
    result = { error: '返事がありませんでした。済んでいるかもしれないので、下の表示を確かめてください' };
  } finally { acting = false; }
  actions++;
  return result;
}

// press is act for a plain button: a refusal is shown at the top.
export async function press(key, fields, ask) {
  const result = await act(key, fields, ask);
  if (!result) return false;
  await load(route.peek(), true);
  problem.value = result.error ?? '';
  return !result.error;
}

// --- what the human did ---

// Drafts and opened details outlive the elements. Those that survive a reload as well are in the
// session storage of this tab; an address or a token of a webhook never is.
const saved = (() => { try { return JSON.parse(sessionStorage.getItem('mailbox-tab')) ?? {}; } catch { return {}; } })();
export const places = new Map(Object.entries(saved.places ?? {}));
const drafts = new Map(), stored = new Set();

export function draft(name, reload = false) {
  let s = drafts.get(name);
  if (!s) drafts.set(name, s = signal(reload ? saved.drafts?.[name] : undefined));
  if (reload) stored.add(name);
  return s;
}

export function save() {
  listeners.forEach(f => f());
  const texts = { ...saved.drafts };
  for (const name of stored) texts[name] = drafts.get(name).peek();
  try { sessionStorage.setItem('mailbox-tab', JSON.stringify({ places: Object.fromEntries([...places].slice(-keep)), drafts: texts })); } catch {}
}
addEventListener('pagehide', save);
