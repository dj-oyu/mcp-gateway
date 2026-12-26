import { computed, signal } from './vendor/signals-core.mjs';
import { cleanup, each, el, watch, when } from './dom.js';
import { read, route, wide } from './store.js';
import { button, claude, empty, fold, link, loading, mark, stopped, time } from './parts.js';

const list = () => read('inbox');
const rows = () => list()?.threads ?? [];
const rowOf = letter => rows().find(r => r.letter === letter);

// The conversation of the letter in the address: null when there is no such letter.
export const chosen = computed(() => {
  const letter = route.value.letter;
  if (!letter) return undefined;
  const id = read('letter:' + letter);
  return id === undefined ? rowOf(letter)?.id : id;
});
export const talk = () => chosen.value ? read('talk:' + chosen.value) : chosen.value;

// --- what is new in this browser ---

// The first visit starts with nothing new.
const store = 'mailbox-seen';
const seen = signal((() => { try { return JSON.parse(localStorage.getItem(store)); } catch { return null; } })());
const shown = signal(!document.hidden);
document.addEventListener('visibilitychange', () => { shown.value = !document.hidden; });
const isNew = row => !seen.value?.[row.id] || seen.value[row.id] < row.at;
export const news = () => rows().filter(isNew).length;

export function noteSeen() {
  if (!list()) return;
  const before = seen.peek(), next = {};
  const open = shown.value && route.value.page === 'inbox' && talk() ? chosen.value : '';
  for (const { id, at } of rows()) {
    const was = !before || id === open ? at : before[id];
    if (was) next[id] = was;
  }
  if (JSON.stringify(next) === JSON.stringify(before)) return;
  seen.value = next;
  try { localStorage.setItem(store, JSON.stringify(next)); } catch {}
}

// --- the page ---

const states = { off: 'まだつながっていません', ready: 'gateway の起動後はまだ来ていません', on: 'つながっています' };

const row = r => el('li', null, link(() => '/letters/' + r().letter, { 'aria-current': () => r().id === chosen.value && 'true', class: () => isNew(r()) && 'new' },
  mark(() => r().from === claude ? r().to : r().from),
  el('div', null,
    el('div', { class: 'line' }, el('span', { class: 'names' }, () => r().from + ' → ' + r().to), time(() => r().at)),
    el('div', { class: 'subject' }, () => r().subject),
    el('div', { class: 'snippet' }, () => r().by + ': ' + r().snippet),
    el('div', { class: () => 's-line t-' + r().tone }, () => r().status))));

const saying = s => el('article', { class: () => 'said' + (s().by === claude ? ' mine' : '') + (s().tone === 'blocked' ? ' ask' : s().tone === 'failed' ? ' bad' : '') },
  mark(() => s().by, true),
  el('div', { class: 'what' },
    el('div', { class: 'by' }, el('b', null, () => s().by), () => '　' + s().label + '　', time(() => s().at)),
    el('div', { class: 'bubble' }, () => s().body),
    when(() => !!s().note, on => on && el('div', { class: 'note' }, () => s().note + ' ', time(() => s().noteAt)))));

const letter = subject => l => el('div', { class: 'letter' },
  when(() => l().subject !== subject(), other => other && el('div', { class: 'about' }, el('b', null, () => l().subject))),
  each(() => l().said.map((s, n) => ({ ...s, n })), s => s.n, saying),
  el('div', { class: 'now-line' }, el('span', { class: () => 's-line t-' + l().tone }, () => l().status),
    when(() => l().open, on => on && button('取り消す', () => '/letters/' + l().id + '/cancel', { class: 'quiet', ask: () => 'この手紙を取り消しますか？ 始まった作業は止まりません。' }))),
  el('div', { class: 'facts' }, fold('letter ' + l().id, '手紙の詳細', () => false, el('ul', { class: 'meta' },
    el('li', null, '送信 ', time(() => l().createdAt), '　期限 ', time(() => l().expiresAt)),
    when(() => l().returns > 0, on => on && el('li', null, () => '返事がなく箱に戻った回数 ' + l().returns)),
    el('li', null, () => '手紙の番号 ' + l().id),
    el('li', null, () => '会話の番号 ' + l().conversation + '（' + l().hop + ' 通目）')))));

export const lastSaid = () => [...document.querySelectorAll('#reading .said')].at(-1);
export const toLast = () => lastSaid()?.scrollIntoView({ block: 'start' });

function reading(id) {
  if (id === null) return [link('', { class: 'go back alone' }, '← 一覧'), empty('この手紙は見つかりません。保持期間を過ぎて消えた可能性があります。')];
  if (id === undefined) return when(() => !!route.value.letter || !list(), on => on ? loading() : empty('手紙が届くと、ここで読めます。'));

  const now = () => read('talk:' + id), known = () => rows().find(r => r.id === id);
  const subject = () => now()?.subject ?? known()?.subject;
  const more = signal(false);

  // New words are followed while the end is in view. Otherwise a button leads there.
  let count = null, end = true;
  const near = () => {
    const pane = document.getElementById('reading'), box = wide.peek() ? pane : document.scrollingElement;
    return box.scrollHeight - box.scrollTop - box.clientHeight < 160;
  };
  const scrolled = () => { end = near(); if (end) more.value = false; };
  addEventListener('scroll', scrolled, true);
  cleanup(() => removeEventListener('scroll', scrolled, true));
  watch(() => {
    if (!now()) return;
    const n = now().letters.reduce((sum, l) => sum + l.said.length, 0), grew = count !== null && n > count;
    count = n;
    if (grew) queueMicrotask(() => { if (end) toLast(); else more.value = true; });
  });

  return [
    el('div', { class: 'top' }, el('div', null, link('', { class: 'go back' }, '← 一覧'), el('h1', null, subject),
      el('div', { class: 'meta' }, () => (now()?.between ?? [known()?.from, known()?.to]).join(' と ') + ' のやり取り'))),
    when(() => !!now(), on => on ? el('div', { class: 'talk' }, each(() => now()?.letters, l => l.id, letter(subject))) : loading()),
    when(() => more.value, on => on && el('button', { type: 'button', id: 'jump', class: 'main', onclick: () => { toLast(); more.value = false; } }, '新しい書き込みを見る ↓')),
  ];
}

export const inbox = () => el('div', { class: () => 'panes' + (route.value.letter ? ' chosen' : '') },
  el('div', { class: 'pane listing', id: 'list' },
    el('div', { class: 'who' }, each(() => list()?.agents, a => a.name, a => el('span', { title: () => states[a().dot] }, el('i', { class: () => 'dot ' + a().dot }), () => a().name))),
    stopped(() => list()?.stoppedAt),
    when(() => list()?.asking > 0, on => on && el('div', { class: 'banner' }, el('span', null, '新着の知らせの送り先を許可するか、確認が要ります。'), link('/agents', null, '確認する'))),
    el('ul', { class: 'threads' }, each(rows, r => r.id, row)),
    when(() => list()?.more, on => on && empty('新しい手紙の分だけを表示しています。')),
    when(() => !list() ? 'wait' : rows().length ? '' : 'none', state => state === 'wait' ? loading() : state && empty('まだ手紙はありません。', el('br'), '相手をつなぐと、届いた手紙がここに自動で出ます。'))),
  el('div', { class: 'pane reading', id: 'reading' }, when(() => chosen.value, reading)));
