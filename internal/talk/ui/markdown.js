'use strict';
// The Markdown that AI apps write, made from elements: no innerHTML, and HTML in the text stays text.
// The text is not trusted. Nothing is loaded from it, web links say where they lead, and the work is
// bounded: a mark is closed within REACH characters or it is an ordinary character.

const REACH = 2000;
const DEPTH = 8;

const FENCE = /^[ \t]*(`{3,}|~{3,})([^`]*)$/;
const HEADING = /^ {0,3}(#{1,6})[ \t]+(.*)$/;
const RULE = /^ {0,3}([-*_])[ \t]*(?:\1[ \t]*){2,}$/;
const QUOTE = /^ {0,3}> ?/;
const ITEM = /^([ \t]*)([-*+]|\d{1,9}[.)])([ \t]+|$)/;

const indentOf = (line) => line.length - line.trimStart().length;

function rich(text) {
  return el('div', { className: 'text' }, ...blocks(text.replace(/\r\n?/g, '\n').replaceAll('\t', '    ').split('\n'), 0));
}

function cellsOf(line) {
  const cells = [''];
  const row = line.trim().replace(/^\|/, '');
  for (let i = 0; i < row.length; i++) {
    if (row[i] === '\\' && row[i + 1] === '|') cells[cells.length - 1] += row[++i];
    else if (row[i] === '|') cells.push('');
    else cells[cells.length - 1] += row[i];
  }
  if (cells.length > 1 && !cells.at(-1).trim()) cells.pop();
  return cells.map((c) => c.trim());
}

// How the columns of the table that starts at line i are aligned, or null when none starts there.
function columnsAt(lines, i) {
  if (!lines[i].includes('|') || !/^[ |:-]*-[ |:-]*$/.test(lines[i + 1] || '')) return null;
  const marks = cellsOf(lines[i + 1]);
  if (marks.length !== cellsOf(lines[i]).length || !marks.every((m) => /^:?-+:?$/.test(m))) return null;
  return marks.map((m) => (m.endsWith(':') ? (m.startsWith(':') ? 'center' : 'right') : ''));
}

function startsBlock(lines, i) {
  const line = lines[i], item = ITEM.exec(line);
  return FENCE.test(line) || HEADING.test(line) || RULE.test(line) || QUOTE.test(line)
    || (item && item[3] && /^([-*+]|1[.)])$/.test(item[2])) || columnsAt(lines, i) !== null;
}

function blocks(lines, depth) {
  if (depth > DEPTH) return [el('p', { textContent: lines.join('\n') })];
  const out = [];
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    let m;
    if (!line.trim()) {
      i++;
    } else if ((m = FENCE.exec(line))) {
      const code = [], indent = indentOf(line);
      for (i++; i < lines.length; i++) {
        const end = lines[i].trim();
        if (end.length >= m[1].length && end === m[1][0].repeat(end.length)) break;
        code.push(lines[i].slice(Math.min(indent, indentOf(lines[i]))));
      }
      i++;
      out.push(el('pre', { textContent: code.join('\n') }));
    } else if ((m = HEADING.exec(line))) {
      // The page itself uses h1 and h2.
      out.push(el('h' + Math.min(6, m[1].length + 2), {}, ...inline(m[2], 0)));
      i++;
    } else if (RULE.test(line)) {
      out.push(el('hr'));
      i++;
    } else if (QUOTE.test(line)) {
      const inside = [];
      while (i < lines.length && QUOTE.test(lines[i])) inside.push(lines[i++].replace(QUOTE, ''));
      out.push(el('blockquote', {}, ...blocks(inside, depth + 1)));
    } else if (ITEM.test(line)) {
      const [list, next] = listAt(lines, i, depth);
      out.push(list);
      i = next;
    } else if (columnsAt(lines, i)) {
      const align = columnsAt(lines, i);
      const row = (tag, l) => {
        const cells = cellsOf(l);
        return el('tr', {}, ...align.map((className, n) => el(tag, { className }, ...inline(cells[n] || '', 0))));
      };
      const head = el('thead', {}, row('th', line)), body = el('tbody');
      for (i += 2; i < lines.length && lines[i].includes('|'); i++) body.append(row('td', lines[i]));
      // It scrolls by itself, so it must be reachable with the keyboard too.
      out.push(el('div', { className: 'table', tabIndex: 0 }, el('table', {}, head, body)));
    } else {
      const start = i++;
      while (i < lines.length && lines[i].trim() && !startsBlock(lines, i)) i++;
      out.push(el('p', {}, ...inline(lines.slice(start, i).join('\n').trim(), 0)));
    }
  }
  return out;
}

// One list, and the line after it. What is indented more than the first mark belongs to the item.
function listAt(lines, i, depth) {
  const [, lead, mark] = ITEM.exec(lines[i]);
  const numbered = /\d/.test(mark), base = lead.length;
  const list = el(numbered ? 'ol' : 'ul');
  if (numbered) list.start = parseInt(mark, 10);
  const sibling = (line) => {
    const m = ITEM.exec(line);
    return m && m[1].length <= base && /\d/.test(m[2]) === numbered && !RULE.test(line) ? m : null;
  };
  for (let m; i < lines.length && (m = sibling(lines[i]));) {
    const width = m[0].length, inside = [lines[i].slice(width)];
    for (i++; i < lines.length; i++) {
      const line = lines[i];
      if (!line.trim()) {
        let next = i;
        while (next < lines.length && !lines[next].trim()) next++;
        const goesOn = next < lines.length && (indentOf(lines[next]) > base || sibling(lines[next]));
        if (!goesOn) break;
        inside.push(...lines.slice(i, next));
        i = next - 1;
      } else if (indentOf(line) > base) {
        inside.push(line.slice(Math.min(width, indentOf(line))));
      } else if (ITEM.test(line) || !lines[i - 1].trim() || startsBlock(lines, i)) {
        break;
      } else {
        inside.push(line); // the rest of a sentence, not indented
      }
    }
    const task = /^\[([ xX])\] /.exec(inside[0]);
    if (task) inside[0] = inside[0].slice(4);
    const made = blocks(inside, depth + 1);
    if (made[0]?.tagName === 'P') made.splice(0, 1, ...made[0].childNodes);
    const sign = task && el('span', { className: 'task', role: 'img', ariaLabel: task[1] === ' ' ? '未完了' : '完了', textContent: task[1] === ' ' ? '☐' : '☑' });
    list.append(el('li', { className: task ? 'todo' : '' }, sign, ...made));
  }
  return [list, i];
}

const isWord = (c) => c !== undefined && /[\p{L}\p{N}]/u.test(c);

// Where `close` is, for the opening bracket at `i`.
function closing(s, i, open, close) {
  const end = Math.min(s.length, i + REACH);
  for (let depth = 0; i < end; i++) {
    if (s[i] === '\\') i++;
    else if (s[i] === open) depth++;
    else if (s[i] === close && --depth === 0) return i;
  }
  return -1;
}

// Where the emphasis that opens at `i` ends.
function emphasisEnd(s, i, mark) {
  if (!s[i + mark.length] || /\s/.test(s[i + mark.length]) || (mark[0] === '_' && isWord(s[i - 1]))) return -1;
  const end = Math.min(s.length, i + REACH);
  for (let j = i + mark.length + 1; j < end; j++) {
    if (s[j] === '\\') {
      j++;
    } else if (s[j] === mark[0]) {
      let run = 1;
      while (s[j + run] === mark[0]) run++;
      const fits = mark.length === 1 ? run !== 2 : run >= 2;
      if (fits && !/\s/.test(s[j - 1]) && !(mark[0] === '_' && isWord(s[j + run]))) return j + run - mark.length;
      j += run - 1;
    }
  }
  return -1;
}

// A web link names the site it leads to, unless it already shows the whole address. Anything else,
// mostly files on that machine, cannot be opened from here.
function link(label, to) {
  let url = null;
  try {
    url = new URL(to);
  } catch { /* a path */ }
  if (url?.protocol !== 'https:' && url?.protocol !== 'http:') {
    const line = /(?::|#L)(\d+)(?:[:-]L?\d+)?$/.exec(to);
    const name = label.replaceAll('`', '') || to;
    return [el('code', { title: to, textContent: name + (line && !/\d$/.test(name) ? ':' + line[1] : '') })];
  }
  const a = el('a', { href: url.href, target: '_blank', rel: 'noopener noreferrer' }, ...(label ? inline(label, DEPTH) : [to]));
  return label && label !== to ? [a, el('span', { className: 'soft', textContent: `（${url.host}）` })] : [a];
}

function inline(s, depth) {
  const out = [];
  let plain = '';
  const put = (...nodes) => {
    if (plain) out.push(plain);
    plain = '';
    out.push(...nodes);
  };
  for (let i = 0; i < s.length;) {
    const c = s[i];
    if (c === '\\' && /[!-/:-@[-`{-~]/.test(s[i + 1] || '')) {
      plain += s[i + 1];
      i += 2;
      continue;
    }
    if (c === '`') {
      let run = 1;
      while (s[i + run] === '`') run++;
      const near = s.slice(i + run, i + run + REACH), mark = '`'.repeat(run);
      let at = run < REACH ? near.indexOf(mark) : -1;
      while (at >= 0 && near[at + run] === '`') { // a longer run does not close it
        while (near[at] === '`') at++;
        at = near.indexOf(mark, at);
      }
      if (at > 0) {
        put(el('code', { textContent: near.slice(0, at).replace(/^ (.*[^ ].*) $/s, '$1') }));
        i += run + at + run;
      } else {
        plain += mark;
        i += run;
      }
      continue;
    }
    // Links stay out of links: the deepest level has none.
    if (depth < DEPTH && (c === '[' || (c === '!' && s[i + 1] === '['))) {
      const open = c === '!' ? i + 1 : i, mid = closing(s, open, '[', ']');
      const end = mid > 0 && s[mid + 1] === '(' ? closing(s, mid + 1, '(', ')') : -1;
      if (end > 0) {
        const to = s.slice(mid + 2, end).trim().replace(/ +"[^"]*"$/, '').replace(/^<([^<>]*)>$/, '$1');
        if (to) {
          put(...link(s.slice(open + 1, mid) || (c === '!' ? '画像' : ''), to));
          i = end + 1;
          continue;
        }
      }
    }
    if (depth < DEPTH && c === 'h' && !/[A-Za-z0-9]/.test(s[i - 1] || '')) {
      const m = /^https?:\/\/[!#-;=?-_a-z~]+/.exec(s.slice(i, i + REACH));
      if (m) {
        let to = m[0].replace(/[.,;:!?'*_~]+$/, '');
        while (/[)\]]$/.test(to) && to.split(/[([]/).length < to.split(/[)\]]/).length) to = to.slice(0, -1);
        if (URL.canParse(to)) {
          put(...link('', to));
          i += to.length;
          continue;
        }
      }
    }
    if (c === '<') {
      const m = /^<br ?\/?>/i.exec(s.slice(i, i + 6));
      if (m) {
        put(el('br'));
        i += m[0].length;
        continue;
      }
    }
    if (c === '*' || c === '_' || c === '~') {
      const double = s[i + 1] === c;
      const mark = double ? c + c : c;
      const end = c === '~' && !double ? -1 : emphasisEnd(s, i, mark);
      if (end > 0 && depth < DEPTH - 1) {
        put(el(c === '~' ? 's' : double ? 'b' : 'i', {}, ...inline(s.slice(i + mark.length, end), depth + 1)));
        i = end + mark.length;
      } else {
        plain += mark;
        i += mark.length;
      }
      continue;
    }
    plain += c;
    i++;
  }
  put();
  return out;
}
