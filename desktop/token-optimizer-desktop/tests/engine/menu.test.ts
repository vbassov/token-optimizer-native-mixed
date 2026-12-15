// The right-click menu: Token Optimizer's rows on a reply, a tool row and a selection,
// and the cost row a press places in the chat.
import { expect } from 'claude-code/testing'

import { EXE, HOME, START, stub, test } from './world.ts'

const SNAP = `${HOME}/.claude/plugins/data/token-optimizer-alexgreensh-token-optimizer/data`
const notesPath = (sid = 'sess-1') => `${SNAP}/tool-notes/${sid}.jsonl`
const noteLine = (id: string, kind: string, tokens: number, original = '') => JSON.stringify({ tool_use_id: id, kind, tokens, original, ts: 1765800000.5 })

/** `tokopt conversation --json`: three calls of one reply, in the shape of tests/fixtures/conversation-turns.json (an engine test cannot read files). */
const turn = (i: number, id: string, tools: string[], over: Record<string, unknown>) => ({
  turn_index: i, role: 'assistant', input_tokens: 100, output_tokens: 500, cache_read: 600_000, cache_creation: 2_000, model: 'claude-sonnet-4-5',
  tools_used: tools, cost_usd: 0.34, request_id: `req_${i}`, message_id: id, ...over,
})
const CONVERSATION = JSON.stringify([
  turn(0, 'msg_011BbbBbbBbbBbbBbbBbbBbb', ['Read'], {}),
  turn(1, 'msg_011CccCccCccCccCccCccCcc', ['Bash'], { cache_read: 650_000 }),
  turn(2, 'msg_011DddDddDddDddDddDddDdd', [], { cache_read: 650_000 }),
])

const menu = (props: Record<string, unknown>) => ({ plugin: 'token-optimizer', component: 'ContextMenu', surface: 'desktop', props }) as const

const toolMenu = (id: string) => menu({ row: { component: 'ToolUse', requestId: id } })
const replyMenu = (requestId: string) => menu({ row: { component: 'AssistantMessage', requestId } })

test('a tool row with a note offers what was done and the original; pressing them toasts and opens', async ($, on) => {
  const w = stub(on)
  w.files[notesPath()] = [1, noteLine('toolu_1', 'bash_compress', 45_000, '0123456789abcdef') + '\n']
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(toolMenu('toolu_1'))
  const did = (await ui.find({ key: 'tool-did' }))!
  expect(did.props.label).toBe('What Token Optimizer did here')
  expect((await ui.find({ type: 'Text', text: '⇣ output compressed · 45k tokens kept out · original kept' }))?.props.dimColor).toBe(true)
  await ui.press({ key: 'tool-did' })
  expect(w.toasts).toEqual(['⇣ output compressed · 45k tokens kept out · original kept'])
  // Nothing ran until a press asked for it.
  expect(w.runs.some(r => r.argv.includes('tool-original'))).toBe(false)
  await ui.press({ key: 'tool-original' })
  await w.clock.settle()
  expect(w.runs.find(r => r.argv.includes('tool-original'))?.argv).toEqual([EXE, 'tool-original', '0123456789abcdef', '--session', 'sess-1'])
  expect(w.toasts.length).toBe(1)
})

test('View original output says so when the archive is gone', async ($, on) => {
  const w = stub(on, { toolOriginal: 'missing' })
  w.files[notesPath()] = [1, noteLine('toolu_1', 'bash_compress', 45_000, '0123456789abcdef') + '\n']
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(toolMenu('toolu_1'))
  await ui.press({ key: 'tool-original' })
  await w.clock.settle()
  expect(w.toasts).toEqual(['The original output is no longer available.'])
})

test("a note without an original offers no View original; another session's note offers nothing (RF1)", async ($, on) => {
  const w = stub(on)
  w.files[notesPath()] = [1, noteLine('toolu_1', 'skeleton', 12_400) + '\n']
  w.files[notesPath('sess-2')] = [1, noteLine('toolu_2', 'bash_compress', 900, 'ffffffffffffffff') + '\n']
  await $.session.start(START)
  await w.clock.settle()
  const mine = await $.ui.mount(toolMenu('toolu_1'))
  expect(await mine.find({ key: 'tool-did' })).toBeDefined()
  expect(await mine.find({ key: 'tool-original' })).toBeUndefined()
  const other = await $.ui.mount(toolMenu('toolu_2'))
  expect(await other.find({ key: 'tool-did' })).toBeUndefined()
  expect(await other.find({ key: 'tool-original' })).toBeUndefined()
})

test('Cost of this reply runs tokopt only on the press, then places the row', async ($, on) => {
  const w = stub(on, { conversation: CONVERSATION })
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(replyMenu('msg_011BbbBbbBbbBbbBbbBbbBbb-t0'))
  expect((await ui.find({ key: 'reply-cost' }))?.props.label).toBe('Cost of this reply')
  expect(w.runs.some(r => r.argv.includes('conversation'))).toBe(false)
  await ui.press({ key: 'reply-cost' })
  await w.clock.settle()
  expect(w.runs.find(r => r.argv.includes('conversation'))?.argv).toEqual([EXE, 'conversation', 'sess-1', '--json'])
  expect(w.placed).toEqual(['reply-msg_011BbbBbbBbbBbbBbbBbbBbb'])
  expect(w.toasts).toEqual([])
  const lines = (w.written.placed?.at(-1) as Record<string, string[]>)['reply-msg_011BbbBbbBbbBbbBbbBbbBbb']!
  expect(lines[0]).toBe('Cost of this reply: $1.02 · 3 calls · sonnet')
  expect(lines.length).toBe(3)
})

test('Cost of this reply: a reply not in the transcript, or tokopt failing, toasts the one line', async ($, on) => {
  const w = stub(on, { conversation: CONVERSATION })
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(replyMenu('msg_unknown-t0'))
  await ui.press({ key: 'reply-cost' })
  await w.clock.settle()
  expect(w.toasts).toEqual(['Cost not available for this reply.'])
  expect(w.placed).toEqual([])
  w.conversation = null
  await ui.press({ key: 'reply-cost' })
  await w.clock.settle()
  expect(w.toasts).toEqual(['Cost not available for this reply.', 'Cost not available for this reply.'])
})

test('a selection or code offers Count tokens, priced at the cache-read rate', async ($, on) => {
  const w = stub(on)
  const key = Object.keys(w.files).find(k => k.includes('quality-cache-sess-1'))!
  const q = JSON.parse(w.files[key]![1])
  w.files[key] = [1, JSON.stringify({ ...q, turn_cost: { per_mtok: { input: 3, cache_read: 0.9, cache_write_5m: 3.75, cache_write_1h: 6, output: 15 }, calls_per_min: 0, last_call_ts: 0, avg_output: 2000, post_compact_ctx: 0 } })]
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount(menu({ selection: { text: 'a'.repeat(240_000) } }))
  expect((await ui.find({ type: 'Text', text: '≈ 60k tokens · ≈ $0.05 per call' }))?.props.dimColor).toBe(true)
  await ui.press({ key: 'count-tokens' })
  expect(w.toasts).toEqual(['≈ 60k tokens · ≈ $0.05 per call'])
  const code = await $.ui.mount(menu({ code: { text: 'x'.repeat(40), isBlock: false } }))
  expect(await code.find({ type: 'Text', text: '≈ 10 tokens' })).toBeDefined()
})

test('TOKEN_OPTIMIZER_STATUS_MENU=0 adds no rows', async ($, on) => {
  const w = stub(on, { env: { TOKEN_OPTIMIZER_STATUS_MENU: '0' } })
  w.files[notesPath()] = [1, noteLine('toolu_1', 'skeleton', 12_400) + '\n']
  await $.session.start(START)
  await w.clock.settle()
  expect(await (await $.ui.mount(toolMenu('toolu_1'))).find({ key: 'tool-did' })).toBeUndefined()
  expect(await (await $.ui.mount(menu({ selection: { text: 'hello world' } }))).find({ key: 'count-tokens' })).toBeUndefined()
})

test('a placed cost row draws its lines; another id draws nothing', async ($, on) => {
  const w = stub(on, { seed: { placed: { 'reply-msg_1': ['Cost of this reply: $1.02 · 3 calls · sonnet', '1.9M read from cache · 10.4k new input · 2.7k output'] } } })
  await $.session.start(START)
  await w.clock.settle()
  const ui = await $.ui.mount({ plugin: 'token-optimizer', component: 'Placed', surface: 'desktop', props: { id: 'reply-msg_1', plugin: 'token-optimizer' } })
  expect(await ui.find({ type: 'Text', text: 'Cost of this reply: $1.02 · 3 calls · sonnet' })).toBeDefined()
  expect((await ui.find({ type: 'Text', text: '1.9M read from cache' }))?.props.dimColor).toBe(true)
  const other = await $.ui.mount({ plugin: 'token-optimizer', component: 'Placed', surface: 'desktop', props: { id: 'reply-msg_2', plugin: 'token-optimizer' } })
  expect(await other.find({ type: 'Text', text: 'Cost of this reply' })).toBeUndefined()
})
