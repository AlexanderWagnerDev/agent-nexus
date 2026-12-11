/* Safe, dependency-free Markdown and code rendering for the AgentNexus chat.
 *
 * The renderer escapes all input before emitting tags. Raw HTML is never
 * interpreted, and links are restricted to http(s) and mailto URLs.
 */

import { t } from './i18n.js';

const HTML_ESCAPES = {
  '&': '&amp;',
  '<': '&lt;',
  '>': '&gt;',
  '"': '&quot;',
  "'": '&#39;',
};

export function escapeHtml(value) {
  return String(value ?? '').replace(/[&<>"']/g, (ch) => HTML_ESCAPES[ch]);
}

const LANGUAGE_ALIASES = {
  js: 'javascript', jsx: 'javascript', mjs: 'javascript', cjs: 'javascript',
  ts: 'typescript', tsx: 'typescript',
  py: 'python', sh: 'bash', shell: 'bash', zsh: 'bash', ps1: 'powershell',
  yml: 'yaml', md: 'markdown', rs: 'rust', cs: 'csharp', cpp: 'cpp', cxx: 'cpp',
  patch: 'diff',
};

const KEYWORDS = {
  javascript: 'const let var function return if else for while do switch case break continue new class extends import export from default async await try catch finally throw typeof instanceof in of this null undefined true false',
  typescript: 'const let var function return if else for while do switch case break continue new class extends implements interface type enum import export from default async await try catch finally throw typeof instanceof in of this null undefined true false readonly public private protected abstract as satisfies',
  python: 'def class return if elif else for while break continue import from as try except finally raise with lambda yield async await pass global nonlocal True False None and or not in is',
  go: 'package import func var const type struct interface map chan go defer select case default if else for range switch break continue return fallthrough goto nil true false',
  rust: 'fn let mut pub use mod struct enum trait impl for while loop if else match return async await move where crate super self Self true false unsafe dyn const static ref',
  java: 'public private protected class interface enum extends implements import package static final void int long double float boolean char byte short if else for while do switch case break continue return new try catch finally throw throws this super null true false',
  csharp: 'public private protected internal class interface enum struct record namespace using static readonly const void int long double float bool string var if else for foreach while do switch case break continue return new try catch finally throw this base null true false async await',
  bash: 'if then else elif fi for while do done case esac function in export local readonly return exit set unset echo cd pwd source alias',
  sql: 'select from where join left right inner outer on group by order having insert into values update set delete create table index view drop alter add primary key foreign references and or not null is as limit offset union all distinct',
  json: 'true false null',
  yaml: 'true false null',
  powershell: 'param function if else elseif foreach for while do switch return throw try catch finally begin process end filter in',
};

const LITERALS = new Set(['true', 'false', 'null', 'undefined', 'nil', 'None', 'True', 'False']);

// A run of "[" characters used to make the link pattern backtrack
// quadratically. The label cannot contain "]" anyway, and excluding "[" as
// well makes a run of brackets fail in constant time per position instead of
// scanning up to 1000 characters each time. The bounds keep the scan linear on
// escaped text; a label that is short in the source but long after escaping is
// accepted by the raw check in renderLink.
const LINK_PATTERN = /\[([^\[\]\n]{1,1000})\]\((https?:\/\/[^\s)]{1,4096}|mailto:[^\s)]{1,4096})\)/g;
const LINK_LABEL_MAX = 200;
const LINK_URL_MAX = 2048;

// renderLink rebuilds one explicit link. The escaped label and URL are only
// emitted after the raw length limits pass, so HTML-escaping expansion cannot
// turn a valid link into plain text.
function renderLink(match, label, url, stash) {
  const rawLabel = unescapeHtml(label);
  const rawURL = unescapeHtml(url);
  if (rawLabel.length > LINK_LABEL_MAX || rawURL.length > LINK_URL_MAX) {
    return match;
  }
  return stash(`<a href="${url}" target="_blank" rel="noreferrer noopener">${label}</a>`);
}

// unescapeHtml reverses escapeHtml for the five entities it emits, so a length
// check can be done on the original characters.
function unescapeHtml(value) {
  return String(value ?? '')
    .replace(/&lt;/g, '<')
    .replace(/&gt;/g, '>')
    .replace(/&quot;/g, '"')
    .replace(/&#39;/g, "'")
    .replace(/&amp;/g, '&');
}

function normalizeLang(lang) {
  const value = String(lang || '').trim().toLowerCase();
  return LANGUAGE_ALIASES[value] || value;
}

// Comment syntax per language. A block comment only runs until its closing
// marker; once none is found the tokenizer stops looking instead of rescanning
// the rest of the input at every marker.
function commentSyntax(lang) {
  if (['python', 'bash', 'yaml', 'toml', 'ruby'].includes(lang)) return { line: '#' };
  if (lang === 'sql') return { line: '--' };
  if (lang === 'html' || lang === 'xml') return { blockOpen: '<!--', blockClose: '-->' };
  if (['javascript', 'typescript', 'go', 'rust', 'java', 'csharp', 'cpp', 'c', 'php', 'css'].includes(lang)) {
    return { line: '//', blockOpen: '/*', blockClose: '*/' };
  }
  return null;
}

function wrapToken(text, cls) {
  return `<span class="tok-${cls}">${escapeHtml(text)}</span>`;
}

const isDigit = (ch) => ch >= '0' && ch <= '9';
const isWordChar = (code) => (code >= 48 && code <= 57) || (code >= 65 && code <= 90) || (code >= 97 && code <= 122) || code === 95;
const identStart = (code) => (code >= 65 && code <= 90) || (code >= 97 && code <= 122) || code === 95 || code === 36;
const identPart = (code) => identStart(code) || (code >= 48 && code <= 57);

/** Highlight one code block. Unknown languages are escaped but not coloured.
 *  The scan is one linear pass: every character is visited once and a failed
 *  string or block-comment scan is never repeated for the same kind. */
export function highlightCode(code, lang) {
  const language = normalizeLang(lang);
  if (language === 'diff' || language === 'patch') return highlightDiff(code);
  const keywords = new Set((KEYWORDS[language] || '').split(/\s+/).filter(Boolean));
  const syntax = commentSyntax(language);
  const source = String(code ?? '');
  const size = source.length;
  // Starts before the recorded position cannot begin a string: a failed scan
  // proved that no unescaped closing quote exists between it and that
  // position, so caching the furthest failure keeps the pass linear.
  const noStringBefore = { '"': 0, "'": 0, '`': 0 };
  let noBlockComment = false;
  let out = '';
  let plain = 0;
  let i = 0;
  const token = (end, cls) => {
    out += escapeHtml(source.slice(plain, i)) + wrapToken(source.slice(i, end), cls);
    i = end;
    plain = end;
  };
  while (i < size) {
    const ch = source[i];
    if (syntax?.blockOpen && !noBlockComment && source.startsWith(syntax.blockOpen, i)) {
      const close = source.indexOf(syntax.blockClose, i + syntax.blockOpen.length);
      if (close < 0) {
        noBlockComment = true;
      } else {
        token(close + syntax.blockClose.length, 'com');
        continue;
      }
    }
    if (syntax?.line && source.startsWith(syntax.line, i)) {
      let end = source.indexOf('\n', i);
      if (end < 0) end = size;
      token(end, 'com');
      continue;
    }
    if ((ch === '"' || ch === "'" || ch === '`') && i >= noStringBefore[ch]) {
      let j = i + 1;
      let failure = -1;
      while (j < size) {
        const next = source[j];
        if (next === '\\') {
          const escaped = source[j + 1];
          if (escaped === undefined || escaped === '\n' || escaped === '\r' || escaped === '\u2028' || escaped === '\u2029') {
            // The old token regex used "\\." which cannot match a line
            // terminator; keep that behavior exactly.
            failure = j;
            break;
          }
          j += 2;
          continue;
        }
        if (next === ch) break;
        j += 1;
      }
      if (failure < 0 && j < size) {
        token(j + 1, 'str');
        continue;
      }
      if (failure < 0) failure = size;
      if (failure > noStringBefore[ch]) noStringBefore[ch] = failure;
      i += 1;
      continue;
    }
    if (isDigit(ch) && !isWordChar(source.charCodeAt(i - 1))) {
      let j = i;
      while (j < size && isDigit(source[j])) j += 1;
      let end = -1;
      if (source[j] === '.' && isDigit(source[j + 1])) {
        let k = j + 1;
        while (k < size && isDigit(source[k])) k += 1;
        if (!isWordChar(source.charCodeAt(k))) end = k;
      }
      // The regex preferred the longest form that ends on a word boundary,
      // falling back from "1.5x" to "1".
      if (end < 0 && !isWordChar(source.charCodeAt(j))) end = j;
      if (end > 0) {
        token(end, 'num');
        continue;
      }
    }
    const code = source.charCodeAt(i);
    if (identStart(code)) {
      let j = i + 1;
      while (j < size && identPart(source.charCodeAt(j))) j += 1;
      const word = source.slice(i, j);
      if (keywords.has(word)) token(j, 'key');
      else if (LITERALS.has(word)) token(j, 'lit');
      else i = j;
      continue;
    }
    i += 1;
  }
  return out + escapeHtml(source.slice(plain));
}

function highlightDiff(code) {
  return String(code ?? '').split('\n').map((line) => {
    let cls = '';
    if (/^(diff --git|index |--- |\+\+\+ )/.test(line)) cls = 'file';
    else if (/^@@/.test(line)) cls = 'hunk';
    else if (/^\+/.test(line)) cls = 'add';
    else if (/^-/.test(line)) cls = 'del';
    const escaped = escapeHtml(line);
    return cls ? `<span class="diff-${cls}">${escaped}</span>` : escaped;
  }).join('\n');
}

function codeBlock(code, lang) {
  const language = normalizeLang(lang);
  const label = language || 'text';
  const safeLanguage = /^[a-z0-9+#._-]+$/i.test(language) ? language : 'text';
  return `<div class="md-code"><div class="md-code-head"><span class="md-code-lang">${escapeHtml(label)}</span><button class="md-copy" type="button" aria-label="${t('Copy code')}">${t('Copy')}</button></div><pre><code class="language-${safeLanguage}">${highlightCode(code, language)}</code></pre></div>`;
}

function isTableSeparator(line) {
  return /^\s*\|?\s*:?-{3,}:?\s*(\|\s*:?-{3,}:?\s*)+\|?\s*$/.test(line);
}

function splitTableRow(line) {
  let value = line.trim();
  if (value.startsWith('|')) value = value.slice(1);
  if (value.endsWith('|')) value = value.slice(0, -1);
  return value.split('|').map((cell) => cell.trim());
}

function renderTable(header, rows, defs = null) {
  const head = splitTableRow(header).map((cell) => `<th>${inline(cell, defs)}</th>`).join('');
  const body = rows.map((row) => `<tr>${splitTableRow(row).map((cell) => `<td>${inline(cell, defs)}</td>`).join('')}</tr>`).join('');
  return `<div class="table-wrap md-table"><table><thead><tr>${head}</tr></thead><tbody>${body}</tbody></table></div>`;
}

function renderList(lines, ordered, defs = null) {
  // Each item is a list of HTML fragments without its closing tag. Appending a
  // fragment is O(1); the old code re-copied the whole growing item string for
  // every continuation line, which was quadratic (a stack trace under one
  // bullet froze the tab).
  const items = [];
  let nested = [];
  const flushNested = () => {
    if (!nested.length || !items.length) { nested = []; return; }
    const childOrdered = /^\s*\d+\.\s+/.test(nested[0]);
    items[items.length - 1].push(renderList(nested, childOrdered, defs));
    nested = [];
  };
  for (const line of lines) {
    const marker = line.match(/^(\s*)([-*+]|\d+\.)\s+(.*)$/);
    if (marker) {
      if (marker[1].length >= 2 && items.length) {
        nested.push(line.replace(/^\s{2,}/, ''));
        continue;
      }
      flushNested();
      const text = marker[3];
      const task = text.match(/^\[( |x|X)\]\s+(.*)$/);
      items.push(task
        ? [`<li class="task"><span class="task-check">${task[1].toLowerCase() === 'x' ? 'x' : ''}</span>${inline(task[2], defs)}`]
        : [`<li>${inline(text, defs)}`]);
    } else if (nested.length) {
      nested.push(line);
    } else if (items.length) {
      items[items.length - 1].push(`<br>${inline(line.trim(), defs)}`);
    }
  }
  flushNested();
  const tag = ordered ? 'ol' : 'ul';
  return `<${tag}>${items.map((parts) => parts.join('') + '</li>').join('')}</${tag}>`;
}

// markdownMaxBlockquoteDepth bounds blockquote recursion. A transcript can
// contain a very long run of ">" characters, and unbounded recursion would
// throw a stack overflow while rendering an otherwise harmless message.
const markdownMaxBlockquoteDepth = 32;

function renderBlocks(source, defs = null, depth = 0) {
  const lines = String(source ?? '').replace(/\r\n?/g, '\n').split('\n');
  const out = [];
  let paragraph = [];
  const flush = () => {
    if (!paragraph.length) return;
    out.push(`<p>${paragraph.map((line) => inline(line, defs)).join('<br>')}</p>`);
    paragraph = [];
  };
  for (let i = 0; i < lines.length; i += 1) {
    const line = lines[i];
    const fence = line.match(/^\s*```([\w+#.-]*)\s*$/);
    if (fence) {
      flush();
      const body = [];
      i += 1;
      while (i < lines.length && !/^\s*```\s*$/.test(lines[i])) {
        body.push(lines[i]);
        i += 1;
      }
      out.push(codeBlock(body.join('\n'), fence[1]));
      continue;
    }
    if (!line.trim()) { flush(); continue; }
    const heading = line.match(/^(#{1,4})\s+(.+)$/);
    if (heading) {
      flush();
      const level = Math.min(4, heading[1].length);
      out.push(`<h${level}>${inline(heading[2], defs)}</h${level}>`);
      continue;
    }
    if (/^\s*(?:---+|\*\*\*+)\s*$/.test(line)) { flush(); out.push('<hr>'); continue; }
    if (/^\s*>\s?/.test(line)) {
      flush();
      const quote = [];
      while (i < lines.length && /^\s*>\s?/.test(lines[i])) {
        quote.push(lines[i].replace(/^\s*>\s?/, ''));
        i += 1;
      }
      i -= 1;
      const quoted = quote.join('\n');
      out.push(depth >= markdownMaxBlockquoteDepth
        ? `<blockquote><p>${inline(quoted, defs)}</p></blockquote>`
        : `<blockquote>${renderBlocks(quoted, defs, depth + 1)}</blockquote>`);
      continue;
    }
    if (/^\s*[-*+]\s+/.test(line)) {
      flush();
      const list = [];
      while (i < lines.length && (/^\s*[-*+]\s+/.test(lines[i]) || (list.length && lines[i].trim() && !/^\s*\d+\.\s+/.test(lines[i]) && !/^\s*(```|#)/.test(lines[i])))) {
        list.push(lines[i]);
        i += 1;
      }
      i -= 1;
      out.push(renderList(list, false, defs));
      continue;
    }
    if (/^\s*\d+\.\s+/.test(line)) {
      flush();
      const list = [];
      while (i < lines.length && (/^\s*\d+\.\s+/.test(lines[i]) || (list.length && lines[i].trim() && !/^\s*[-*+]\s+/.test(lines[i]) && !/^\s*(```|#)/.test(lines[i])))) {
        list.push(lines[i]);
        i += 1;
      }
      i -= 1;
      out.push(renderList(list, true, defs));
      continue;
    }
    if (line.includes('|') && i + 1 < lines.length && isTableSeparator(lines[i + 1])) {
      flush();
      const header = line;
      const rows = [];
      i += 2;
      while (i < lines.length && lines[i].includes('|') && lines[i].trim()) {
        rows.push(lines[i]);
        i += 1;
      }
      i -= 1;
      out.push(renderTable(header, rows, defs));
      continue;
    }
    paragraph.push(line);
  }
  flush();
  return out.join('\n');
}

function inline(text, defs = null) {
  let source = escapeHtml(text);
  const tokens = [];
  const stash = (html) => {
    tokens.push(html);
    return `\uE000${tokens.length - 1}\uE001`;
  };
  source = source.replace(/`([^`\n]+)`/g, (_match, code) => stash(`<code>${code}</code>`));
  if (defs && defs.size) {
    source = source.replace(/\[\^([A-Za-z0-9_.-]+)\]/g, (match, id) => defs.has(id)
      ? stash(`<sup class="footnote-ref"><a href="#fn-${id}" id="fnref-${id}">${id}</a></sup>`)
      : match);
  }
  // Bounded quantifiers are load-bearing: with `[^\]]+` a run of thousands of
  // "[" characters made this regex backtrack quadratically and froze the tab
  // for seconds on one agent message. The scan stays bounded on the escaped
  // text, and the raw limits are re-checked before emitting so escaping cannot
  // silently drop a link a user wrote (escapeHtml expands "&" to "&amp;").
  source = source.replace(LINK_PATTERN, (match, label, url) =>
    renderLink(match, label, url, stash));
  source = source.replace(/(^|[\s(])((?:https?:\/\/)[^\s<)]+)/g, (_match, lead, url) =>
    `${lead}${stash(`<a href="${url}" target="_blank" rel="noreferrer noopener">${url}</a>`)}`);
  source = source.replace(/\*\*([^*\n]+)\*\*/g, '<strong>$1</strong>');
  source = source.replace(/~~([^~\n]+)~~/g, '<del>$1</del>');
  source = source.replace(/(^|[^*])\*([^*\n]+)\*(?!\*)/g, '$1<em>$2</em>');
  source = source.replace(/\uE000(\d+)\uE001/g, (_match, index) => tokens[Number(index)] || '');
  return source;
}

/** Render Markdown to safe HTML. */
export function renderMarkdown(source) {
  const defs = new Map();
  const body = [];
  let fenced = false;
  for (const line of String(source ?? '').replace(/\r\n?/g, '\n').split('\n')) {
    // Mirror renderBlocks' fence rules exactly: a fence opens with an optional
    // language and closes only when nothing but whitespace follows the
    // backticks. A line like "```text" inside a block is code, not a closer.
    if (fenced) {
      if (/^\s*```\s*$/.test(line)) fenced = false;
    } else if (/^\s*```([\w+#.-]*)\s*$/.test(line)) {
      fenced = true;
    }
    // A "[^1]: ..." line inside a fenced code block is code, not a footnote
    // definition; removing it emptied the block and added a footnote section.
    const definition = !fenced && line.match(/^\[\^([A-Za-z0-9_.-]+)\]:\s*(.*)$/);
    if (definition) {
      defs.set(definition[1], definition[2]);
      continue;
    }
    body.push(line);
  }
  let html = renderBlocks(body.join('\n'), defs.size ? defs : null);
  if (defs.size) {
    const items = [...defs.entries()].map(([id, text]) =>
      `<li id="fn-${id}">${inline(text, defs)} <a class="footnote-back" href="#fnref-${id}" aria-label="${t('Back to reference')}">&#8617;</a></li>`).join('');
    html += `<section class="footnotes"><hr><ol>${items}</ol></section>`;
  }
  return html;
}
