import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

import {
  archiveKeyOk,
  countTokensLine,
  menuPlan,
  messageIdOf,
  placedReply,
  placedRowId,
  replyRowLabel,
  selectionTokens,
  turnCostFor,
  type TurnCost,
} from '../../src/menu.ts'
import type { ToolNote } from '../../src/toolnotes.ts'

const turns: unknown = JSON.parse(readFileSync(new URL('../fixtures/conversation-turns.json', import.meta.url), 'utf8'))

const A1 = 'msg_011AaaAaaAaaAaaAaaAaaAaa'
const A2 = 'msg_011BbbBbbBbbBbbBbbBbbBbb'
const A3 = 'msg_011CccCccCccCccCccCccCcc'
const B1 = 'msg_011DddDddDddDddDddDddDdd'
const C1 = 'msg_011EeeEeeEeeEeeEeeEeeEee'

test('turnCostFor: a reply is the run of calls that ends at the first call with no tools', () => {
  for (const id of [A1, A2, A3]) {
    const t = turnCostFor(turns, id)
    assert.ok(t, id)
    assert.equal(t.calls, 3)
    assert.equal(t.cacheRead, 1_900_000)
    assert.equal(t.fresh, 200 + 5000 + 100 + 3000 + 100 + 2000)
    assert.equal(t.output, 2700)
    assert.equal(t.model, 'claude-sonnet-4-5')
    assert.ok(t.usd !== null && Math.abs(t.usd - 1.02) < 1e-9)
    assert.ok(t.rereadShare > 0.99)
  }
})

test('turnCostFor: a single-call reply, another model, and a share under half', () => {
  const b = turnCostFor(turns, B1)!
  assert.equal(b.calls, 1)
  assert.equal(b.cacheRead, 20_000)
  assert.equal(b.fresh, 4_000)
  assert.ok(Math.abs(b.rereadShare - 20_000 / 24_000) < 1e-9)
  const c = turnCostFor(turns, C1)!
  assert.equal(c.model, 'claude-opus-4-1')
  assert.equal(c.rereadShare, 0)
})

test('turnCostFor: an unknown id, a null id, and input that is not turns give null (RF5)', () => {
  assert.equal(turnCostFor(turns, 'msg_nope'), null)
  assert.equal(turnCostFor(turns, ''), null)
  for (const bad of [null, undefined, 'x', 42, {}, { turns: [] }, [], [null, 3, 'x']]) assert.equal(turnCostFor(bad, A1), null)
  // A turn with no usable numbers still counts as zeros, never NaN; its cost is unknown, not zero.
  const t = turnCostFor([{ message_id: A1, tools_used: [] }], A1)!
  assert.deepEqual(t, { calls: 1, model: null, cacheRead: 0, fresh: 0, output: 0, usd: null, rereadShare: 0 })
})

test('turnCostFor: a call with an unknown cost makes the whole reply cost unknown, never zero (RF3)', () => {
  const call = (id: string, tools: string[], over: Record<string, unknown> = {}) =>
    ({ message_id: id, tools_used: tools, cache_read: 1000, input_tokens: 10, output_tokens: 20, cost_usd: 0.5, ...over })
  // Missing, null, text, non-finite and negative figures are all unknown.
  for (const bad of [undefined, null, '0.5', Number.NaN, Number.POSITIVE_INFINITY, -1]) {
    const rows = [call('m1', ['Read']), call('m2', [], { cost_usd: bad })]
    assert.equal(turnCostFor(rows, 'm2')!.usd, null, String(bad))
  }
  // Zero with tokens behind it is a model with no price, not a free call.
  assert.equal(turnCostFor([call('m1', ['Read'], { cost_usd: 0 }), call('m2', [])], 'm2')!.usd, null)
  assert.equal(turnCostFor([call('m1', [], { cost_usd: 0 })], 'm1')!.usd, null)
  // Every call priced: the sum, and a call with nothing to price is a true zero.
  assert.equal(turnCostFor([call('m1', ['Read']), call('m2', [])], 'm2')!.usd, 1)
  assert.equal(turnCostFor([call('m1', [], { cost_usd: 0, cache_read: 0, input_tokens: 0, output_tokens: 0 })], 'm1')!.usd, 0)
  // The rest of the reply is still counted.
  const t = turnCostFor([call('m1', ['Read'], { cost_usd: undefined }), call('m2', [])], 'm2')!
  assert.equal(t.calls, 2)
  assert.equal(t.cacheRead, 2000)
})

test('turnCostFor: an unreadable neighbour ends the run instead of joining it', () => {
  const rows = [
    { message_id: 'm1', tools_used: ['Read'], cache_read: 10, cost_usd: 1 },
    'junk',
    { message_id: 'm2', tools_used: ['Read'], cache_read: 10, cost_usd: 1 },
    { message_id: 'm3', tools_used: [], cache_read: 10, cost_usd: 1 },
  ]
  assert.equal(turnCostFor(rows, 'm2')!.calls, 2)
  assert.equal(turnCostFor(rows, 'm1')!.calls, 1)
})

test('messageIdOf: the row id loses its -t<N> block suffix', () => {
  assert.equal(messageIdOf('msg_011Ci2yqStszhZcUETHsDtNA-t0'), 'msg_011Ci2yqStszhZcUETHsDtNA')
  assert.equal(messageIdOf('msg_abc-t12'), 'msg_abc')
  assert.equal(messageIdOf('msg_abc'), 'msg_abc')
  assert.equal(messageIdOf(''), null)
  assert.equal(messageIdOf(undefined), null)
  assert.equal(messageIdOf(7), null)
  // Only a message id is one (a user message or a placed row is not).
  assert.equal(messageIdOf('toolu_01-t0'), null)
})

test('replyRowLabel: calls, cache read and dollars', () => {
  const t = turnCostFor(turns, A2)!
  assert.deepEqual(replyRowLabel(t), { label: 'Cost of this reply', dim: '3 calls · 1.9M cache read · $1.02' })
  assert.equal(replyRowLabel({ ...t, calls: 1 }).dim, '1 call · 1.9M cache read · $1.02')
  assert.equal(replyRowLabel({ ...t, cacheRead: 0 }).dim, '3 calls · $1.02')
  assert.equal(replyRowLabel({ ...t, usd: 0.004 }).dim, '3 calls · 1.9M cache read · under $0.01')
  // An unknown cost shows no dollar figure at all (RF3).
  assert.equal(replyRowLabel({ ...t, usd: null }).dim, '3 calls · 1.9M cache read')
  assert.equal(replyRowLabel({ ...t, usd: 0 }).dim, '3 calls · 1.9M cache read · under $0.01')
})

test('placedReply: the re-read share line shows only from one half up', () => {
  const t = turnCostFor(turns, A1)!
  const lines = placedReply(t)
  assert.equal(lines[0], 'Cost of this reply: $1.02 · 3 calls · sonnet')
  assert.equal(lines[1], '1.9M read from cache · 10.4k new input · 2.7k output')
  assert.equal(lines.length, 3)
  assert.match(lines[2]!, /^↺ 99% of the input was re-read from cache/)
  const low = placedReply({ ...t, rereadShare: 0.49 })
  assert.equal(low.length, 2)
  assert.equal(placedReply({ ...t, usd: null })[0], 'Cost of this reply: 3 calls · sonnet')
  assert.equal(placedReply({ ...t, usd: null, model: null })[0], 'Cost of this reply: 3 calls')
  assert.equal(placedReply({ ...t, rereadShare: 0.5 }).length, 3)
  assert.match(placedReply({ ...t, rereadShare: 0.5 })[2]!, /^↺ 50% of the input/)
})

test('selectionTokens: a quarter of the characters, rounded up', () => {
  assert.equal(selectionTokens('a'.repeat(4801)), 1201)
  assert.equal(selectionTokens('a'.repeat(4800)), 1200)
  assert.equal(selectionTokens('a'), 1)
  assert.equal(selectionTokens(''), 0)
})

test('countTokensLine: tokens, and what carrying them costs per call at the cache-read rate', () => {
  // 1201 tokens at $0.30 per million tokens is about a twentieth of a cent.
  assert.equal(countTokensLine(1201, 0.3), '≈ 1.2k tokens')
  assert.equal(countTokensLine(120_000, 0.3), '≈ 120k tokens · ≈ $0.04 per call')
  assert.equal(countTokensLine(2_000_000, 0.5), '≈ 2M tokens · ≈ $1.0 per call')
  assert.equal(countTokensLine(850, 0), '≈ 850 tokens')
  assert.equal(countTokensLine(850, Number.NaN), '≈ 850 tokens')
})

test('archiveKeyOk: only the archive alphabet, bounded', () => {
  assert.equal(archiveKeyOk('0123456789abcdef'), true)
  assert.equal(archiveKeyOk('a_b-C'), true)
  for (const bad of ['', '..', 'a b', 'a/b', 'a\\b', 'a.b', '-x', 'a'.repeat(129), 'k\0']) assert.equal(archiveKeyOk(bad), false, bad)
})

test('placedRowId: a valid, per-reply id', () => {
  const id = placedRowId('msg_011Ci2yqStszhZcUETHsDtNA')
  assert.match(id, /^reply-[A-Za-z0-9_-]{1,57}$/)
  assert.notEqual(id, placedRowId('msg_other'))
  assert.ok(placedRowId('x'.repeat(200)).length <= 64)
})

const note = (over: Partial<ToolNote> = {}): ToolNote => ({ toolUseId: 'toolu_1', kind: 'bash_compress', tokens: 45_000, original: 'abc123', ts: 1, ...over })

test('menuPlan: a reply row offers its cost; the message id comes from the row', () => {
  const plan = menuPlan({ row: { component: 'AssistantMessage', requestId: 'msg_011Ci2yqStszhZcUETHsDtNA-t0' } }, undefined, 0)
  assert.deepEqual(plan, [{ kind: 'reply-cost', key: 'reply-cost', label: 'Cost of this reply', dim: null, messageId: 'msg_011Ci2yqStszhZcUETHsDtNA' }])
  // A reply row whose id is not a message id offers nothing.
  assert.deepEqual(menuPlan({ row: { component: 'AssistantMessage', requestId: 'something' } }, undefined, 0), [])
})

test('menuPlan: a tool row with a note offers what was done, and the original when one is kept', () => {
  const props = { row: { component: 'ToolUse', requestId: 'toolu_1' } }
  const both = menuPlan(props, note(), 0)
  assert.deepEqual(both.map(i => i.kind), ['note', 'original'])
  assert.equal(both[0]!.label, 'What Token Optimizer did here')
  assert.equal(both[0]!.dim, '⇣ output compressed · 45k tokens kept out · original kept')
  assert.equal(both[1]!.label, 'View original output')
  assert.deepEqual(menuPlan(props, note({ original: '' }), 0).map(i => i.kind), ['note'])
  // No note for the row (or none of this session's): nothing (RF1).
  assert.deepEqual(menuPlan(props, undefined, 0), [])
  // A key that is not an archive key is never offered.
  assert.deepEqual(menuPlan(props, note({ original: '../x' }), 0).map(i => i.kind), ['note'])
})

test('menuPlan: a selection or code offers Count tokens, the selection first', () => {
  const sel = menuPlan({ selection: { text: 'a'.repeat(4801) }, code: { text: 'b'.repeat(40), isBlock: true } }, undefined, 0.3)
  assert.deepEqual(sel, [{ kind: 'count', key: 'count-tokens', label: 'Count tokens', dim: '≈ 1.2k tokens', tokens: 1201 }])
  const code = menuPlan({ code: { text: 'b'.repeat(40), isBlock: false } }, undefined, 0.3)
  assert.equal(code[0]!.dim, '≈ 10 tokens')
  assert.deepEqual(menuPlan({ selection: { text: '' } }, undefined, 0), [])
  assert.deepEqual(menuPlan({}, undefined, 0), [])
})

test('menuPlan: a row of another kind gets only what its selection or code earns', () => {
  const plan = menuPlan({ row: { component: 'UserMessage', requestId: 'u1' }, selection: { text: 'hello world!' } }, note(), 0)
  assert.deepEqual(plan.map(i => i.kind), ['count'])
})
