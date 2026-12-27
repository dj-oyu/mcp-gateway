// Run by TestMarkdown_JapaneseEmphasisAndNothingButText, or with node.
import assert from 'node:assert/strict';
import { plain, tree } from './markdown.js';

const show = n => typeof n === 'string' ? n : '<' + n[0] + Object.entries(n[1] ?? {}).filter(([k, v]) => v != null && v !== false && !['target', 'rel', 'tabindex'].includes(k)).map(([k, v]) => ' ' + k + '=' + v).join('') + '>' + n.slice(2).map(show).join('') + (n.length > 2 ? '</' + n[0] + '>' : '');
const html = text => tree(text).map(show).join('');
const line = (text, want) => assert.equal(html(text), '<p>' + want + '</p>', text);

// Punctuation on the inner side of a mark, no space on the outer one.
line('**「語」**です', '<strong>「語」</strong>です');
line('これは**「語」**です', 'これは<strong>「語」</strong>です');
line('**語。**次', '<strong>語。</strong>次');
line('一、**語、**二', '一、<strong>語、</strong>二');
line('前**（注）**後', '前<strong>（注）</strong>後');
line('**『題』**、**【重要】**、**〈a〉**と**終わり！**次', '<strong>『題』</strong>、<strong>【重要】</strong>、<strong>〈a〉</strong>と<strong>終わり！</strong>次');
line('**重要(important)**です', '<strong>重要(important)</strong>です');
line('彼は**“引用”**と', '彼は<strong>“引用”</strong>と');
line('API**(必須)**が', 'API<strong>(必須)</strong>が');
line('**100%**です。**❗注意❗**です', '<strong>100%</strong>です。<strong>❗注意❗</strong>です');
line('**`code`**は、**[「題」](https://e.com/a)**です', '<strong><code>code</code></strong>は、<strong><a href=https://e.com/a>「題」</a><span class=meta> (e.com)</span></strong>です');
line('葛\u{e0100}**「語」**です', '葛\u{e0100}<strong>「語」</strong>です');
line('**"인용"**은 **“中文。”**都是', '<strong>"인용"</strong>은 <strong>“中文。”</strong>都是');
// The same for the other marks, and one inside another.
line('*「語」*です、*語。*次', '<em>「語」</em>です、<em>語。</em>次');
line('~~「語」~~です、~~語。~~次', '<del>「語」</del>です、<del>語。</del>次');
line('***「語」***です', '<em><strong>「語」</strong></em>です');
line('**外*中。*「外」**です', '<strong>外<em>中。</em>「外」</strong>です');
line('**~~「古」~~「新」**です', '<strong><del>「古」</del>「新」</strong>です');
line('「_語_」 _語。_ と', '「<em>語</em>」 <em>語。</em> と');
// Not marks.
line('10~20個、30~40個', '10~20個、30~40個');
line('変数_名前_一覧 と snake_case_name', '変数_名前_一覧 と snake_case_name');
line('** 語 ** と **語', '** 語 ** と **語');
line('\\*\\*「語」\\*\\*と`**「語」**`', '**「語」**と<code>**「語」**</code>');
// Without CJK nothing differs from CommonMark.
line('foo**(bar)**baz, **(bar)** and *a **b** c*', 'foo**(bar)**baz, <strong>(bar)</strong> and <em>a <strong>b</strong> c</em>');
line('**a *b** c*, 5 * 3 * 2', '<em><em>a <em>b</em></em> c</em>, 5 * 3 * 2');
line('*foo**bar**baz* ***a** b* ***a* b**', '<em>foo<strong>bar</strong>baz</em> <em><strong>a</strong> b</em> <strong><em>a</em> b</strong>');

// The pages load nothing and run nothing, and a link shows where it leads.
line('<img src=x onerror=alert(1)> a <b>b</b><br>c', '<img src=x onerror=alert(1)> a <b>b</b><br>c');
assert.deepEqual(tree('<script>a</script>'), [['p', { class: 'raw' }, '<script>a</script>']]);
assert.deepEqual(tree('<img src=x>'), [['p', { class: 'raw' }, '<img src=x>']]);
line('![絵](https://e.com/a.png)', '<a href=https://e.com/a.png>画像: 絵</a><span class=meta> (e.com)</span>');
line('[a](javascript:x) [b](data:text/html,x) [c](/ui/logout) [d](vbscript:x)', 'a (javascript:x) b (data:text/html,x) c (/ui/logout) d (vbscript:x)');
line('[bank.example](https://evil.example/x) [https://bank.example](https://bank.example@evil.example)', '<a href=https://evil.example/x>bank.example</a><span class=meta> (evil.example)</span> <a href=https://bank.example@evil.example/>https://bank.example</a><span class=meta> (evil.example)</span>');
line('https://e.com/aを見て、https://e.com）と', '<a href=https://e.com/a>https://e.com/a</a>を見て、<a href=https://e.com/>https://e.com</a>）と');
line('[a](https://e.com?a=1&amp;b=2) [b](java&#115;cript:x)', '<a href=https://e.com/?a=1&b=2>a</a><span class=meta> (e.com)</span> b (javascript:x)');

// Blocks.
assert.equal(html('# 題\n一\n二\n- a\n  - **「b」**（c）\n- [x] d\n\n3. e\n4. f'), '<h2>題</h2><p>一<br>二</p><ul><li>a<ul><li><strong>「b」</strong>（c）</li></ul></li><li class=task>☑ d</li></ul><ol start=3><li>e</li><li>f</li></ol>');
assert.equal(html('|a|b|\n|-|-:|\n|**「1」**です|2<br>3|'), '<div class=wide><table><thead><tr><th>a</th><th class=to-right>b</th></tr></thead><tbody><tr><td><strong>「1」</strong>です</td><td class=to-right>2<br>3</td></tr></tbody></table></div>');
assert.equal(html('```sh\n<a> **b**\n```\n> 引用\n\n---'), '<pre><code><a> **b**</code></pre><blockquote><p>引用</p></blockquote><hr>');
line('&lt;b&gt; &amp;amp; &#12354;&#x3044; &copy;', '<b> &amp; あい &copy;');
assert.equal(plain('## 題\n出典：**「a」**です\n\n- x `c`\n- [y](https://e.com)\n\n|a|b|\n|-|-|\n|1|2|'), '題 出典：「a」です x c y (e.com) a b 1 2');

// Whatever is written, the page must not hang or break.
for (const text of ['>'.repeat(16000), '*a '.repeat(2700) + 'a* '.repeat(2700), '**「'.repeat(4000) + '」**'.repeat(1300), '['.repeat(16000), '_a'.repeat(8000), '- '.repeat(8000), '|a'.repeat(4000) + '\n' + '|-'.repeat(4000), '&#1114111;&#x110000;&#999999;']) {
  const start = performance.now();
  tree(text);
  assert(performance.now() - start < 2000, text.slice(0, 20));
}
