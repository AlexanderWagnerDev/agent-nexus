import assert from 'node:assert/strict';
import test from 'node:test';
import { renderMarkdown, highlightCode, escapeHtml } from '../assets/markdown.js';
import { describeTool, parseToolInput } from '../assets/chat-format.js';

test('escapes raw HTML instead of rendering it', () => {
  const html = renderMarkdown('<img src=x onerror=alert(1)>');
  assert.ok(html.includes('&lt;img'));
  assert.ok(!html.includes('<img'));
});

test('renders headings, emphasis, inline code and safe links', () => {
  const html = renderMarkdown('# Title\n\n**bold** and *italic* with `code` and [docs](https://example.com).');
  assert.ok(html.includes('<h1>Title</h1>'));
  assert.ok(html.includes('<strong>bold</strong>'));
  assert.ok(html.includes('<em>italic</em>'));
  assert.ok(html.includes('<code>code</code>'));
  assert.ok(html.includes('href="https://example.com"'));
});

test('does not create javascript: links', () => {
  const html = renderMarkdown('[click](javascript:alert(1))');
  assert.ok(!html.includes('href="javascript:'));
});

test('renders fenced code with language and copy control', () => {
  const html = renderMarkdown('```go\nfunc main() { return 1 }\n```');
  assert.ok(html.includes('class="md-code"'));
  assert.ok(html.includes('md-code-lang">go'));
  assert.ok(html.includes('md-copy'));
  assert.ok(html.includes('tok-key">func'));
});

test('highlights diff lines', () => {
  const html = highlightCode('+added\n-removed\n@@ hunk', 'diff');
  assert.ok(html.includes('diff-add'));
  assert.ok(html.includes('diff-del'));
  assert.ok(html.includes('diff-hunk'));
});

test('renders GFM tables', () => {
  const html = renderMarkdown('| Name | Value |\n| --- | --- |\n| a | 1 |');
  assert.ok(html.includes('<table>'));
  assert.ok(html.includes('<th>Name</th>'));
  assert.ok(html.includes('<td>1</td>'));
});

test('preserves code content escaping', () => {
  const html = renderMarkdown('```html\n<script>alert(1)</script>\n```');
  assert.ok(html.includes('&lt;script&gt;'));
  assert.ok(!html.includes('<script>'));
});

test('escapes attribute-breaking quotes', () => {
  assert.equal(escapeHtml('" onmouseover="x'), '&quot; onmouseover=&quot;x');
});

test('bounds blockquote recursion for hostile transcripts', () => {
  // A long run of ">" used to recurse once per level and throw a stack
  // overflow while rendering an otherwise harmless message.
  const html = renderMarkdown(`${'>'.repeat(5000)} deep`);
  assert.ok(html.includes('deep'));
  assert.ok(html.includes('<blockquote>'));
});

test('renders footnotes with back references', () => {
  const html = renderMarkdown('A claim.[^1]\n\n[^1]: The source with **detail**.');
  assert.ok(html.includes('footnote-ref'));
  assert.ok(html.includes('href="#fn-1"'));
  assert.ok(html.includes('<section class="footnotes">'));
  assert.ok(html.includes('<li id="fn-1">'));
  assert.ok(html.includes('<strong>detail</strong>'));
});

test('footnote content is escaped', () => {
  const html = renderMarkdown('x[^a]\n\n[^a]: <img src=x onerror=alert(1)>');
  assert.ok(html.includes('&lt;img'));
  assert.ok(!html.includes('<img'));
});

test('renders nested task lists', () => {
  const html = renderMarkdown('- [ ] parent\n  - [x] child');
  assert.ok(html.includes('class="task"'));
  assert.ok(html.includes('child'));
  assert.ok(html.includes('<ul><li class="task">'));
  assert.ok(html.includes('task-check">x'));
});

test('renders long bracket runs without quadratic backtracking', () => {
  // The link regex used `[^\]]+`; a run of thousands of "[" made it backtrack
  // quadratically and froze the browser tab while rendering one message.
  const started = Date.now();
  const html = renderMarkdown(`${'['.repeat(40000)}](https://example.com`);
  const elapsed = Date.now() - started;
  assert.ok(elapsed < 3000, `rendering took ${elapsed} ms`);
  assert.ok(html.includes('example.com') || html.length > 0);
});

test('renders a very long bracket run in linear time', () => {
  // Even excluding "]" from the label left up to 1000 characters scanned at
  // every "[" position: 400 KiB took about four seconds. The label must not
  // contain "[" either, or the scan restarts inside every bracket of the run.
  const started = Date.now();
  const html = renderMarkdown('['.repeat(400000));
  const elapsed = Date.now() - started;
  assert.ok(elapsed < 1000, `rendering took ${elapsed} ms`);
  assert.ok(html.includes('['.repeat(400000)));
});

test('renders long list continuations in linear time', () => {
  // Appending a continuation line re-copied the growing item string, which
  // was quadratic: 40k lines took seconds and the live chat re-renders while a
  // message streams.
  const lines = ['- item'];
  for (let i = 0; i < 40000; i += 1) lines.push(`continuation ${i}`);
  const started = Date.now();
  const html = renderMarkdown(lines.join('\n'));
  const elapsed = Date.now() - started;
  assert.ok(elapsed < 1000, `rendering took ${elapsed} ms`);
  assert.ok(html.includes('continuation 39999'));
});

test('does not treat a footnote definition inside a code fence as a footnote', () => {
  const html = renderMarkdown('```bash\n[^1]: echo not a footnote\n```');
  assert.ok(html.includes('not a footnote'), html);
  assert.ok(html.includes('md-code'), html);
  assert.ok(!html.includes('class="footnotes"'), html);
});

test('a fence line with trailing text does not end a code block', () => {
  // renderBlocks only closes on "```" alone; the footnote pre-pass must use
  // the same rule, or a definition after the block is swallowed.
  const html = renderMarkdown('```bash\n```text\n```\n[^1]: source\na claim[^1]');
  assert.ok(html.includes('class="footnotes"'), html);
  assert.ok(html.includes('<li id="fn-1">'), html);
});

test('still renders links next to bracket-heavy text', () => {
  // A long run of "[" must not swallow the link that follows. The renderer
  // falls back to the autolinker for the bare URL, which is still a link.
  const html = renderMarkdown(`${'['.repeat(500)} [docs](https://example.com/a)`);
  assert.ok(html.includes('href="https://example.com/a"'), html.slice(-200));
  assert.ok(!html.includes('javascript:'));
});

test('a label that grows when escaped is still rendered', () => {
  // escapeHtml expands "&" to "&amp;", so a 150-character label becomes 250
  // characters after escaping. The limit must apply to the original text, or a
  // valid link silently turns into plain text.
  const label = 'A & B '.repeat(25);
  assert.equal(label.length, 150);
  const html = renderMarkdown(`[${label}](mailto:help@example.com)`);
  assert.ok(html.includes('href="mailto:help@example.com"'), html.slice(0, 200));
  assert.ok(html.includes('&amp;'));
});

test('highlights long escaped runs in linear time', () => {
  // The string alternative rescanned the tail after every quote and the
  // comment alternative at every marker: each of these took seconds for
  // 100 KiB before the tokenizer became a single linear pass.
  const cases = [
    ['"\\'.repeat(50000), 'javascript'],
    ['/*'.repeat(50000), 'javascript'],
    ['<!--'.repeat(50000), 'html'],
  ];
  const started = Date.now();
  for (const [source, lang] of cases) {
    assert.ok(highlightCode(source, lang).length > 0);
  }
  const elapsed = Date.now() - started;
  assert.ok(elapsed < 1000, `highlighting took ${elapsed} ms`);
});

test('parses JSON tool input and summarises a shell command', () => {
  const described = describeTool('bash', '{"command":"npm test","description":"Run tests"}');
  assert.equal(described.kind, 'terminal');
  assert.equal(described.label, 'Ran command');
  assert.equal(described.detail, 'npm test');
});

test('summarises a Codex file change as a diff', () => {
  const input = JSON.stringify({ type: 'fileChange', changes: [{ path: 'src/app.ts', diff: '@@ -1 +1 @@\n-old\n+new' }] });
  const described = describeTool('fileChange', input);
  assert.equal(described.kind, 'edit');
  assert.equal(described.detail, 'src/app.ts');
  assert.match(described.diff, /diff --git a\/src\/app.ts/);
});

test('invalid tool input stays raw instead of throwing', () => {
  assert.equal(parseToolInput('{broken'), null);
  const described = describeTool('custom', 'not json');
  assert.equal(described.detail, 'not json');
});

test('colours strings and numbers in languages without comments', () => {
  // JSON has no comment pattern; the group offsets must still line up.
  const html = highlightCode('{"a": 1, "b": "s"}', 'json');
  assert.ok(html.includes('<span class="tok-str">&quot;a&quot;</span>'), html);
  assert.ok(html.includes('<span class="tok-num">1</span>'), html);
  assert.ok(!html.includes('<span class="tok-com">&quot;a&quot;</span>'), html);
});
