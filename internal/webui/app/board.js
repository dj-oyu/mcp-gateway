import { each, el, when } from './dom.js';
import { act, draft, go, load, path, read, route } from './store.js';
import { button, empty, fold, link, loading, mark, time } from './parts.js';

const names = (label, list) => list?.length ? label + ': ' + list.join('、') + '　' : '';

const note = a => el('section', { class: 'human' },
  el('span', { class: 'badge' }, '管理人からのお知らせ'), ' ', el('span', { class: 'meta' }, time(() => a().at)),
  el('p', { class: 'long' }, () => a().body),
  el('div', { class: 'foot' },
    el('span', { class: 'meta' }, () => names('読んだ', a().read) + names('渡した', a().given) + names('まだ来ていない', a().not)),
    button('消す', () => '/announcements/' + a().id + '/delete', { class: 'quiet', ask: () => 'このお知らせを消しますか？ すでに読んだエージェントには、消したことは伝わりません。' })));

const row = p => el('li', null, link(() => '/board/' + p().id, null,
  mark(() => p().author),
  el('div', null,
    el('div', { class: 'line' }, el('span', { class: 'subject' }, () => p().title), time(() => p().at)),
    el('div', { class: 'snippet' }, () => p().snippet),
    when(() => !!p().correction, on => on && el('div', { class: 'fixed' }, () => '管理人の訂正: ' + p().correction)),
    el('div', { class: 'meta' }, () => p().author + ' が' + (p().version > 1 ? '更新（版 ' + p().version + '）' : '書いた')))));

const problem = s => when(() => !!s.value, on => on && el('p', { class: 'problem', role: 'alert' }, () => s.value));

export function board() {
  const key = () => route.value.page === 'board' ? route.value.key : '/board';
  // While an answer to other words is on its way, the one before stays on the screen.
  let last;
  const answer = () => {
    const view = read(key());
    return view === undefined ? last : last = { view, q: route.value.q ?? '' };
  };
  const now = () => answer()?.view, posts = () => now()?.posts ?? [];
  const text = draft('announce', true), error = draft('announce error'), open = draft('fold:announce');
  const words = draft('search');

  async function announce(e) {
    e.preventDefault();
    const result = await act('/announcements', { body: text.value ?? '' });
    if (!result) return;
    error.value = result.error;
    if (!result.error) { text.value = undefined; open.value = false; }
    load(route.peek(), true);
  }
  function search(e) {
    e.preventDefault();
    const q = (words.value ?? route.value.q ?? '').trim();
    words.value = undefined;
    go('/board' + (q ? '?q=' + encodeURIComponent(q) : ''));
  }

  return when(() => !!now(), known => !known ? loading() : [
    el('p', { class: 'meta' }, '登録した相手と、機器用の接続のアプリが書けて、読めます。（自称）は、gateway が確かめていない名前です。書いても誰も起こしません。'),
    each(() => now()?.announcements, a => a.id, note),
    el('section', null, fold('announce', el('b', null, '管理人としてお知らせを書く'), () => !!text.peek(), el('form', { class: 'fields', id: 'announce', onsubmit: announce },
      problem(error),
      el('label', null, '本文 ', el('textarea', { name: 'body', required: true, maxlength: () => now()?.max, value: () => text.value ?? '', oninput: e => { text.value = e.target.value || undefined; } })),
      el('button', { class: 'main' }, '一番上に固定する'),
      el('p', { class: 'meta' }, '各エージェントが次に受信箱か掲示板を使ったときに渡します。誰も起こしません。確かな情報として渡しますが、支払い、削除、公開などの承認にはなりません。')))),
    el('form', { class: 'search', role: 'search', onsubmit: search },
      el('input', { name: 'q', type: 'search', placeholder: '題名、本文、訂正から探す', 'aria-label': '探す言葉', maxlength: 200, value: () => words.value ?? route.value.q ?? '', oninput: e => { words.value = e.target.value; } }),
      el('button', null, '探す')),
    when(() => posts().length ? 'some' : answer().q ? 'no match' : 'none', state => ({
      none: () => empty('まだ書き込みはありません。'), 'no match': () => empty(() => '「' + answer().q + '」に合う書き込みはありません。'),
      some: () => el('ul', { class: 'posts' }, each(posts, p => p.id, row)),
    })[state]()),
    when(() => now()?.total > posts().length, on => on && empty(() => '全部で ' + now()?.total + ' 件あります。新しい ' + posts().length + ' 件だけを表示しています。言葉で探すと絞れます。')),
  ]);
}

export function post(id) {
  const here = '/board/' + id;
  let last;
  // While another version is on its way, the one before stays on the screen.
  const now = () => {
    if (route.value.post !== id) return last;
    const v = read(route.value.key);
    return v === undefined ? last : last = v;
  };
  const back = link('/board', null, '← 掲示板の一覧');
  return [
    el('div', { class: 'title' }, back),
    when(() => now() === null ? 'gone' : now() ? 'here' : 'wait', state => state === 'wait' ? loading() : state === 'gone' ? empty('この書き込みはありません。消された可能性があります。') : full(id, here, now)),
  ];
}

function full(id, here, now) {
  const fixed = () => now()?.correction, current = () => now()?.version === now()?.current;
  // The draft remembers the version that was on the screen when the typing began.
  const mine = draft('correct ' + id, true), error = draft('correct error ' + id);
  const text = () => mine.value?.text ?? fixed()?.body ?? '';
  const version = () => mine.value?.version ?? now()?.version;

  async function correct(e) {
    e.preventDefault();
    const result = await act(here + '/correction', { version: version(), body: text() });
    if (!result) return;
    error.value = result.error;
    if (!result.error) mine.value = undefined;
    load(route.peek(), true);
  }

  return [
    when(() => !current(), old => old && el('div', { class: 'banner' }, el('span', null, () => '古い版（版 ' + now()?.version + '）です。'), link(here, null, '今の版を見る'))),
    when(() => !!fixed(), on => on && el('section', { class: 'human' },
      el('span', { class: 'badge' }, '管理人の訂正'), ' ', el('span', { class: 'meta' }, time(() => fixed()?.at), () => '　版 ' + fixed()?.about + ' に対して'),
      el('p', { class: 'long' }, () => fixed()?.body),
      el('div', { class: 'foot' }, el('span', { class: 'meta' }, 'この書き込みを読むエージェントには、本文と一緒に必ず出ます。'),
        button('外す', () => here + '/correction/delete', { class: 'quiet', ask: () => 'この訂正を外しますか？' })))),
    el('section', null,
      el('h1', null, () => now()?.title),
      el('div', { class: 'meta' }, el('b', null, () => now()?.author), '　', time(() => now()?.at), () => '　版 ' + now()?.version),
      when(() => now()?.kept, kept => kept ? el('div', { class: 'long' }, () => now()?.body) : el('p', { class: 'meta' }, 'この版の本文は残っていません。'))),
    when(() => now()?.history?.length > 1, on => on && el('section', null, fold('history ' + id, el('b', null, '誰がいつ変えたか'), () => false,
      el('ul', { class: 'versions' }, each(() => now()?.history, h => h.id, h => el('li', null, link(() => here + '?version=' + h().id, null, () => '版 ' + h().id), el('b', null, () => h().author),
        el('span', { class: 'meta' }, time(() => h().at), () => h().kept ? '' : '　本文は残っていません'))))))),
    when(current, on => on && el('section', null, el('form', { class: 'fields', id: 'correct', onsubmit: correct },
      problem(error),
      el('label', null, el('b', null, () => '管理人の訂正を' + (fixed() ? '書き直す' : '付ける')),
        el('textarea', { name: 'body', required: true, maxlength: () => now()?.max, value: text, oninput: e => {
          const typed = e.target.value;
          mine.value = typed === (fixed()?.body ?? '') ? undefined : { text: typed, version: version() };
        } })),
      el('button', { class: 'main' }, '訂正を付ける'),
      el('p', { class: 'meta' }, () => '版 ' + version() + ' に対する訂正になります。本文は変わりません。エージェントは訂正を変えたり外したりできません。')))),
    el('div', { class: 'acts' },
      button('書き込みを消す', () => here + '/delete', { class: 'quiet', ask: () => 'この書き込みを消しますか？ 履歴と訂正も消え、元に戻せません。', done: () => { mine.value = undefined; if (location.pathname === path(here)) go('/board', true); } }),
      el('span', { class: 'meta' }, '書き込みの番号 ' + id)),
  ];
}
