'use strict';
// Text from machines is only ever shown through textContent. There is no innerHTML in this file.

const [header, back, title, about, menu, message, view, newest, reply, status] =
  ['header', 'back', 'title', 'about', 'menu', 'message', 'view', 'newest', 'reply', 'status'].map((id) => document.getElementById(id));

// Kept per tab and sent by hand: a cookie would also go to the public gateway on the same host.
const token = {
  get: () => sessionStorage.getItem('token') || '',
  set: (t) => (t ? sessionStorage.setItem('token', t) : sessionStorage.removeItem('token')),
};

function el(tag, props, ...children) {
  const e = Object.assign(document.createElement(tag), props);
  e.append(...children.filter((c) => c !== null));
  return e;
}

// The server names its version in every answer. A page that stays open goes on with the old one until
// it is loaded again, which it does by itself when nothing would be lost.
const version = new URL(document.currentScript.src).searchParams.get('v');
const update = document.getElementById('update');
let latest = version, acting = 0;

function unsaved() {
  const fields = [...document.querySelectorAll('input, textarea')];
  return acting > 0 || [...document.querySelectorAll('select')].some((s) => s.value) || [...drafts.values()].some((t) => t.trim()) || [...shots.values()].some((all) => all.length) || !getSelection().isCollapsed
    || fields.some((f) => f === document.activeElement || f.value !== f.defaultValue || f.checked !== f.defaultChecked);
}

// Says whether the page is being loaded again. `moving`: the reader leaves this place anyway.
function renew(moving) {
  update.hidden = latest === version;
  // Once for each version, so that it can never go on and on.
  if (update.hidden || sessionStorage.getItem('renewed') === latest || unsaved() || !(moving || scrollY < 5 || nearEnd())) return false;
  sessionStorage.setItem('renewed', latest);
  location.reload();
  return true;
}
update.lastElementChild.addEventListener('click', () => {
  if (!unsaved() || confirm('書きかけの文章や選んだ答えは消えます。読み直しますか？')) location.reload();
});

function say(text) {
  message.textContent = text;
  message.hidden = !text;
  if (text) message.scrollIntoView({ block: 'nearest' });
}

class Failure extends Error {
  constructor(status, text) {
    super(text);
    this.status = status;
  }
}

async function request(method, path, body) {
  let r;
  try {
    r = await fetch(path, {
      method,
      headers: { 'Content-Type': 'application/json', Authorization: 'Bearer ' + token.get() },
      body: method === 'GET' ? undefined : JSON.stringify(body || {}),
      cache: 'no-store',
    });
  } catch {
    throw new Failure(0, 'つながりません。Tailscale がオンになっているか確かめてください。');
  }
  latest = r.headers.get('Talk-Version') || latest;
  if (!r.ok) throw new Failure(r.status, (await r.json().catch(() => ({}))).error || 'エラー ' + r.status);
  return r;
}

async function call(method, path, body) {
  const r = await request(method, path, body);
  return r.json().catch(() => { throw new Failure(0, '返事を読めませんでした。'); });
}

// Some requests need the passkey to have been used just before.
async function api(method, path, body) {
  try {
    return await call(method, path, body);
  } catch (e) {
    if (e.status !== 428) throw e;
    await usePasskey('confirm');
    return call(method, path, body);
  }
}

// --- Passkeys ---

const fromUrl = (s) => Uint8Array.from(atob(s.replaceAll('-', '+').replaceAll('_', '/')), (c) => c.charCodeAt(0));
const toBase64 = (b) => btoa(Array.from(new Uint8Array(b), (n) => String.fromCharCode(n)).join(''));

async function ceremony(f) {
  if (!window.PublicKeyCredential) throw new Failure(0, 'このブラウザはパスキーに対応していません。');
  try {
    return await f();
  } catch (e) {
    if (e.name === 'InvalidStateError') throw new Failure(0, 'この端末はもう登録されています。');
    if (e.name === 'NotAllowedError') throw new Failure(0, 'パスキーの確認が取り消されたか、時間切れです。');
    throw new Failure(0, 'パスキーを使えません（' + e.name + '）。');
  }
}

async function usePasskey(how) {
  const s = await call('POST', `/api/${how}/start`);
  const c = await ceremony(() => navigator.credentials.get({
    publicKey: {
      challenge: fromUrl(s.challenge),
      rpId: s.rp_id,
      allowCredentials: s.key ? [{ type: 'public-key', id: fromUrl(s.key) }] : [],
      userVerification: 'required',
      timeout: 120000,
    },
  }));
  const r = await call('POST', '/api/login/finish', {
    id: c.id,
    auth_data: toBase64(c.response.authenticatorData),
    client_data: toBase64(c.response.clientDataJSON),
    signature: toBase64(c.response.signature),
  });
  if (r.token) token.set(r.token);
}

async function register(code, name) {
  const s = await call('POST', '/api/register/start', { code });
  const c = await ceremony(() => navigator.credentials.create({
    publicKey: {
      challenge: fromUrl(s.challenge),
      rp: { id: s.rp_id, name: 'mcp-talk' },
      user: { id: new TextEncoder().encode(s.user_id), name: 'mcp-talk', displayName: 'mcp-talk' },
      pubKeyCredParams: [{ type: 'public-key', alg: -7 }, { type: 'public-key', alg: -257 }],
      authenticatorSelection: { residentKey: 'required', userVerification: 'required' },
      excludeCredentials: s.known.map((id) => ({ type: 'public-key', id: fromUrl(id) })),
      attestation: 'none',
      timeout: 120000,
    },
  }));
  const r = await call('POST', '/api/register/finish', {
    name,
    auth_data: toBase64(c.response.getAuthenticatorData()),
    client_data: toBase64(c.response.clientDataJSON),
  });
  token.set(r.token);
}

// --- Screens ---

// Runs an action of a button once at a time and shows what went wrong.
function act(button, f) {
  button.addEventListener('click', async () => {
    button.disabled = true;
    acting++;
    say('');
    try {
      await f();
    } catch (e) {
      if (!button.isConnected) return; // another screen is open by now
      if (e.status === 401) signIn();
      say(e.message);
    } finally {
      acting--;
      button.disabled = false;
    }
  });
  return button;
}

// What the user calls the machines, as /api/me said last.
const labels = new Map();
const labelOf = (node) => labels.get(node) || node;
function learn(me) {
  labels.clear();
  for (const n of me.nodes) labels.set(n.name, n.label);
}

const when = (ms) => (ms ? new Date(ms).toLocaleString('ja-JP', { dateStyle: 'short', timeStyle: 'short' }) : 'なし');

// Says where we are. The bar stays on the screen while the page scrolls.
function bar(name, ...more) {
  document.title = name;
  title.textContent = name;
  about.replaceChildren(...more.filter(Boolean));
}

function signIn() {
  closeScreen();
  token.set('');
  home = null;
  labels.clear();
  back.hidden = menu.hidden = true;
  bar('ログイン');
  scrollTo(0, 0);
  const code = el('input', { className: 'mono', autocomplete: 'off', autocapitalize: 'characters', spellcheck: false, placeholder: 'XXXXX-XXXXX' });
  const name = el('input', { maxLength: 40, placeholder: 'スマホ' });
  view.replaceChildren(
    el('section', {},
      location.pathname.startsWith('/c/') ? el('p', { textContent: 'ログインすると、この会話が開きます。' }) : null,
      act(el('button', { className: 'wide', textContent: 'パスキーでログイン' }), async () => {
        await usePasskey('login');
        await show();
      })),
    el('details', { className: 'card' },
      el('summary', { textContent: 'はじめての端末: この端末を登録する' }),
      el('p', { className: 'soft', textContent: '登録済みの端末で「端末を追加」を押すと、コードが出ます。最初の 1 台は、gateway の機器で mcp-talk-admin enroll を実行します。' }),
      el('label', {}, 'コード', code),
      el('label', {}, 'この端末の名前', name),
      act(el('button', { className: 'quiet', textContent: '登録する' }), async () => {
        await register(code.value, name.value);
        await show();
      })),
  );
}

function showCode(where, r, about) {
  where.replaceChildren(
    el('p', { textContent: about }),
    r.command ? el('pre', { textContent: r.command }) : el('pre', { className: 'code', textContent: r.code }),
    el('p', { className: 'soft', textContent: when(r.ends_at) + ' まで、1 回限り' }),
  );
}

const events = {
  passkey_added: '端末を登録', passkey_revoked: '端末を失効', node_joined: '機器が参加', node_removed: '機器を外した',
  node_labelled: '機器の表示名',
};

// Which program a machine runs, next to the one that the gateway hands out.
function versionOf(n) {
  const v = n.version;
  if (!v) return null;
  const made = v.at ? `${when(v.at * 1000)} の版` : '版を名乗らない、前の版';
  const old = v.state === 'old';
  return el('div', { className: 'soft version' },
    old ? el('span', { className: 'badge blocked', textContent: '古い' }) : null,
    made + ({ same: '（配布中のものと同じ）', other: '（配布中のものと違います）' }[v.state] || ''));
}

async function settings() {
  const me = await call('GET', '/api/me');
  learn(me);
  if (location.pathname !== '/settings') return; // left while it was read
  status.textContent = '';
  const nodeCode = el('div'), keyCode = el('div');
  const nodeName = el('input', { autocomplete: 'off', autocapitalize: 'none', spellcheck: false, placeholder: 'ai-pyramid' });
  view.replaceChildren(
    el('section', {},
      el('h2', { textContent: '機器' }),
      me.nodes.length ? el('ul', {}, ...me.nodes.map((n) => el('li', {},
        el('div', {},
          el('div', { textContent: labelOf(n.name) }),
          n.label ? el('div', { className: 'soft', textContent: n.name }) : null,
          el('div', { className: 'soft', textContent: n.online ? 'つながっています' : '最後の接続: ' + when(n.seen_at) }),
          versionOf(n)),
        act(el('button', { className: 'quiet', textContent: '表示名', ariaLabel: `${labelOf(n.name)} の表示名を変える` }), async () => {
          const label = prompt(`「${n.name}」の表示名（空にすると元の名前に戻ります）`, n.label);
          if (label === null) return;
          await api('POST', `/api/nodes/${encodeURIComponent(n.name)}/label`, { label });
          await settings();
        }),
        act(el('button', { className: 'danger', textContent: '外す' }), async () => {
          if (!confirm(`「${labelOf(n.name)}」を外しますか？ この機器の会話を読めなくなります。`)) return;
          await api('POST', `/api/nodes/${encodeURIComponent(n.name)}/remove`);
          await settings();
        }))))
        : el('p', { className: 'soft', textContent: 'まだありません。' }),
      me.nodes.some((n) => n.version?.state === 'old')
        ? el('p', { className: 'soft', textContent: '「古い」機器は、gateway の「導入」のスクリプトをその機器でもう一度実行すると、新しくなります。' }) : null,
      el('label', {}, '追加する機器の名前（「ベル」に出る名前と同じにします）', nodeName),
      act(el('button', { className: 'quiet', textContent: '機器を追加' }), async () => {
        showCode(nodeCode, await api('POST', '/api/codes', { kind: 'node', node: nodeName.value.trim() }), 'その機器のターミナルで次を実行してください。「見つからない」と出たら、導入スクリプトをもう一度実行し、ターミナルを開き直してください。');
      }),
      nodeCode),
    el('section', {},
      el('h2', { textContent: '登録した端末' }),
      el('ul', {}, ...me.passkeys.map((k) => el('li', {},
        el('div', {},
          el('div', { textContent: k.name + (k.id === me.key ? '（使用中）' : '') }),
          el('div', { className: 'soft', textContent: `最後の使用: ${when(k.used_at)}／承認: ${k.approved_by || 'gateway の機器'}${k.synced ? '／アカウント間で同期されるパスキー' : ''}` })),
        act(el('button', { className: 'danger', textContent: '失効' }), async () => {
          if (!confirm(`「${k.name}」を失効しますか？ 元に戻せません。`)) return;
          await api('POST', `/api/passkeys/${encodeURIComponent(k.id)}/revoke`);
          await settings();
        })))),
      act(el('button', { className: 'quiet', textContent: '端末を追加' }), async () => {
        showCode(keyCode, await api('POST', '/api/codes', { kind: 'passkey' }), '追加する端末でこのページを開き、コードを入れてください。');
      }),
      keyCode),
    el('section', {},
      el('h2', { textContent: '最近の送信' }),
      me.sends.length ? el('ul', {}, ...me.sends.map((s) => el('li', {},
        el('div', {},
          el('a', { href: `/c/${s.node}/${s.client}/${s.conversation}`, textContent: `${labelOf(s.node)} の ${apps[s.client]?.name || s.client}` }),
          `: ${{ stop: '作業を止める', answer: '質問への答え', unqueue: '順番待ちの取り消し' }[s.op] || [s.images && `画像 ${s.images} 枚`, s.chars && `${s.chars} 文字`].filter(Boolean).join('と ')}`,
          el('div', { className: 'soft', textContent: `${when(s.at)}／${s.by || '失効した端末'}／${outcomeOf(s)}` })))))
        : el('p', { className: 'soft', textContent: 'まだありません。文章そのものは、ここには残りません。' })),
    el('section', {},
      el('h2', { textContent: '最近の変更' }),
      el('ul', {}, ...me.events.map((e) => el('li', {},
        el('div', { textContent: `${events[e.what] || e.what}: ${e.detail}` }),
        el('div', { className: 'soft', textContent: when(e.at) }))))),
    act(el('button', { className: 'quiet', textContent: 'ログアウト' }), async () => {
      await call('POST', '/api/logout');
      signIn();
    }),
  );
}

// --- Conversations ---

// What can be done from here besides reading and writing differs.
const apps = {
  codex: { name: 'Codex', maker: 'OpenAI', stops: true, rules: true, tellsOpen: true },
  claude: {
    name: 'Claude', maker: 'Anthropic', tellsOpen: true,
    elsewhere: 'ここから返信できるのは、Linux の tmux の中で開かれ、入力待ちになっている会話です。ほかは、その機器の Claude で Remote Control をオンにしてください（/remote-control）。',
    commands: '使える命令: /clear、/compact、/resume、/rename 名前、/plan、/init、/quit',
  },
  antigravity: { name: 'Antigravity', maker: 'Google' },
  'antigravity-cli': {
    name: 'Antigravity CLI', maker: 'Google', tellsOpen: true,
    elsewhere: 'ここでは読むことだけできます。返信するには、その機器の端末で /remote-control をオンにし、Antigravity の公式の画面を使ってください。',
  },
};
const states = { active: '作業中', blocked: '確認待ち', idle: '入力待ち' };
// Without knowing what is open, every old conversation would seem to wait for an answer.
const stateOf = (c) => (c.state === 'idle' && !apps[c.client]?.tellsOpen ? '' : c.state);
const pulls = (c) => (c.merged ? el('span', { className: 'pulls', textContent: `✓ #${c.merged[0]}${c.merged.length > 1 ? ` ほか ${c.merged.length - 1} 件` : ''}` }) : null);
const badge = (c) => (states[stateOf(c)] ? el('span', { className: 'badge ' + c.state, textContent: states[c.state] }) : null);

function ago(ms) {
  const min = Math.floor((Date.now() - ms) / 60000);
  if (min < 1) return 'たった今';
  if (min < 60) return `${min} 分前`;
  if (min < 24 * 60) return `${Math.floor(min / 60)} 時間前`;
  return new Date(ms).toLocaleDateString('ja-JP', { month: 'numeric', day: 'numeric' });
}

// Makes `parent` hold exactly these children. What is already in place is not touched, so that
// opened parts, pictures, the focus and selected text stay.
function sync(parent, children) {
  children.forEach((c, i) => {
    if (parent.childNodes[i] !== c) parent.insertBefore(c, parent.childNodes[i] || null);
  });
  while (parent.childNodes.length > children.length) parent.lastChild.remove();
}

// Calls `look` now, when the page is shown again, and after as many seconds as it returns.
let stopLooking = () => {}, lookNow = () => {};
function keepLooking(look) {
  stopLooking();
  let timer, busy = false, stopped = false;
  const run = async () => {
    clearTimeout(timer);
    if (stopped || busy || document.hidden) return;
    busy = true;
    let wait = 10;
    try {
      wait = await look(() => !stopped);
      if (stopped || renew(false)) return;
      status.textContent = '';
    } catch (e) {
      if (stopped) return;
      if (e.status === 401) {
        signIn();
        say(e.message);
        return;
      }
      status.textContent = e.message;
    } finally {
      busy = false;
    }
    if (!stopped) timer = setTimeout(run, wait * 1000);
  };
  document.addEventListener('visibilitychange', run);
  lookNow = run;
  stopLooking = () => {
    stopped = true;
    clearTimeout(timer);
    document.removeEventListener('visibilitychange', run);
  };
  return run();
}

// The list stays in memory while a conversation is open, so that going back shows it at once, where
// it was. It is never stored.
let home = null;
const few = 12; // conversations shown before the button

function makeList() {
  const links = new Map(), machines = new Map(); // by address; by name
  let only = '', maker = ''; // the machine and the maker picked at the top
  const pick = el('div', { className: 'machines', role: 'group', ariaLabel: '表示する機器' });
  const makers = el('div', { className: 'machines', role: 'group', ariaLabel: '表示する AI の会社' },
    ...[...new Set(Object.values(apps).map((a) => a.maker))].map((name) => {
      const button = el('button', { type: 'button', className: 'maker', textContent: name, ariaPressed: 'false' });
      button.addEventListener('click', () => {
        maker = maker === name ? '' : name; // pressed again: all of them
        draw();
      });
      return button;
    }));
  const made = (client) => !maker || apps[client]?.maker === maker;
  const note = el('p', { className: 'soft' });
  const groups = [
    ['確認待ち', (c) => c.state === 'blocked'],
    ['会話', () => true], // by time only: what came last says best what is going on
  ].map(([name, has]) => {
    const rows = el('ul', { className: 'talks' });
    return { has, rows, section: el('section', { hidden: true }, el('h2', { textContent: name }), rows) };
  });
  const [waiting, line] = groups;
  waiting.section.className = 'waiting';
  // Work that is in the main branch, unless something still happens there.
  const done = (c) => !!c.merged && c.state !== 'active' && c.state !== 'blocked';
  const open = (c) => !!states[stateOf(c)] && !done(c);
  const picked = (m) => !only || m.name === only;
  const nextOf = (from) => (from.older ? from.olderNext : from.next);
  const unread = (m) => (m.online ? Object.entries(m.from).filter(([client, from]) => made(client) && nextOf(from)) : []);
  // One app that does not run is no news while another one answers.
  const sum = (m) => {
    const all = Object.values(m.from);
    m.items = all.flatMap((from) => [...from.items, ...(from.older || [])]);
    m.why = all.every((from) => from.why) ? m.from.codex.why : '';
    m.read = all.every((from) => from.read);
  };

  // A row is changed only where it differs: a finger may be on it.
  const rowOf = (href, c, place) => {
    if (!links.has(href)) links.set(href, { row: el('li', {}, el('a', { className: 'talk', href })) });
    const link = links.get(href), time = ago(c.updated_at * 1000);
    const same = JSON.stringify([c.name, c.state, place, time, c.merged]);
    if (link.same !== same) {
      link.row.firstChild.replaceChildren(
        el('span', { className: 'name', textContent: c.name || '（名前なし）' }),
        el('span', { className: 'soft' }, done(c) ? pulls(c) : badge(c),
          el('span', { className: 'place', textContent: place }), el('span', { textContent: time })));
    }
    link.row.className = done(c) ? 'done' : '';
    Object.assign(link, { same, c });
    return link.row;
  };
  const chip = (name) => {
    const button = el('button', { type: 'button', className: 'machine' });
    button.addEventListener('click', () => {
      only = name;
      draw();
    });
    return button;
  };
  const everything = chip('');
  everything.textContent = 'すべて';
  const drawChip = (m, count) => {
    const [state, says] = !m.online ? ['off', 'つながっていません'] : m.why ? ['fault', '読めません'] : ['on', 'つながっています'];
    const same = JSON.stringify([labelOf(m.name), state, count]);
    if (m.same === same) return;
    m.same = same;
    m.chip.ariaLabel = `${labelOf(m.name)}、${says}${count ? `、確認待ち ${count} 件` : ''}`;
    m.chip.replaceChildren(...[
      el('span', { className: 'dot ' + state }),
      el('span', { className: 'place', textContent: labelOf(m.name) }),
      count ? el('span', { className: 'count', textContent: count }) : null].filter(Boolean));
  };
  const noteOf = (shown, any) => {
    if (!machines.size) return ['会話を読む機器がありません。', el('a', { href: '/settings', textContent: '設定で追加' }), 'してください。'];
    const m = shown.length === 1 ? shown[0] : null;
    if (m && !m.online) return [`${labelOf(m.name)} は今つながっていません。最後の接続: ${when(m.seen_at)}`];
    if (m?.why) return [`${labelOf(m.name)}: ${m.why}`];
    const mine = maker ? Object.keys(apps).filter(made) : ['codex'], client = mine[0];
    if (m && mine.every((x) => m.from[x].why)) return [`${labelOf(m.name)} の ${apps[client].name}: ${m.from[client].why}`];
    if (any) return [];
    if (shown.some((x) => x.online && !x.read)) return ['読み込み中…'];
    if (shown.every((x) => !x.online)) return ['つながっている機器がありません。'];
    if (maker) return [`${maker} の会話がありません。`];
    return [shown.some((x) => x.online && x.why) ? '会話を読めない機器があります。「!」の付いた機器を選ぶと、理由が出ます。' : '会話がありません。'];
  };
  const draw = () => {
    const all = [...machines.values()], shown = all.filter(picked), found = new Map();
    for (const m of all) {
      for (const c of m.online ? m.items : []) {
        const href = `/c/${m.name}/${c.client}/${c.id}`;
        if (!found.has(href)) found.set(href, { node: m.name, ...c });
      }
    }
    // Further back than this, one of them has more that is not read yet. What another one has from
    // there is held until then, so that no time is left out and older ones only ever come below.
    // A short page does not hold back the first few.
    const ends = shown.flatMap((m) => unread(m).map(([, from]) => [...from.items, ...(from.older || [])]))
      .filter((items) => items.length).map((items) => Math.min(...items.map((c) => c.updated_at)));
    const since = Math.max(-Infinity, ...ends);
    const waits = [], rows = [], counts = new Map();
    for (const [href, c] of [...found].sort(([, a], [, b]) => b.updated_at - a.updated_at)) {
      const g = groups.find((x) => x.has(c));
      if (g === waiting) counts.set(c.node, (counts.get(c.node) || 0) + 1); // these are never left out
      else if (only && c.node !== only || !made(c.client)) continue;
      // Not said again in a list of its own.
      const where = [g === waiting || !only ? labelOf(c.node) : '', g === waiting || !maker || !c.folder ? apps[c.client]?.name || c.client : '', c.folder];
      const make = () => rowOf(href, c, where.filter(Boolean).join('　'));
      if (g === waiting) waits.push(make);
      else if (rows.length < few || c.updated_at >= since || open(c)) rows.push({ make, stays: open(c) });
    }
    // What is open is never folded away.
    const seen = opened ? rows : rows.filter((r, i) => i < few || r.stays), rest = rows.length - seen.length;
    sync(waiting.rows, waits.map((make) => make()));
    sync(line.rows, seen.map((r) => r.make()));
    waiting.section.hidden = !waits.length;
    line.section.hidden = !seen.length;
    unfold.hidden = !rest;
    unfold.textContent = `ほか ${rest} 件を表示`;
    more.hidden = rest > 0 || !shown.some((m) => unread(m).length);

    everything.ariaPressed = String(!only);
    for (const m of all) {
      drawChip(m, counts.get(m.name));
      m.chip.ariaPressed = String(only === m.name);
    }
    pick.hidden = all.length < 2;
    makers.hidden = !all.length;
    for (const b of makers.children) b.ariaPressed = String(b.textContent === maker);
    sync(pick, [everything, ...all.map((m) => m.chip)]);
    note.replaceChildren(...noteOf(shown, rows.length || (!only && !maker && waits.length)));
  };
  let opened = false;
  const unfold = el('button', { type: 'button', className: 'quiet wide', hidden: true });
  unfold.addEventListener('click', () => {
    const before = new Set(line.rows.children);
    opened = true;
    draw();
    [...line.rows.children].find((r) => !before.has(r))?.firstChild.focus({ preventScroll: true });
  });
  line.section.append(unfold);
  const more = act(el('button', { className: 'quiet wide', textContent: 'さらに前の会話', hidden: true }), async () => {
    opened = true;
    await Promise.all([...machines.values()].filter(picked).flatMap((m) => unread(m).map(async ([client, from]) => {
      const r = await call('GET', `/api/nodes/${m.name}/${client}?next=${encodeURIComponent(nextOf(from))}`);
      from.older = [...(from.older || []), ...r.items];
      from.olderNext = r.next;
      sum(m);
      draw();
    })));
  });
  // Each app of a machine is drawn when it answers, and asked again only after that.
  const read = (m) => Promise.all(Object.entries(m.from).map(([client, from]) => {
    from.reading ||= call('GET', `/api/nodes/${m.name}/${client}`).then((r) => {
      Object.assign(from, { items: r.items, next: r.next, why: '', read: true });
    }, (e) => {
      if (e.status === 401 || e.status === 0) throw e;
      Object.assign(from, { items: [], next: null, why: e.message, read: true });
    }).then(() => {
      sum(m);
      draw();
    }).finally(() => { from.reading = null; });
    return from.reading;
  }));
  const look = async (current) => {
    const me = await call('GET', '/api/me');
    learn(me);
    if (current()) status.textContent = '';
    const before = new Map(machines);
    machines.clear();
    for (const n of me.nodes) {
      machines.set(n.name, Object.assign(before.get(n.name)
        || { items: [], chip: chip(n.name), from: Object.fromEntries(Object.keys(apps).map((client) => [client, { items: [] }])) }, n));
    }
    if (!machines.has(only)) only = '';
    draw();
    // A slow machine does not hold up the next look at the others.
    const reads = Promise.all([...machines.values()].filter((m) => m.online).map(read));
    await Promise.race([reads, new Promise((done) => { setTimeout(done, 5000); })]);
    return 20;
  };
  return { links, look, scroll: 0, parts: [pick, makers, note, ...groups.map((g) => g.section), more] };
}

async function list() {
  bar('Muxerdeck');
  if (!home) {
    home = makeList();
    status.textContent = '読み込み中…';
  }
  const h = home;
  view.replaceChildren(...h.parts);
  scrollTo(0, h.scroll);
  leave = () => { h.scroll = scrollY; };
  await keepLooking(h.look);
}

// The end is that of the conversation, and what can be seen of the page is less while a keyboard is
// open: a phone would scroll on, past everything that was said.
const endOfPage = () => view.offsetTop + view.offsetHeight + dock.offsetHeight;
const seenHeight = () => (window.visualViewport ? visualViewport.height * visualViewport.scale : innerHeight);
const dock = document.getElementById('dock');
const nearEnd = (px = 80) => scrollY + seenHeight() > endOfPage() - px;
const toEnd = () => {
  scrollTo(0, Math.max(0, endOfPage() - seenHeight()));
  end = scrollY;
};

// The page moves by itself only for a moment after a conversation was opened or a message was sent,
// and never again once it was touched. Whatever arrives later is announced by a button.
let touched = 0, followUntil = 0, end = 0;
const follow = (ms) => {
  followUntil = performance.now() + ms;
  end = 0;
};
// It may also be moved without a touch that we hear of, such as a tap on the status bar. A page that
// became a little shorter moves it by less.
const following = () => performance.now() < followUntil && scrollY > end - 100;
for (const kind of ['pointerdown', 'touchstart', 'wheel', 'keydown']) {
  addEventListener(kind, () => {
    touched = performance.now();
    followUntil = 0;
  }, { passive: true, capture: true });
}

// Pictures are read one after another, and only when they come into view.
let pictures = Promise.resolve();
const pictureUrls = [];
const inView = new IntersectionObserver((seen) => {
  for (const { isIntersecting, target } of seen) {
    if (!isIntersecting) continue;
    inView.unobserve(target);
    pictures = pictures.then(async () => {
      if (!target.isConnected) return;
      try {
        const blob = await (await request('GET', target.dataset.path)).blob();
        if (!target.isConnected) return;
        const url = URL.createObjectURL(blob), img = el('img', { src: url, alt: '会話の画像' });
        pictureUrls.push(url);
        await img.decode().catch(() => {}); // its size is known from here on
        if (!target.isConnected) return;
        // What is being read must not move when a picture above it gets its size.
        const old = target.getBoundingClientRect();
        target.replaceChildren(img);
        if (following()) toEnd();
        else if (old.bottom <= header.offsetHeight) scrollBy(0, target.offsetHeight - old.height);
      } catch (e) {
        target.textContent = '画像を表示できません: ' + e.message;
      }
    });
  }
}, { rootMargin: '300px' });

function picturesOf(path, e) {
  return Array.from({ length: e.images || 0 }, (_, n) => {
    const box = el('div', { className: 'picture soft', textContent: '画像を読み込み中…' });
    box.dataset.path = `${path}/images/${e.turn}/${e.id}/${n}`;
    inView.observe(box);
    return box;
  });
}

const isWork = (e) => ['command', 'file_change', 'tool'].includes(e.kind);
const running = (e) => e.status === 'inProgress';
const outcome = (e) => {
  if (running(e)) return '実行中　';
  if (e.status === 'declined') return '断られた　';
  return e.status === 'failed' || e.exit ? `失敗${e.exit ? `（${e.exit}）` : ''}　` : '';
};
const writtenBy = (e) => [e.model, e.effort].filter(Boolean).join('・');
const workLine = (e) => outcome(e) + (e.kind === 'command' ? '$ ' : '') + e.text.replace(/\s*\n\s*/g, ' / ');

function drawEntry(path, e) {
  const images = picturesOf(path, e);
  if (isWork(e)) {
    const whole = [e.text, e.detail].filter(Boolean).join('\n\n');
    return el('details', { className: 'work' }, el('summary', { textContent: workLine(e) }), el('pre', { textContent: whole }), ...images);
  }
  if (e.kind === 'agent') {
    return el('details', { className: 'agent' },
      el('summary', {}, el('span', { textContent: `${outcome(e)}サブエージェント　${e.text}` }), el('small', { textContent: writtenBy(e) || 'モデルは不明' })),
      el('pre', { textContent: e.detail || '指示と結果は、この記録からは分かりません。' }), ...images);
  }
  if (e.kind === 'notice') return el('p', { className: 'soft notice', textContent: e.text });
  return el('article', { className: e.kind },
    el('div', { className: 'soft', textContent: (e.kind === 'user' ? (e.web ? 'あなた（離れた端末から）' : 'あなた') : 'AI') + (e.at ? '　' + when(e.at) : '') }),
    e.kind === 'assistant' && e.model ? el('div', { className: 'soft by', textContent: writtenBy(e) }) : null,
    e.kind === 'user' ? el('div', { className: 'text plain', textContent: e.text }) : rich(e.text), ...images);
}

// What is being written stays in memory only, like the list.
const drafts = new Map(), shots = new Map();

const maxShots = 4, maxShot = 700 * 1024; // as in send.go

// Draws a picture anew, which leaves out where it was taken, and makes it small enough to send.
async function shrink(file) {
  const url = URL.createObjectURL(file);
  try {
    const img = el('img', { src: url });
    await img.decode();
    const long = Math.max(img.naturalWidth, img.naturalHeight), canvas = el('canvas');
    for (const side of [2048, 1600, 1200, 800]) {
      const scale = Math.min(1, side / long);
      canvas.width = Math.max(1, Math.round(img.naturalWidth * scale));
      canvas.height = Math.max(1, Math.round(img.naturalHeight * scale));
      const c = canvas.getContext('2d');
      c.fillStyle = '#fff'; // JPEG has no transparency
      c.fillRect(0, 0, canvas.width, canvas.height);
      c.drawImage(img, 0, 0, canvas.width, canvas.height);
      for (const quality of [.85, .7, .5]) {
        const blob = await new Promise((done) => canvas.toBlob(done, 'image/jpeg', quality));
        if (blob && blob.size <= maxShot) return { id: newId(), blob, data: toBase64(await blob.arrayBuffer()) };
      }
    }
  } catch { /* said below */ } finally {
    URL.revokeObjectURL(url);
  }
  throw new Failure(0, `「${file.name}」は画像として読めません。`);
}

// The pictures that go with the next message.
function shotPicker(tell) {
  const here = location.pathname;
  const get = () => shots.get(here) || [];
  const input = el('input', { type: 'file', accept: 'image/*', multiple: true, hidden: true });
  const row = el('div', { className: 'shots', hidden: true });
  let reading = false, can = false;
  const button = el('button', { type: 'button', className: 'quiet', textContent: '画像' });
  button.setAttribute('aria-label', '画像を選ぶ');
  const draw = () => {
    row.hidden = !can || !get().length;
    button.hidden = !can;
    button.disabled = reading || get().length >= maxShots;
  };
  const add = (s) => {
    const url = URL.createObjectURL(s.blob);
    pictureUrls.push(url);
    const off = el('button', { type: 'button', className: 'quiet', textContent: '外す' });
    const cell = el('div', { className: 'shot' }, el('img', { src: url, alt: '送る画像' }), off);
    off.addEventListener('click', () => {
      shots.set(here, get().filter((x) => x !== s));
      cell.remove();
      tell('');
      draw();
    });
    row.append(cell);
  };
  button.addEventListener('click', () => input.click());
  input.addEventListener('change', async () => {
    const files = [...input.files], room = maxShots - get().length;
    input.value = '';
    reading = true;
    acting++; // the page must not load itself anew meanwhile
    tell('画像を準備しています…');
    draw();
    let why = files.length > room ? `画像は一度に ${maxShots} 枚までです。` : '';
    for (const f of files.slice(0, room)) {
      try {
        const s = await shrink(f);
        shots.set(here, [...get(), s]);
        if (row.isConnected) add(s);
      } catch (e) {
        why = e.message;
      }
    }
    acting--;
    reading = false;
    tell(why);
    draw();
  });
  get().forEach(add);
  return {
    row, input, button, get,
    busy: () => reading,
    clear: () => {
      shots.delete(here);
      row.replaceChildren();
      draw();
    },
    show: (yes) => {
      can = yes;
      draw();
    },
  };
}

const outcomes = {
  queued: '機器の受け取りを待っています…',
  handed: '機器の返事を待っています…',
  submitted: '送りました',
  refused: '送りませんでした',
  expired: '機器が受け取らなかったため、送りませんでした',
  cancelled: 'ログアウトなどがあったため、送りませんでした',
  unknown: '送れたか分かりません。会話に出ているか確かめてください',
};
const done = { stop: '止めました', queue: '順番待ちに入れました', unqueue: '取り消しました' };
const outcomeOf = (s) => (s.state === 'submitted' && done[s.op]) || outcomes[s.state];
const newId = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, '0')).join('');

function rulesOf(r) {
  const where = { all: 'この機器のどこでも書き換えられる', folder: '作業フォルダの中を書き換えられる', read: '読むだけで、書き換えない' };
  const asks = { always: 'ほとんどの操作で確認を求める', request: 'それ以上のことは確認を求める', never: '確認は求めない' };
  return [
    where[r.access] || '書き換えられる範囲は不明',
    r.network ? 'ネットワークを使える' : null,
    asks[r.ask] || '確認を求める条件は不明',
    !r.asks_human && r.ask !== 'never' ? '確認には別の AI が答えることがある' : null,
  ].filter(Boolean).join('。') + '。';
}

// A question of the AI, which may wait for the answer or go on working. It is drawn anew only when it is another one, so that
// what was chosen or written stays.
function questionBox(path, { submit, tell }, now) {
  const box = el('form', { className: 'asks', hidden: true });
  let shown = '', sending = null, busy = false, askedFor = '';

  const draw = (q) => {
    if (q.parts.some((p) => p.secret)) {
      box.replaceChildren(el('p', { textContent: 'パスワードなどを尋ねる質問です。その機器の画面で答えてください。' }));
      return;
    }
    const reads = []; // one function for each part, which returns its answer
    const parts = q.parts.map((p, i) => {
      const note = el('textarea', { rows: 2, placeholder: p.choices.length ? 'ほかの答えを書く' : '答えを書く' });
      note.setAttribute('aria-label', `${p.text}: 自分の言葉で答える`);
      const pick = (value, label, about) => el('label', { className: 'choice' },
        el('input', { type: 'radio', name: `part${i}`, value }),
        el('span', { textContent: label }, ...(about ? [el('small', { textContent: about })] : [])));
      const rows = p.choices.map((c, n) => pick(String(n), c.label, c.about));
      if (p.free && rows.length) rows.push(pick('other', 'ほかの答え'));
      const set = el('fieldset', {}, el('legend', { textContent: p.text }), ...rows);
      if (p.free) set.append(note);
      note.addEventListener('input', () => {
        const other = set.querySelector('input[value=other]');
        if (other && note.value.trim()) other.checked = true;
      });
      reads.push(() => {
        const picked = set.querySelector('input:checked')?.value;
        if (picked && picked !== 'other') return { id: p.id, choice: p.choices[picked].label };
        return p.free && note.value.trim() ? { id: p.id, note: note.value.trim() } : null;
      });
      return set;
    });
    const send = act(el('button', { type: 'button', className: 'wide', textContent: '答える' }), async () => {
      const all = reads.map((read) => read()), answers = all.filter(Boolean);
      if (!answers.length) return tell('答えを選ぶか、書いてください。');
      if (q.waits && answers.length < all.length) return tell('まだ答えていない質問があります。');
      // The same answers after a failure are the same message.
      const same = JSON.stringify(answers);
      if (sending?.same !== same) sending = { same, body: { id: newId(), seen: q.turn, busy: now().state === 'active', question: q.id, answers } };
      busy = true;
      try {
        await submit('answer', sending.body);
        sending = null;
        askedFor = '';
      } finally {
        busy = false;
      }
      lookNow();
    });
    const lead = q.waits ? 'AI が答えを待っています。'
      : 'AI からの質問です。' + (q.parts.length > 1 ? '答えたいものだけでも送れます。' : '');
    box.replaceChildren(el('p', { textContent: lead }), ...parts, send);
  };
  box.addEventListener('submit', (ev) => ev.preventDefault());

  const hide = () => {
    box.hidden = true;
    shown = '';
  };
  const show = async (c, items) => {
    if (busy) return;
    const open = c.can_reply && ['idle', 'active'].includes(c.state);
    if (!c.question && !open) return hide();
    // While the work goes on, there is only news when an entry brings it.
    const news = JSON.stringify([items.at(-1)?.turn, items.filter((e) => e.asks).map((e) => e.id)]);
    if (!c.question && news === askedFor) return;
    let q = null, why = '質問を読み込めません。その機器の画面で答えてください。';
    try {
      q = await call('GET', path + '/question');
    } catch (e) {
      if (e.status === 401) throw e;
      why = `質問を読み込めません: ${e.message}`;
    }
    if (busy) return;
    if (!c.question) {
      if (!q && why.includes(':')) return; // not read: the next look tries again
      askedFor = news;
      if (!q) return hide();
    }
    const same = q && JSON.stringify([q.id, q.parts.map((p) => p.id)]);
    if (shown && (!q || same === shown)) return; // what was chosen stays
    if (q) draw(q);
    else box.replaceChildren(el('p', { textContent: why }));
    shown = same || '';
    box.hidden = false;
  };
  return { box, show };
}

// Picks the model for the next message. What is offered comes from the app on that machine.
function modelPicker(path) {
  const pick = (name) => {
    const s = el('select');
    s.setAttribute('aria-label', name);
    return s;
  };
  const model = pick('モデル'), effort = pick('effort');
  const box = el('div', { className: 'picks', hidden: true }, model, effort);
  let offered = [], now = {}, askedFor = '', drawn = '';
  const option = (value, textContent) => el('option', { value, textContent });
  const drawEfforts = () => {
    const m = offered.find((x) => x.id === (model.value || now.model));
    const asIs = model.value ? [] : [option('', `effort: ${now.effort || 'そのまま'}`)];
    effort.replaceChildren(...asIs, ...(m?.efforts || []).filter((e) => model.value || e !== now.effort).map((e) => option(e, model.value ? `effort: ${e}` : e)));
    if (model.value) effort.value = m.efforts.includes(now.effort) ? now.effort : m.effort;
    effort.hidden = !m?.efforts.length;
  };
  const draw = () => {
    const name = offered.find((x) => x.id === now.model)?.name || now.model;
    model.replaceChildren(option('', `モデル: ${name || 'そのまま'}`), ...offered.filter((x) => x.id !== now.model).map((x) => option(x.id, x.name)));
    drawEfforts();
  };
  model.addEventListener('change', drawEfforts);
  return {
    box,
    // Empty: as it is.
    get: () => {
      if (box.hidden || !model.value && !effort.value) return {};
      return { model: model.value || now.model, ...(effort.value ? { effort: effort.value } : {}) };
    },
    clear: () => {
      model.value = '';
      drawEfforts();
    },
    show: async (c, turn, can) => {
      box.hidden = !can || !offered.length;
      if (!can) return;
      now = { model: c.model || '', effort: c.effort || '' };
      if (askedFor !== turn && !offered.length) {
        askedFor = turn;
        // A node agent from before this says no, and then there is nothing to pick.
        offered = await call('GET', path + '/models').catch(() => null) || [];
        box.hidden = !offered.length;
      }
      const same = JSON.stringify([offered, now]);
      if (same === drawn || model.value || effort.value) return; // what was picked stays
      drawn = same;
      draw();
    },
  };
}

// The box below a conversation. `now` tells what is on the screen: what is sent belongs to that.
function replyBox(path, app, now) {
  const here = location.pathname;
  const box = el('textarea', { rows: 1, placeholder: '返信を書く', value: drafts.get(here) || '' });
  box.setAttribute('aria-label', '返信');
  const told = el('p', { className: 'told' }), rules = el('p', { className: 'soft rules' });
  told.setAttribute('role', 'status');
  let pending = null, rulesFor = '', next = ''; // the conversation that took the place of this one
  const models = modelPicker(path), pics = shotPicker((t) => { told.textContent = t; });

  const fit = () => {
    box.style.height = 'auto';
    box.style.height = box.scrollHeight + 2 + 'px';
  };
  const submit = async (op, body) => {
    told.textContent = '送っています…';
    let r;
    try {
      r = await api('POST', `${path}/${op}`, body);
      while (r.state === 'queued' || r.state === 'handed') {
        told.textContent = outcomes[r.state];
        await new Promise((done) => setTimeout(done, 1500));
        r = await call('GET', '/api/sends/' + body.id);
      }
    } catch (e) {
      told.textContent = e.status ? '' : '送れたか、まだ分かりません。もう一度押すと、二重に送らずに確かめます。';
      throw e;
    }
    told.textContent = outcomeOf(r);
    if (r.why) told.textContent += `（${r.why}）`;
    next = r.next || '';
    lookNow();
    return r.state;
  };
  // The terminal would open a list that nobody can use from here, so there is one here.
  const picks = el('div', { className: 'asks queue', hidden: true });
  const pickOther = async () => {
    const all = await call('GET', path.slice(0, path.lastIndexOf('/')));
    const items = all.items.filter((c) => c.state === 'closed' && c.folder === now().folder).slice(0, 8);
    const row = (c) => el('div', { className: 'queued' },
      el('div', { className: 'text' }, el('div', { textContent: c.name || '（名前なし）' }), el('small', { textContent: ago(c.updated_at * 1000) })),
      act(el('button', { type: 'button', textContent: '開く' }), async () => {
        box.value = '/resume ' + c.id;
        picks.hidden = true;
        send.click();
      }));
    const back = el('button', { type: 'button', className: 'quiet', textContent: 'やめる' });
    back.addEventListener('click', () => { picks.hidden = true; });
    picks.replaceChildren(el('p', { textContent: items.length ? 'この端末で開き直す会話を選んでください。今の会話は閉じます。' : '同じフォルダに、開き直せる会話がありません。' }), ...items.map(row), back);
    picks.hidden = false;
  };
  const send = act(el('button', { type: 'button', textContent: '送る' }), async () => {
    const { turn, state, unread } = now();
    const text = box.value.trim(), images = pics.button.hidden ? [] : pics.get();
    if (pics.busy()) return;
    if (!text && !images.length) return box.focus();
    if (unread) {
      told.textContent = '新しい続きがあります。読んでから、もう一度押してください。';
      toEnd();
      return;
    }
    if (app.commands && text === '/resume') return pickOther();
    if (app.commands && /^\/(quit|exit)$/.test(text) && !confirm('その機器の Claude Code を終了しますか？ ここからは開き直せません。')) return;
    // The same text after a failure is the same message, so that it cannot arrive twice.
    const op = state === 'closed' ? 'queue' : 'send', picked = op === 'send' && state === 'idle' ? models.get() : {};
    const same = JSON.stringify([text, picked, images.map((i) => i.id)]);
    if (pending?.same !== same) {
      pending = { same, op, body: { id: newId(), text, seen: turn, busy: state === 'active', ...picked, ...(images.length ? { images: images.map((i) => i.data) } : {}) } };
    }
    const pressed = performance.now();
    const result = await submit(pending.op, pending.body);
    pending = null;
    if (result !== 'submitted') return;
    drafts.delete(here);
    box.value = '';
    models.clear();
    pics.clear();
    fit();
    if (next) { // back still leads to the list
      history.replaceState(history.state, '', path.slice(0, path.lastIndexOf('/') + 1).replace('/api/nodes/', '/c/') + next);
      return move();
    }
    if (touched > pressed) return;
    follow(8000); // until it is in the conversation
    toEnd();
  });
  let stopping = null;
  const stop = act(el('button', { type: 'button', className: 'danger', textContent: '作業を止める' }), async () => {
    const { turn } = now();
    if (!confirm('今の作業を止めますか？ 途中までの変更は残ります。')) return;
    if (stopping?.seen !== turn) stopping = { id: newId(), seen: turn };
    await submit('stop', stopping);
    stopping = null;
  });
  box.addEventListener('input', () => {
    drafts.set(here, box.value);
    told.textContent = app.commands && box.value.startsWith('/') ? app.commands : '';
    picks.hidden = true;
    fit();
  });
  box.addEventListener('keydown', (ev) => {
    if (ev.key === 'Enter' && (ev.ctrlKey || ev.metaKey) && !ev.isComposing) send.click();
  });
  reply.replaceChildren(told, picks, rules, models.box, pics.row, el('div', { className: 'write' }, pics.button, box, send), pics.input, stop);

  const show = (c, turn) => {
    const writes = !!turn && (c.can_queue || c.can_reply && ['idle', 'active'].includes(c.state)), works = !!app.stops && (c.state === 'active' || c.state === 'blocked');
    const first = reply.hidden;
    reply.hidden = !writes && !works;
    box.parentNode.hidden = rules.hidden = !writes;
    stop.hidden = !works;
    pics.show(writes && !!c.takes_images);
    models.show(c, turn, writes && !c.can_queue && c.state === 'idle');
    send.textContent = c.state === 'active' ? '追加' : '送る';
    if (first && !reply.hidden) fit();
    if (c.can_queue || !app.rules) {
      rules.textContent = 'AI に許可されていることは、ここからは分かりません。その会話の設定のまま動きます。'
        + (c.can_queue ? '順番待ちの文章では、モデルを変えられません。' : '');
      rules.classList.add('warn');
      rulesFor = '';
      return;
    }
    if (!writes || rulesFor === turn) return;
    rulesFor = turn;
    call('GET', path + '/rules').then((r) => {
      rules.textContent = 'AI に許可されていること: ' + rulesOf(r);
      rules.classList.toggle('warn', !['folder', 'read'].includes(r.access));
    }, (e) => {
      rules.textContent = 'AI に許可されていることを読めません: ' + e.message;
      rules.classList.add('warn');
      rulesFor = '';
    });
  };
  return { show, submit, tell: (text) => { told.textContent = text; } };
}

// The messages that wait for their turn. What was sent from here can be taken back.
function waitingBox({ submit }, now) {
  const box = el('section', { className: 'asks queue', hidden: true });
  const rows = new Map();
  const row = (w) => {
    const known = rows.get(w.id);
    if (known) return known;
    let body = null;
    const back = w.web && act(el('button', { type: 'button', className: 'quiet', textContent: '取り消す' }), async () => {
      body ||= { id: newId(), seen: now().turn, waiting: w.id };
      await submit('unqueue', body);
      body = null;
    });
    const r = el('div', { className: 'queued' }, el('div', { className: 'plain text', textContent: w.text }), ...(back ? [back] : []));
    rows.set(w.id, r);
    return r;
  };
  const list = el('div');
  box.append(el('p', { textContent: '順番待ち（まだ始まっていません）' }), list,
    el('p', { className: 'soft', textContent: 'この会話を開いているアプリがあれば、今の作業が終わってから数秒から十数秒で始まります。なければ、次に開いたときに始まります。' }));
  return { box, show: (waiting) => {
    box.hidden = !waiting.length;
    sync(list, waiting.map(row));
  } };
}

async function conversation(node, client, id) {
  const app = apps[client] || { name: client };
  const path = `/api/nodes/${node}/${client}/${id}`;
  const entries = el('div', { className: 'entries' });
  const asks = el('p', { className: 'asks', hidden: true, textContent: app.stops
    ? '実行の許可を待っています。その機器の画面で答えてください。ここからは、作業を止めることだけできます。'
    : 'あなたの答えを待っています。その機器の画面で答えてください。' });
  const closed = el('p', { className: 'soft notice', hidden: true, });
  // Claude can be answered from here only while it rests in tmux. Its own page always can.
  const elsewhere = el('p', { className: 'notice', hidden: true });
  const pointTo = (c) => {
    const url = /^https:\/\/claude\.ai\/code\/session_[A-Za-z0-9]+$/.test(c.url) ? c.url : '';
    elsewhere.hidden = !app.elsewhere || c.state === 'closed' || c.can_reply && !url;
    if (elsewhere.dataset.url === url) return;
    elsewhere.dataset.url = url;
    elsewhere.replaceChildren(url
      ? el('a', { className: 'button', href: url, target: '_blank', rel: 'noopener noreferrer', textContent: 'Claude の画面で返信する' })
      : el('span', { className: 'soft', textContent: app.elsewhere }));
  };
  let items = [], next = null, drawn = false, grown = false, state = '', called = null;
  const name = (c) => bar(c.name || '（名前なし）', badge(c),
    el('span', { className: 'place', textContent: `${labelOf(node)}　${[app.name, c.folder].filter(Boolean).join('　')}` }));
  const known = home?.links.get(location.pathname)?.c;
  if (known) name(known);
  else bar('会話', labelOf(node));
  if (!labels.size) { // came by a link from outside
    call('GET', '/api/me').then((me) => {
      learn(me);
      if (entries.isConnected && called) name(called);
    }, () => {});
  }
  status.textContent = '読み込み中…';
  const made = new Map(), groups = new Map(); // what is on the page, by ID

  const elementOf = (e) => {
    const same = JSON.stringify(e), old = made.get(e.id);
    if (old?.same === same) return old.element;
    const element = drawEntry(path, e);
    if (old?.element.open) element.open = true;
    made.set(e.id, { same, element });
    return element;
  };
  const draw = () => {
    const blocks = [];
    for (let i = 0; i < items.length;) {
      let end = i;
      while (end < items.length && isWork(items[end])) end++;
      if (end - i < 2) {
        blocks.push(elementOf(items[i++]));
        continue;
      }
      const work = items.slice(i, end), last = work.at(-1);
      const g = groups.get(last.turn + work[0].id) || el('details', { className: 'group' }, el('summary'), el('div'));
      groups.set(last.turn + work[0].id, g);
      g.firstChild.textContent = `作業 ${work.length} 件　${workLine(last)}`;
      sync(g.lastChild, work.map(elementOf));
      blocks.push(g);
      i = end;
    }
    sync(entries, blocks);
    more.hidden = !next;
  };
  const more = act(el('button', { className: 'quiet', textContent: '前を読む', hidden: true }), async () => {
    const r = await call('GET', `${path}?next=${encodeURIComponent(next)}`);
    if (!more.isConnected) return;
    const below = document.documentElement.scrollHeight - scrollY;
    const known = new Set(items.map((e) => e.id));
    items = [...r.items.filter((e) => !known.has(e.id)), ...items];
    next = r.next;
    draw();
    scrollTo(0, document.documentElement.scrollHeight - below);
  });
  const below = replyBox(path, app, () => ({ turn: items.at(-1)?.turn, state, folder: called?.folder, unread: grown && !nearEnd() }));
  const question = questionBox(path, below, () => ({ state }));
  const queue = waitingBox(below, () => ({ turn: items.at(-1)?.turn }));
  view.replaceChildren(more, entries, asks, question.box, queue.box, elsewhere, closed);
  scrollTo(0, 0);

  scrolled = () => {
    if (nearEnd()) grown = false;
    newest.hidden = !grown && nearEnd(300);
    const text = grown ? '↓ 新しい続き' : '↓ 最新へ';
    if (newest.textContent !== text) newest.textContent = text;
  };

  await keepLooking(async (current) => {
    // From the first entry that may still change. Everything before it is here already.
    const turn = items.at(-1)?.turn;
    const since = items.find((e) => e.turn === turn && running(e)) || items.at(-1);
    const r = await call('GET', path + (since ? '?since=' + encodeURIComponent(since.id) : ''));
    if (!current()) return 0;
    const waits = () => !asks.hidden || !question.box.hidden;
    const last = items.at(-1)?.id, waited = waits();
    const from = since && r.items[0]?.id === since.id ? items.indexOf(since) : -1;
    if (from < 0) next = r.next; // first time, or too much happened in between
    items = [...items.slice(0, Math.max(from, 0)), ...r.items];
    const c = r.conversation;
    name(called = c);
    state = c.state;
    asks.hidden = state !== 'blocked' || !!c.question;
    closed.hidden = state !== 'closed';
    pointTo(c);
    const note = c.can_queue ? 'デスクトップアプリなどで開いている会話か、閉じた会話です。送った文章は、順番待ちに入ります。'
      : 'その機器で開かれていない会話です。読むことだけできます。';
    if (closed.textContent !== note) closed.textContent = note;
    queue.show(r.waiting || []);
    draw();
    below.show(c, items.at(-1)?.turn);
    if (!drawn) follow(3000); // the box below and the pictures still get their size
    else if (items.at(-1)?.id !== last) grown = true;
    drawn = true;
    if (following()) toEnd();
    scrolled();
    await question.show(c, items); // may take a while
    if (!current()) return 0;
    if (waits() && !waited) grown = true;
    if (following()) toEnd();
    scrolled();
    return c.state === 'active' || r.waiting ? 3 : 10;
  });
}

// --- Moving between screens ---

// What the open screen does when it is left and when it is scrolled.
let leave = () => {}, scrolled = () => {};

function closeScreen() {
  stopLooking();
  leave();
  leave = scrolled = () => {};
  inView.disconnect();
  pictureUrls.splice(0).forEach((url) => URL.revokeObjectURL(url));
  newest.hidden = reply.hidden = true;
  reply.replaceChildren();
  status.textContent = '';
}

async function start() {
  closeScreen();
  say('');
  const [, kind, ...rest] = location.pathname.split('/');
  back.hidden = !kind;
  menu.hidden = !!kind;
  if (kind === 'c') return conversation(...rest);
  if (!kind) return list();
  bar('設定');
  status.textContent = '読み込み中…';
  view.replaceChildren();
  scrollTo(0, 0);
  return settings();
}

async function show() {
  if (!token.get()) return signIn();
  try {
    await start();
  } catch (e) {
    if (e.status === 401) signIn();
    status.textContent = '';
    say(e.message);
  }
}

function move() {
  if (renew(true)) return;
  show();
  title.focus({ preventScroll: true }); // for screen readers: a new screen begins here
}

document.addEventListener('click', (ev) => {
  const a = ev.target.closest('a[href^="/"]:not([target])');
  if (!a || ev.button || ev.ctrlKey || ev.metaKey || ev.shiftKey || ev.altKey) return;
  ev.preventDefault();
  if (a !== back) {
    history.pushState({ fromList: location.pathname === '/' }, '', a.href);
    move();
  } else if (history.state?.fromList) {
    history.back();
  } else { // came by a link from outside: the list takes its place
    history.replaceState(null, '', '/');
    move();
  }
});
newest.addEventListener('click', () => {
  toEnd();
  const last = view.querySelector('.entries').lastElementChild;
  last.tabIndex = -1;
  last.focus({ preventScroll: true });
});
reply.addEventListener('submit', (ev) => ev.preventDefault());
new ResizeObserver(() => {
  if (following()) toEnd();
}).observe(reply);
addEventListener('popstate', move);
addEventListener('scroll', () => {
  if (!following()) followUntil = 0;
  scrolled();
}, { passive: true });
addEventListener('resize', () => scrolled());
history.scrollRestoration = 'manual';

show();
