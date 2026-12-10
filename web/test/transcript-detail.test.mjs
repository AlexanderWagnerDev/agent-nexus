import test from 'node:test';
import assert from 'node:assert/strict';

// The browser module reads and writes the transcript detail preference through
// localStorage; Node has no storage, so provide a tiny in-memory replacement.
const memory = new Map();
globalThis.localStorage = {
  getItem: (key) => (memory.has(key) ? memory.get(key) : null),
  setItem: (key, value) => memory.set(key, String(value)),
};

const { state } = await import('../assets/state.js');
const { describeTool } = await import('../assets/chat-format.js');
const {
  reasoningHtml, renderTranscriptMessage, renderTranscriptMessages, renderUserText, setTranscriptDetail, toolCardHtml,
  transcriptDetail, transcriptDetailOptions,
} = await import('../assets/components/transcript.js');

test('defaults to normal and rejects unknown levels', () => {
  assert.equal(transcriptDetail(), 'normal');
  setTranscriptDetail('neon');
  assert.equal(transcriptDetail(), 'normal');
});

test('hub preference wins over the device cache', () => {
  setTranscriptDetail('chat');
  state.settings = { ...state.settings, transcript_detail: 'full' };
  assert.equal(transcriptDetail(), 'full');
  state.settings = { ...state.settings, transcript_detail: undefined };
});

test('an unset hub preference keeps the device choice', () => {
  setTranscriptDetail('full');
  state.settings = { ...state.settings, transcript_detail: '' };
  assert.equal(transcriptDetail(), 'full');
  state.settings = { ...state.settings, transcript_detail: undefined };
});

test('chat level keeps tool rows in the DOM but hidden', () => {
  setTranscriptDetail('chat');
  const html = renderTranscriptMessages([{ kind: 'tool_call', tool_name: 'bash', tool_input: '{}' }]);
  assert.match(html, /<details class="tool-card done" hidden/);
});

test('chat level keeps reasoning and tool calls hidden instead of dropping them', () => {
  setTranscriptDetail('chat');
  assert.match(renderTranscriptMessage({ kind: 'reasoning', text: 'thinking' }), /turn-reasoning" hidden/);
  assert.match(renderTranscriptMessage({ kind: 'tool_call', tool_name: 'bash', tool_input: '{}' }), /tool-card done" hidden/);
});

test('full level expands reasoning and tool cards', () => {
  setTranscriptDetail('full');
  assert.match(reasoningHtml('thinking'), /<details class="reasoning-card" open>/);
  assert.match(toolCardHtml({ label: 'Run echo', kind: 'terminal' }, 'done'), /<details class="tool-card done" open>/);
});

test('the inline selector reflects the active level', () => {
  setTranscriptDetail('full');
  assert.match(transcriptDetailOptions(), /<option value="full" selected>/);
  assert.doesNotMatch(transcriptDetailOptions(), /<option value="chat" selected>/);
});

test('synthetic agent prompts are only shown at full detail', () => {
  const message = { role: 'user', text: '<environment_context>hidden</environment_context>' };
  setTranscriptDetail('normal');
  assert.equal(renderTranscriptMessage(message), '');
  setTranscriptDetail('full');
  assert.match(renderTranscriptMessage(message), /environment_context/);
});

test('a truncated tool preview offers the full output by call id', () => {
  setTranscriptDetail('normal');
  const html = toolCardHtml(describeTool('bash', '{"command":"go test"}', 'ok\n... (truncated)', 'call_1'), 'done');
  assert.match(html, /data-load-output="call_1"/);
  assert.match(html, /Load full output/);
  const complete = toolCardHtml(describeTool('bash', '{"command":"go test"}', 'ok', 'call_1'), 'done');
  assert.doesNotMatch(complete, /data-load-output/);
});

test('a tool call keeps its own output when no separate result row follows', () => {
  setTranscriptDetail('normal');
  const html = renderTranscriptMessages([{
    role: 'assistant', kind: 'tool_call', tool_name: 'shell',
    tool_input: '{"command":"echo hi"}', tool_output: 'hi', tool_call_id: 'call_2',
  }]);
  assert.match(html, /<pre class="tool-output">hi<\/pre>/);
});

test('renders pathological tag runs in linear time', () => {
  // [^>]* rescanned the whole tail at every "<image"/"<mention" when no ">"
  // followed: 120 KiB took seconds. A tag cannot contain "<", so the bounded
  // class fails in constant time per position.
  const started = Date.now();
  const mention = renderUserText('<mention'.repeat(20000));
  const image = renderUserText('<image'.repeat(20000));
  const elapsed = Date.now() - started;
  assert.ok(mention.includes('&lt;mention'.repeat(20000)));
  assert.ok(image.includes('&lt;image'.repeat(20000)));
  assert.ok(!mention.includes('<mention'));
  assert.ok(elapsed < 1000, `rendering took ${elapsed} ms`);
});

test('extracts attachment chips from image and mention tags', () => {
  const image = renderUserText('<image name="shot.png" path="/tmp/01-shot.png">look');
  assert.match(image, /inline-attachment/);
  assert.match(image, /shot\.png/);
  assert.match(image, /look/);
  const mention = renderUserText('<mention name="src/app.js">review');
  assert.match(mention, /src\/app\.js/);
  assert.match(mention, /review/);
});
