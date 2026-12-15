import { test } from 'node:test'
import assert from 'node:assert/strict'

import {
  BIG_READ_TOKENS,
  bigReadLine,
  groupLine,
  noteLine,
  outputTokens,
  parseToolNotes,
  snapshotDirs,
  toolNotesFileName,
  type ToolNote,
} from '../../src/toolnotes.ts'

const note = (over: Partial<ToolNote> = {}): ToolNote => ({ toolUseId: 'toolu_1', kind: 'skeleton', tokens: 0, original: '', ts: 1, ...over })

const line = (id: string, kind: string, tokens: number, original = '', ts = 1765800000.5) =>
  JSON.stringify({ tool_use_id: id, kind, tokens, original, ts })

test('parseToolNotes: three good lines, a torn last line and a stray line give three notes (RF2)', () => {
  const text = [
    line('toolu_a', 'skeleton', 1200),
    'not json at all',
    line('toolu_b', 'reread', 6100),
    line('toolu_c', 'bash_compress', 850, '0123456789abcdef'),
    '{"tool_use_id":"toolu_d","kind":"skel',
  ].join('\n')
  const notes = parseToolNotes(text)
  assert.deepEqual([...notes.keys()], ['toolu_a', 'toolu_b', 'toolu_c'])
  assert.deepEqual(notes.get('toolu_c'), { toolUseId: 'toolu_c', kind: 'bash_compress', tokens: 850, original: '0123456789abcdef', ts: 1765800000.5 })
})

test('parseToolNotes: the last line wins per id, and a line that is not a note is skipped', () => {
  const text = [
    line('toolu_a', 'skeleton', 1200),
    line('toolu_a', 'reread', 300),
    JSON.stringify({ tool_use_id: 'toolu_x', kind: 'mystery', tokens: 5, original: '', ts: 1 }),
    JSON.stringify({ tool_use_id: '', kind: 'skeleton', tokens: 5, original: '', ts: 1 }),
    JSON.stringify({ kind: 'skeleton', tokens: 5 }),
    '[1,2,3]',
    'null',
    '',
  ].join('\r\n')
  const notes = parseToolNotes(text)
  assert.deepEqual([...notes.keys()], ['toolu_a'])
  assert.equal(notes.get('toolu_a')?.kind, 'reread')
  assert.equal(notes.get('toolu_a')?.tokens, 300)
})

test('parseToolNotes: odd figures are cleaned, not trusted', () => {
  const text = JSON.stringify({ tool_use_id: 'toolu_a', kind: 'delta', tokens: -4, original: 7, ts: 'soon' })
  assert.deepEqual(parseToolNotes(text).get('toolu_a'), { toolUseId: 'toolu_a', kind: 'delta', tokens: 0, original: '', ts: 0 })
  assert.equal(parseToolNotes('').size, 0)
})

test('noteLine: one sentence per kind, with the figure only when there is one', () => {
  assert.equal(noteLine(note({ kind: 'skeleton', tokens: 12_400 })), '✂ structure only · 12.4k tokens kept out')
  assert.equal(noteLine(note({ kind: 'reread', tokens: 6_100 })), '↺ already read, unchanged · 6.1k tokens saved')
  assert.equal(noteLine(note({ kind: 'bash_compress', tokens: 45_000, original: 'abc' })), '⇣ output compressed · 45k tokens kept out · original kept')
  assert.equal(noteLine(note({ kind: 'delta', tokens: 3_200 })), 'Δ only what changed · 3.2k tokens saved')
  // No figure part when the count is unknown.
  assert.equal(noteLine(note({ kind: 'skeleton', tokens: 0 })), '✂ structure only')
  assert.equal(noteLine(note({ kind: 'reread', tokens: 0 })), '↺ already read, unchanged')
  assert.equal(noteLine(note({ kind: 'bash_compress', tokens: 0, original: 'abc' })), '⇣ output compressed · original kept')
  // "original kept" only when an archive key was written.
  assert.equal(noteLine(note({ kind: 'bash_compress', tokens: 850, original: '' })), '⇣ output compressed · 850 tokens kept out')
  assert.equal(noteLine(note({ kind: 'skeleton', tokens: 1_500_000 })), '✂ structure only · 1.5M tokens kept out')
})

test('groupLine: how many of the group were trimmed and what that kept out', () => {
  const notes = [note({ toolUseId: 'a', kind: 'skeleton', tokens: 12_000 }), note({ toolUseId: 'b', kind: 'reread', tokens: 6_500 })]
  assert.equal(groupLine(notes, 3), '✂ Token Optimizer: 2 of 3 trimmed · 18.5k tokens kept out')
  assert.equal(groupLine([], 3), null)
  // Nothing measured: no figure, and the total never reads smaller than the list.
  assert.equal(groupLine([note({ tokens: 0 })], 1), '✂ Token Optimizer: 1 of 1 trimmed')
  assert.equal(groupLine(notes, 1), '✂ Token Optimizer: 2 of 2 trimmed · 18.5k tokens kept out')
})

test('bigReadLine: silent under the threshold, then the size and what each later call costs', () => {
  assert.equal(BIG_READ_TOKENS, 20_000)
  assert.equal(bigReadLine(19_999, 0.3), null)
  assert.equal(bigReadLine(28_000, 0.3), '⚠ 28k tokens entered context · each later call ≈ $0.01 more')
  // No rate known, or a cost under half a cent: the size alone.
  assert.equal(bigReadLine(28_000, 0), '⚠ 28k tokens entered context')
  assert.equal(bigReadLine(28_000, 0.03), '⚠ 28k tokens entered context')
  assert.equal(bigReadLine(Number.NaN, 0.3), null)
})

test('outputTokens: a quarter of the text the result carries', () => {
  assert.equal(outputTokens(undefined), 0)
  assert.equal(outputTokens('x'.repeat(400)), 100)
  assert.equal(outputTokens({ type: 'text', file: { filePath: '/a.ts', content: 'y'.repeat(800), numLines: 3 } }), 200)
  assert.equal(outputTokens({ stdout: 'z'.repeat(40), stderr: 'w'.repeat(40) }), 20)
  assert.equal(outputTokens(42), 0)
})

test('outputTokens: the base64 of an image or PDF Read is not text, so no big-Read warning', () => {
  const b64 = 'A'.repeat(1_200_000)
  assert.equal(outputTokens({ type: 'image', file: { base64: b64, type: 'image/png', originalSize: 900_000 } }), 0)
  assert.equal(outputTokens({ type: 'pdf', file: { base64: b64, originalSize: 900_000 } }), 0)
  assert.equal(outputTokens([{ type: 'image', source: { type: 'base64', media_type: 'image/png', data: b64 } }]), 0)
  // The text beside a picture still counts.
  assert.equal(outputTokens([{ type: 'text', text: 'x'.repeat(40) }, { type: 'image', source: { type: 'base64', data: b64 } }]), 10)
  assert.equal(bigReadLine(outputTokens({ type: 'image', file: { base64: b64 } }), 0.3), null)
})

test('toolNotesFileName keeps what Token Optimizer keeps of the session id', () => {
  assert.equal(toolNotesFileName('9f1c-AB_12'), '9f1c-AB_12.jsonl')
  assert.equal(toolNotesFileName('../..\\evil/id'), 'evilid.jsonl')
  assert.equal(toolNotesFileName(''), 'unknown.jsonl')
  assert.equal(toolNotesFileName('///'), 'unknown.jsonl')
})

test('snapshotDirs: the override first, then each installed marketplace, then the script install', () => {
  const registry = JSON.stringify({ plugins: { 'token-optimizer@zeta': [{}], 'token-optimizer@alpha': [{}], 'other@x': [{}], 'token-optimizer@bad/name': [{}] } })
  assert.deepEqual(snapshotDirs({ claudeDir: 'C:/Users/me/.claude', registry }), [
    'C:/Users/me/.claude/plugins/data/token-optimizer-alpha/data',
    'C:/Users/me/.claude/plugins/data/token-optimizer-zeta/data',
    'C:/Users/me/.claude/_backups/token-optimizer',
  ])
  assert.deepEqual(snapshotDirs({ claudeDir: '/c/.claude/', registry: 'oops', snapshotEnv: ' /snap/dir/ ', pluginDataEnv: '/p/data' }), [
    '/snap/dir',
    '/p/data/data',
    '/c/.claude/_backups/token-optimizer',
  ])
  // A relative override is not followed; no Claude folder, no guesses under it.
  assert.deepEqual(snapshotDirs({ claudeDir: '', registry: '', snapshotEnv: 'rel/dir', pluginDataEnv: 'rel' }), [])
})
