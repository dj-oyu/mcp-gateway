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
    say('');
    try {
      await f();
    } catch (e) {
      if (!button.isConnected) return; // another screen is open by now
      if (e.status === 401) signIn();
      say(e.message);
    } finally {
      button.disabled = false;
    }
  });
  return button;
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
  back.hidden = menu.hidden = true;
  bar('ログイン');
  scrollTo(0, 0);
  const code = el('input', { autocomplete: 'off', autocapitalize: 'characters', spellcheck: false, placeholder: 'XXXXX-XXXXX' });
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
};

async function settings() {
  const me = await call('GET', '/api/me');
  if (location.pathname !== '/settings') return; // left while it was read
  status.textContent = '';
  const nodeCode = el('div'), keyCode = el('div');
  const nodeName = el('input', { autocomplete: 'off', autocapitalize: 'none', spellcheck: false, placeholder: 'ai-pyramid' });
  view.replaceChildren(
    el('section', {},
      el('h2', { textContent: '機器' }),
      me.nodes.length ? el('ul', {}, ...me.nodes.map((n) => el('li', {},
        el('div', {},
          el('div', { textContent: n.name }),
          el('div', { className: 'soft', textContent: n.online ? 'つながっています' : '最後の接続: ' + when(n.seen_at) })),
        act(el('button', { className: 'danger', textContent: '外す' }), async () => {
          if (!confirm(`「${n.name}」を外しますか？ この機器の会話を読めなくなります。`)) return;
          await api('POST', `/api/nodes/${encodeURIComponent(n.name)}/remove`);
          await settings();
        }))))
        : el('p', { className: 'soft', textContent: 'まだありません。' }),
      el('label', {}, '追加する機器の名前（「あなた待ち」に出る名前と同じにします）', nodeName),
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
          el('a', { href: `/c/${s.node}/${s.client}/${s.conversation}`, textContent: `${s.node} の ${apps[s.client] || s.client}` }),
          `: ${{ stop: '作業を止める', answer: '質問への答え' }[s.op] || s.chars + ' 文字'}`,
          el('div', { className: 'soft', textContent: `${when(s.at)}／${s.by || '失効した端末'}／${s.op === 'stop' && s.state === 'submitted' ? '止めました' : outcomes[s.state]}` })))))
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

const apps = { codex: 'Codex' };
const states = { active: '作業中', blocked: '確認待ち', idle: '入力待ち' };
const badge = (state) => (states[state] ? el('span', { className: 'badge ' + state, textContent: states[state] }) : null);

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
      if (stopped) return;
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

function makeList() {
  const links = new Map(), older = new Map(); // by address; by machine: what was read with the button
  const away = el('div', { className: 'away soft' });
  const groups = [
    ['確認待ち', (c) => c.state === 'blocked'],
    ['開いている会話', (c) => c.state === 'active' || c.state === 'idle'],
    ['これまでの会話', () => true],
  ].map(([name, has]) => {
    const rows = el('ul', { className: 'talks' });
    return { has, rows, section: el('section', { hidden: true }, el('h2', { textContent: name }), rows) };
  });
  groups[0].section.className = 'waiting';
  let first = [];
  const nextOf = (f) => (older.has(f.node) ? older.get(f.node).next : f.next);

  // A row is changed only where it differs: a finger may be on it.
  const rowOf = (href, c) => {
    if (!links.has(href)) links.set(href, { row: el('li', {}, el('a', { className: 'talk', href })) });
    const link = links.get(href), time = ago(c.updated_at * 1000);
    const same = JSON.stringify([c.name, c.state, c.folder, time]);
    if (link.same !== same) {
      link.row.firstChild.replaceChildren(
        el('span', { className: 'name', textContent: c.name || '（名前なし）' }),
        el('span', { className: 'soft' }, badge(c.state),
          el('span', { className: 'place', textContent: `${c.node}　${c.folder}` }), el('span', { textContent: time })));
    }
    Object.assign(link, { same, c });
    return link.row;
  };
  const draw = () => {
    const all = new Map();
    for (const { node, items } of first) {
      for (const c of [...items, ...(older.get(node)?.items || [])]) {
        const href = `/c/${node}/${c.client}/${c.id}`;
        if (!all.has(href)) all.set(href, { node, ...c });
      }
    }
    const rows = new Map(groups.map((g) => [g, []]));
    for (const [href, c] of [...all].sort(([, a], [, b]) => b.updated_at - a.updated_at)) {
      rows.get(groups.find((g) => g.has(c))).push(rowOf(href, c));
    }
    for (const [g, r] of rows) {
      sync(g.rows, r);
      g.section.hidden = !r.length;
    }
    more.hidden = !first.some(nextOf);
  };
  const more = act(el('button', { className: 'quiet wide', textContent: 'さらに前の会話', hidden: true }), async () => {
    await Promise.all(first.filter(nextOf).map(async (f) => {
      const r = await call('GET', `/api/nodes/${f.node}/codex?next=${encodeURIComponent(nextOf(f))}`);
      older.set(f.node, { items: [...(older.get(f.node)?.items || []), ...r.items], next: r.next });
    }));
    draw();
  });
  const look = async (current) => {
    const me = await call('GET', '/api/me');
    const got = await Promise.all(me.nodes.map(async ({ name: node, online }) => {
      if (!online) return { node, items: [], why: '今つながっていません' };
      try {
        return { node, ...await call('GET', `/api/nodes/${node}/codex`) };
      } catch (e) {
        if (e.status === 401 || e.status === 0) throw e;
        return { node, items: [], why: e.message };
      }
    }));
    if (!current()) return 0;
    first = got;
    draw();
    away.replaceChildren(
      ...(me.nodes.length ? [] : [el('p', {}, '会話を読む機器がありません。', el('a', { href: '/settings', textContent: '設定で追加' }), 'してください。')]),
      ...got.filter((g) => g.why).map((g) => el('p', { textContent: `${g.node}: ${g.why}` })));
    return 20;
  };
  return { links, look, scroll: 0, parts: [away, ...groups.map((g) => g.section), more] };
}

async function list() {
  bar('会話');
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

const nearEnd = (px = 80) => innerHeight + scrollY > document.documentElement.scrollHeight - px;
const toEnd = () => scrollTo(0, document.documentElement.scrollHeight);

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
        const end = nearEnd(), old = target.getBoundingClientRect();
        target.replaceChildren(img);
        if (end) toEnd();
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
const workLine = (e) => outcome(e) + (e.kind === 'command' ? '$ ' : '') + e.text.replace(/\s*\n\s*/g, ' / ');

function drawEntry(path, e) {
  const images = picturesOf(path, e);
  if (isWork(e)) {
    const whole = [e.text, e.detail].filter(Boolean).join('\n\n');
    return el('details', { className: 'work' }, el('summary', { textContent: workLine(e) }), el('pre', { textContent: whole }), ...images);
  }
  if (e.kind === 'notice') return el('p', { className: 'soft notice', textContent: e.text });
  return el('article', { className: e.kind },
    el('div', { className: 'soft', textContent: (e.kind === 'user' ? (e.web ? 'あなた（離れた端末から）' : 'あなた') : 'AI') + (e.at ? '　' + when(e.at) : '') }),
    e.kind === 'user' ? el('div', { className: 'text plain', textContent: e.text }) : rich(e.text), ...images);
}

// What is being written stays in memory only, like the list.
const drafts = new Map();

const outcomes = {
  queued: '機器の受け取りを待っています…',
  handed: '機器の返事を待っています…',
  submitted: '送りました',
  refused: '送りませんでした',
  expired: '機器が受け取らなかったため、送りませんでした',
  cancelled: 'ログアウトなどがあったため、送りませんでした',
  unknown: '送れたか分かりません。会話に出ているか確かめてください',
};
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

// The box below a conversation. `now` tells what is on the screen: what is sent belongs to that.
function replyBox(path, now) {
  const here = location.pathname;
  const box = el('textarea', { rows: 1, placeholder: '返信を書く', value: drafts.get(here) || '' });
  box.setAttribute('aria-label', '返信');
  const told = el('p', { className: 'told' }), rules = el('p', { className: 'soft rules' });
  told.setAttribute('role', 'status');
  let pending = null, rulesFor = '';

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
    told.textContent = op === 'stop' && r.state === 'submitted' ? '止めました' : outcomes[r.state];
    if (r.why) told.textContent += `（${r.why}）`;
    lookNow();
    return r.state;
  };
  const send = act(el('button', { type: 'button', textContent: '送る' }), async () => {
    const { turn, state, unread } = now();
    const text = box.value.trim();
    if (!text) return box.focus();
    if (unread) {
      told.textContent = '新しい続きがあります。読んでから、もう一度押してください。';
      toEnd();
      return;
    }
    // The same text after a failure is the same message, so that it cannot arrive twice.
    if (pending?.text !== text) pending = { id: newId(), text, seen: turn, busy: state === 'active' };
    const result = await submit('send', pending);
    pending = null;
    if (result !== 'submitted') return;
    drafts.delete(here);
    box.value = '';
    fit();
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
    told.textContent = '';
    fit();
  });
  box.addEventListener('keydown', (ev) => {
    if (ev.key === 'Enter' && (ev.ctrlKey || ev.metaKey) && !ev.isComposing) send.click();
  });
  reply.replaceChildren(told, rules, el('div', { className: 'write' }, box, send), stop);

  const show = (c, turn) => {
    const writes = c.can_reply && !!turn && ['idle', 'active'].includes(c.state), works = c.state === 'active' || c.state === 'blocked';
    const first = reply.hidden;
    reply.hidden = !writes && !works;
    box.parentNode.hidden = rules.hidden = !writes;
    stop.hidden = !works;
    send.textContent = c.state === 'active' ? '追加' : '送る';
    if (first && !reply.hidden) fit();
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

async function conversation(node, client, id) {
  const path = `/api/nodes/${node}/${client}/${id}`;
  const entries = el('div', { className: 'entries' });
  const asks = el('p', { className: 'asks', hidden: true, textContent: '実行の許可を待っています。その機器の画面で答えてください。ここからは、作業を止めることだけできます。' });
  const closed = el('p', { className: 'soft notice', hidden: true, textContent: 'その機器で開かれていない会話です。読むことだけできます。' });
  let items = [], next = null, drawn = false, grown = false, state = '';
  const name = (c) => bar(c.name || '（名前なし）', badge(c.state),
    el('span', { className: 'place', textContent: `${node}　${apps[client] || client}　${c.folder}` }));
  const known = home?.links.get(location.pathname)?.c;
  if (known) name(known);
  else bar('会話', node);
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
  const below = replyBox(path, () => ({ turn: items.at(-1)?.turn, state, unread: grown && !nearEnd() }));
  const question = questionBox(path, below, () => ({ state }));
  view.replaceChildren(more, entries, asks, question.box, closed);
  scrollTo(0, 0);

  scrolled = () => {
    if (nearEnd()) grown = false;
    newest.hidden = nearEnd(300);
    const text = grown ? '↓ 新しい続き' : '↓ 最新へ';
    if (newest.textContent !== text) newest.textContent = text;
  };

  await keepLooking(async (current) => {
    // From the first entry that may still change. Everything before it is here already.
    const turn = items.at(-1)?.turn;
    const since = items.find((e) => e.turn === turn && running(e)) || items.at(-1);
    const r = await call('GET', path + (since ? '?since=' + encodeURIComponent(since.id) : ''));
    if (!current()) return 0;
    const atEnd = !drawn || nearEnd(), last = items.at(-1)?.id;
    const from = since && r.items[0]?.id === since.id ? items.indexOf(since) : -1;
    if (from < 0) next = r.next; // first time, or too much happened in between
    items = [...items.slice(0, Math.max(from, 0)), ...r.items];
    const c = r.conversation;
    name(c);
    state = c.state;
    asks.hidden = state !== 'blocked' || !!c.question;
    closed.hidden = state !== 'closed';
    draw();
    below.show(c, items.at(-1)?.turn);
    await question.show(c, items);
    if (!current()) return 0;
    drawn = true;
    if (atEnd) toEnd();
    else if (items.at(-1)?.id !== last) grown = true;
    scrolled();
    return c.state === 'active' ? 3 : 10;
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
// Whoever reads the end stays there when the reply box grows over it.
let replyHeight = 0;
new ResizeObserver(() => {
  const grew = reply.offsetHeight - replyHeight;
  replyHeight = reply.offsetHeight;
  if (grew > 0 && nearEnd(80 + grew)) toEnd();
}).observe(reply);
addEventListener('popstate', move);
addEventListener('scroll', () => scrolled(), { passive: true });
addEventListener('resize', () => scrolled());
history.scrollRestoration = 'manual';

show();
