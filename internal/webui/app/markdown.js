// What the agents write is Markdown, most of it Japanese. The lexer of marked finds the structure;
// tree makes elements of a short list from it, as [tag, attributes, ...children]. Text stays text:
// HTML is shown as it was written, and nothing is loaded from elsewhere.
import { Lexer, Tokenizer, getDefaults } from './vendor/marked.mjs';

// --- emphasis ---

// CommonMark decides from the characters on both sides whether a mark can open or close. It takes
// 「」、。 for punctuation, expects a space next to that, and Japanese has none: in **「語」**です the
// marks stay. So a CJK character counts as a letter, whatever it is, and on the other side of a mark
// as good as a space (github.com/tats-u/markdown-cjk-friendly, specification.md).
const cjk = /[\p{scx=Han}\p{scx=Hiragana}\p{scx=Katakana}\p{scx=Hangul}\p{scx=Bopomofo}\u3000-\u303f\uff01-\uffee]/u;
const mark = /[\p{P}\p{S}]/u, space = /\s/u;
const kind = c => !c || space.test(c) ? 'space' : cjk.test(c) ? 'cjk' : mark.test(c) ? 'mark' : 'letter';

const before = (text, at) => text.slice(Math.max(0, at - 6), at).replace(/[\ufe00-\ufe0f\u{e0100}-\u{e01ef}]+$/u, '').match(/.$/su)?.[0];
const after = (text, at) => at < text.length ? String.fromCodePoint(text.codePointAt(at)) : '';

// pairs finds the marks that belong together, the way CommonMark does: a closing one takes the
// nearest opening one of its kind. The answer has, for each place where a pair opens, its end and size.
export function pairs(text) {
  const found = new Map(), open = [], bottom = {}, japanese = cjk.test(text);
  for (const m of text.matchAll(/\*+|_+|~+/g)) {
    const char = m[0][0], size = m[0].length;
    if (char === '~' && size !== 2) continue; // 10~20 is a range
    const left = before(text, m.index), right = after(text, m.index + size), l = kind(left), r = kind(right);
    // In Japanese a double mark is meant as one wherever it stands, also in API**(必須)**.
    const loose = japanese && size > 1 && char !== '_';
    let opens = r !== 'space' && (r !== 'mark' || l !== 'letter' || loose);
    let closes = l !== 'space' && (l !== 'mark' || r !== 'letter' || loose);
    if (char === '_') [opens, closes] = [opens && (!closes || mark.test(left)), closes && (!opens || mark.test(right))];

    let at = m.index, rest = size;
    const key = char + opens + size % 3;
    while (closes && rest) {
      let n = open.length - 1;
      for (; n >= (bottom[key] ?? 0); n--) {
        const o = open[n];
        if (o.char === char && (char === '~' || !((o.closes || opens) && (o.size + size) % 3 === 0 && (o.size % 3 || size % 3)))) break;
      }
      if (n < (bottom[key] ?? 0)) { bottom[key] = open.length; break; }
      const o = open[n], used = Math.min(2, o.rest, rest);
      open.length = n + 1;
      for (const k in bottom) bottom[k] = Math.min(bottom[k], n);
      o.rest -= used;
      found.set(o.at + o.rest, { end: at + used, used, char });
      at += used;
      rest -= used;
      if (!o.rest) open.pop();
    }
    if (opens && rest) open.push({ char, size, rest, at, closes });
  }
  return found;
}

const deepest = 20;

class Japanese extends Tokenizer {
  depth = 0;
  known = {}; // the pairs of a text, and where in the text around it they were found

  // masked is the text of the paragraph without its code, links and escapes; src is the end of it.
  pair(src, masked) {
    if (this.known.masked !== masked) this.known = { masked, at: 0, pairs: pairs(masked) };
    const known = this.known, here = masked.length - src.length, p = known.pairs.get(known.at + here);
    if (!p || this.depth === deepest) return undefined;
    const raw = src.slice(0, p.end - known.at - here), text = raw.slice(p.used, -p.used);
    // What is inside was paired together with what is around it.
    this.known = { masked: masked.slice(here + p.used, here + p.used + text.length), at: known.at + here + p.used, pairs: known.pairs };
    this.depth++;
    const tokens = this.lexer.inlineTokens(text);
    this.depth--;
    this.known = known;
    return { type: p.char === '~' ? 'del' : p.used === 2 ? 'strong' : 'em', raw, text, tokens };
  }
  emStrong(src, masked) { return '*_'.includes(src[0]) ? this.pair(src, masked) : undefined; }
  del(src, masked) { return src[0] === '~' ? this.pair(src, masked) : undefined; }

  // An address ends where Japanese goes on without a space.
  url(src) {
    const end = src.search(cjk);
    return super.url(end < 0 ? src : src.slice(0, end));
  }
}

// --- elements ---

const safe = href => {
  try {
    const url = new URL(href);
    return ['https:', 'http:', 'mailto:'].includes(url.protocol) ? url : null;
  } catch { return null; }
};

const named = { amp: '&', lt: '<', gt: '>', quot: '"', apos: "'", nbsp: '\u00a0' };
const decode = text => text.replace(/&(?:#(\d{1,6})|#x([\da-f]{1,5})|(amp|lt|gt|quot|apos|nbsp));/gi, (all, dec, hex, name) =>
  name ? named[name.toLowerCase()] : String.fromCodePoint(dec ? Math.min(+dec, 0x10ffff) : parseInt(hex, 16)));

const words = t => t.type === 'image' ? '画像: ' + decode(t.text || t.href) : t.type === 'text' ? decode(t.text) : t.text ?? t.raw;
const flat = tokens => tokens.map(t => t.type === 'br' ? ' ' : t.tokens ? flat(t.tokens) : words(t)).join('');

// The words of a link are the writer's. Unless they are the address, the place where it leads is shown too.
function anchor(href, text, children) {
  href = decode(href);
  const url = safe(href), place = url && (url.host || url.pathname);
  if (!url) return [...children, ' (' + href + ')'];
  const link = ['a', { href: url.href, target: '_blank', rel: 'noopener noreferrer nofollow' }, ...children];
  return (safe(text)?.host || text.split('/')[0]) === place ? [link] : [link, ['span', { class: 'meta' }, ' (' + place + ')']];
}

// elements returns what a list of tokens is shown as. below is how deep it lies.
const elements = (tokens, below) => {
  if (below > deepest) throw new RangeError('nested too deeply');
  return tokens.flatMap(t => element(t, more => elements(more, below + 1)));
};

function element(t, inner) {
  const row = (tag, cells) => ['tr', null, ...cells.map((c, n) => [tag, { class: t.align[n] && 'to-' + t.align[n] }, ...inner(c.tokens)])];
  switch (t.type) {
    case 'space': case 'def': return [];
    case 'paragraph': return [['p', null, ...inner(t.tokens)]];
    case 'heading': return [['h' + Math.min(6, t.depth + 1), null, ...inner(t.tokens)]]; // the title of the post is the h1
    case 'strong': case 'em': case 'del': case 'blockquote': return [[t.type, null, ...inner(t.tokens)]];
    case 'list': return [[t.ordered ? 'ol' : 'ul', { start: t.ordered && t.start !== 1 && t.start }, ...t.items.map(i => ['li', { class: i.task && 'task' }, ...inner(i.tokens)])]];
    case 'checkbox': return [t.checked ? '☑ ' : '☐ '];
    case 'code': return [['pre', { tabindex: 0 }, ['code', null, t.text]]];
    case 'codespan': return [['code', null, t.text]];
    case 'table': return [['div', { class: 'wide', tabindex: 0 }, ['table', null, ['thead', null, row('th', t.header)], ['tbody', null, ...t.rows.map(r => row('td', r))]]]];
    case 'hr': case 'br': return [[t.type]];
    case 'link': return anchor(t.href, flat(t.tokens), inner(t.tokens));
    case 'image': return anchor(t.href, '', [words(t)]);
    case 'html': return /^<br\s*\/?>$/i.test(t.raw) ? [['br']] : t.block ? [['p', { class: 'raw' }, t.raw.trim()]] : [t.raw];
    default: return t.tokens ? inner(t.tokens) : [words(t)];
  }
}

const lex = text => new Lexer({ ...getDefaults(), breaks: true, tokenizer: new Japanese() }).lex(text);

// tree shows a text that is nested too deeply to be meant as it was written.
export function tree(text) {
  try { return elements(lex(text), 0); } catch { return [['p', { class: 'raw' }, text]]; }
}

// plain is the text in one line without the marks, for a list.
export function plain(text) {
  const join = nodes => nodes.map(n => typeof n === 'string' ? n : /^(strong|em|del|code|a|span)$/.test(n[0]) ? join(n.slice(2)) : ' ' + join(n.slice(2)) + ' ').join('');
  return join(tree(text)).replace(/\s+/g, ' ').trim();
}
