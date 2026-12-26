import { signal } from './vendor/signals-core.mjs';
import { cleanup, each, el, when } from './dom.js';
import { act, draft, load, problem, read, route } from './store.js';
import { button, fold, link, loading, mark, stopped, time } from './parts.js';

const now = () => read('/agents'), agents = () => now()?.agents ?? [];

export function agentsPage() {
  // A new key is on the screen once. It is gone with the page.
  const issued = signal(null);
  cleanup(() => { issued.value = null; });

  async function issue(agent) {
    const result = await act('/keys', { agent });
    if (!result) return;
    if (!result.error) issued.value = result;
    await load(route.peek(), true);
    problem.value = result.error ?? '';
    if (!result.error) document.getElementById('new-key')?.scrollIntoView({ block: 'center' });
  }
  const keyButton = (a, cls) => el('button', { type: 'button', class: cls, onclick: () => issue(a().name) }, '鍵を発行');

  return when(() => !!now(), known => !known ? loading() : [
    el('p', { class: 'meta' }, 'ここにいる全員が、お互いを見つけて手紙を送れます。相手を足すと、すぐに全員の一覧に出ます。'),
    when(() => issued.value, k => k && el('section', { id: 'new-key', role: 'status' },
      el('h1', null, k.agent + ' の鍵を発行しました'),
      el('p', null, 'この画面を離れると二度と表示できません。' + k.agent + ' の秘密情報の入力欄に登録し、会話には貼らないでください。'),
      el('p', { class: 'meta' }, '接続先'), el('pre', null, () => now()?.issuer + '/agents/mcp'),
      el('p', { class: 'meta' }, '認証（Authorization ヘッダー）'), el('pre', null, 'Bearer ' + k.key))),
    stopped(() => now()?.stoppedAt),
    each(() => agents().flatMap(a => (a.hosts ?? []).filter(h => !h.allowed).map(h => ({ agent: a.name, host: h.host }))), h => h.agent + ' ' + h.host, h => el('div', { class: 'banner' },
      el('span', null, el('b', null, h().agent), ' が、新着の知らせを ', el('code', null, h().host), ' で受け取る許可を求めています。知っているサービスの名前のときだけ許可してください。送るのは手紙の番号と種類だけです。'),
      el('div', { class: 'acts' }, button('許可する', () => '/hosts/allow', { class: 'main', fields: h }), button('断る', () => '/hosts/remove', { fields: h })))),
    each(agents, a => a.name, a => agent(a, keyButton)),
    starts(),
    when(() => now()?.wakes?.length > 0, on => on && el('section', null, fold('wakes', el('b', null, '最近送った知らせ'), () => false,
      el('ul', { class: 'wakes' }, each(() => now()?.wakes, w => w.id, w => el('li', null,
        time(() => w().at), el('b', null, () => w().agent), el('span', null, () => w().way), el('span', null, () => w().outcome), link(() => '/letters/' + w().letter, null, '手紙'))))))),
    when(() => now() && !now().stoppedAt, on => on && el('section', null, el('div', { class: 'acts' },
      button('すべてのやり取りを止める', () => '/stop', { class: 'quiet', ask: () => 'すべてのやり取りを止めますか？ 届いている手紙は残ります。' }),
      el('span', { class: 'meta' }, '届いている手紙は残り、いつでも再開できます。')))),
  ]);
}

function agent(a, keyButton) {
  const access = () => a().dot !== 'off', hosts = () => a().hosts ?? [], connections = () => a().connections ?? [];
  const some = () => access() || !!a().start || hosts().length > 0;

  const news = h => el('div', null, 'MCP Events ', el('code', null, () => h().host),
    when(() => !h().allowed ? 'asked' : h().subscriptions?.length ? 'some' : 'none', state => state === 'asked' ? el('div', { class: 'meta t-blocked' }, '許可を待っています')
      : state === 'none' ? el('div', { class: 'meta' }, '許可しています。購読はまだありません。相手にもう一度購読を頼んでください')
      : el('div', null, each(() => h().subscriptions?.map((s, n) => ({ ...s, n })), s => s.n, s => el('div', { class: 'meta' },
        () => s().name + '　期限 ', time(() => s().expiresAt),
        when(() => !!s().deliveredAt, on => on && el('span', null, '　最後に届いた時刻 ', time(() => s().deliveredAt))),
        when(() => !!s().failed, on => on && el('span', { class: 'problem' }, () => '　' + s().failed)))))));

  const facts = () => el('dl', null,
    when(access, on => on && [el('dt', null, 'つなぎ方'), el('dd', null,
      each(connections, c => c.id, c => el('div', null, () => 'アプリのログイン: ' + c().client + '（', time(() => c().createdAt), ' に許可）')),
      when(() => !!a().key, on => on && el('div', null, '鍵（', time(() => a().key?.createdAt), ' に発行）')))]),
    el('dt', null, '新着の知らせ'), el('dd', null,
      when(() => !!a().start, on => on && el('div', null, 'Webhook ', el('code', null, () => a().start?.host))),
      each(hosts, h => h.host, news),
      when(() => !a().start && !hosts().length, on => on && 'なし。相手が見に来たときに読みます')));

  const ways = () => el('div', { class: 'ways' },
    el('div', null, el('b', null, 'アプリのログインでつなぐ'), el('p', null, 'ChatGPT など。この接続先を登録すると、許可の画面が開きます。鍵は要りません。'), el('pre', null, () => now()?.issuer + '/agents/mcp')),
    el('div', null, el('b', null, '鍵でつなぐ'), el('p', null, 'トークンを設定できるアプリや VM 向け。どちらか一方だけで使えます。'), keyButton(a, null)));

  const change = () => fold('agent ' + a().name, '設定を変える', () => false, el('div', { class: 'acts' },
    when(() => a().key ? 'key' : access() ? 'none' : '', state => state === 'key' ? button('鍵を止める', () => '/keys/' + a().key?.id + '/revoke', { class: 'quiet',
      ask: () => a().name + ' の鍵を止めますか？ ' + (connections().length ? '鍵では使えなくなります。アプリのログインによる接続は残ります。' : 'このエージェントは受信箱を使えなくなります。') })
      : state && keyButton(a, 'quiet')),
    each(connections, c => c.id, c => button(() => c().client + ' との接続を切る', () => '/connections/' + c().id + '/revoke', { class: 'quiet',
      ask: () => c().client + ' との接続を切りますか？ もう一度つなぐには、アプリからのログインが要ります。' })),
    when(() => !!a().start, on => on && button(() => a().start?.added ? '相手ごと削除' : 'Webhook を削除', () => '/starts/remove', { class: 'quiet', fields: () => ({ agent: a().name }),
      ask: () => a().name + ' の Webhook の URL とトークンを削除しますか？' + (a().start?.added ? ' このエージェントの鍵と接続も消えます。' : '') })),
    each(() => hosts().filter(h => h.allowed), h => h.host, h => button(() => h().host + ' への知らせを止める', () => '/hosts/remove', { class: 'quiet', fields: () => ({ agent: a().name, host: h().host }),
      ask: () => a().name + ' の ' + h().host + ' への知らせを止めますか？ 購読も消えます。' }))));

  return el('section', { class: 'agent' }, mark(() => a().name), el('div', null,
    el('h2', null, () => a().name, when(() => !!a().title, on => on && el('small', null, () => a().title))),
    el('p', { class: 'is' }, el('i', { class: () => 'dot ' + a().dot }), when(() => a().dot, dot =>
      dot === 'off' ? 'まだつながっていません' : dot === 'ready' ? 'つなぐ準備はできています。gateway の起動後はまだ来ていません' : el('span', null, 'つながっています。最後に来た時刻 ', time(() => a().lastSeen)))),
    when(() => !a().own && some(), on => on && facts()),
    when(() => !a().own && !access(), on => on && ways()),
    when(() => !a().own && some(), on => on && change())));
}

// The form for a webhook. The address and the token stay in this page until they are registered.
function starts() {
  const fields = { agent: draft('start agent'), url: draft('start url'), token: draft('start token') }, error = draft('start error');
  const input = (name, attrs, start = '') => el('input', { name, required: true, autocapitalize: 'none', autocomplete: 'off', ...attrs, value: () => fields[name].value ?? start, oninput: e => { fields[name].value = e.target.value; } });

  async function register(e) {
    e.preventDefault();
    const result = await act('/starts', { agent: fields.agent.value ?? 'grok-bot', url: fields.url.value ?? '', token: fields.token.value ?? '' });
    if (!result) return;
    error.value = result.error;
    if (!result.error) {
      for (const f of Object.values(fields)) f.value = undefined;
      draft('fold:starts').value = undefined;
    }
    load(route.peek(), true);
  }

  return el('section', null, fold('starts', el('b', null, 'Webhook で起こす相手を登録（Grok Bot など）'), () => !!now() && !agents().some(a => a.start),
    el('p', { class: 'meta' }, '手紙が届いたら、登録した URL を呼んで起こします。送るのは手紙の番号と種類だけです。'),
    el('form', { class: 'fields', id: 'starts', autocomplete: 'off', onsubmit: register },
      when(() => !!error.value, on => on && el('p', { class: 'problem', role: 'alert' }, () => error.value)),
      el('label', null, '名前 ', input('agent', { maxlength: 32, pattern: '[a-z][a-z0-9\\-]*', title: '英小文字で始まる、英小文字と数字と -' }, 'grok-bot')),
      el('label', null, 'Webhook の URL ', input('url', { type: 'url', maxlength: 2048, placeholder: 'https://', spellcheck: 'false' })),
      el('label', null, '秘密のトークン ', input('token', { type: 'password', maxlength: 4096, autocomplete: 'new-password' })),
      el('button', { class: 'main' }, '登録する'),
      el('p', { class: 'meta' }, '登録済みの名前なら、URL とトークンを差し替えます。新しい名前なら相手として追加します。登録した後、URL の続きとトークンは表示しません。'))));
}
