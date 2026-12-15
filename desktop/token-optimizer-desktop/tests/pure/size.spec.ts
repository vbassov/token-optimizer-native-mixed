import { test } from 'node:test'
import assert from 'node:assert/strict'

import { envSize, storedSize, slimSide, slimFit, type SlimFitInput } from '../../src/size.ts'
import { sentence } from '../../src/ladder.ts'
import { snap, withQuality, TZ } from './fixtures.ts'

const text = (s: { runs: { text: string }[] }) => s.runs.map((r) => r.text).join('')

test('envSize: only slim slims, anything else (or unset) is full', () => {
  assert.equal(envSize('slim'), 'slim')
  assert.equal(envSize(' slim '), 'slim')
  assert.equal(envSize('SLIM'), 'slim')
  assert.equal(envSize('full'), 'full')
  assert.equal(envSize('banana'), 'full')
  assert.equal(envSize(''), 'full')
  assert.equal(envSize(undefined), 'full')
})

test('storedSize: only the two real sizes count, anything else is nothing stored', () => {
  assert.equal(storedSize('slim'), 'slim')
  assert.equal(storedSize('full'), 'full')
  assert.equal(storedSize('banana'), null)
  assert.equal(storedSize(''), null)
  assert.equal(storedSize(0), null)
  assert.equal(storedSize(null), null)
  assert.equal(storedSize(undefined), null)
  assert.equal(storedSize({ size: 'slim' }), null)
})

test('a calm sentence earns nothing on the slim line', () => {
  const say = sentence(snap(), TZ)
  assert.equal(say.tone, 'good')
  assert.equal(say.action, null)
  assert.deepEqual(slimSide(say), { kind: 'none' })
})

test('a busy note is calm: nothing on the right while Clean up runs', () => {
  const say = sentence(snap({ busy: 'clean' }), TZ)
  assert.equal(text(say), 'Cleaning up.')
  assert.deepEqual(slimSide(say), { kind: 'none' })
})

test('a sentence with a button shows its icon and that button, never its text', () => {
  const say = sentence(withQuality(snap(), { score: 60 }), TZ)
  assert.equal(say.action?.id, 'clean')
  const side = slimSide(say)
  assert.equal(side.kind, 'action')
  assert.equal(side.kind === 'action' && side.icon, 'slip')
  assert.equal(side.kind === 'action' && side.action.label, 'Clean up')
})

test('the armed Start fresh keeps its confirm button on the slim line', () => {
  const say = sentence(snap({ freshArmed: true }), TZ)
  const side = slimSide(say)
  assert.equal(side.kind, 'action')
  assert.equal(side.kind === 'action' && side.action.label, 'Click again to clear')
})

test('a bad sentence with no button shows its icon and its text', () => {
  const say = sentence(snap({ fiveHour: { percentUsed: 95, resetsAt: null } }), TZ)
  assert.equal(say.tone, 'bad')
  assert.equal(say.action, null)
  const side = slimSide(say)
  assert.equal(side.kind, 'warn')
  assert.equal(side.kind === 'warn' && side.icon, 'gauge')
  assert.match(side.kind === 'warn' ? text(side) : '', /5-hour limit 95% used/)
})

test('a warning sentence with no button shows its text too', () => {
  const s = snap({ cache: { state: 'warning', secondsLeft: 120, lifetime: 3600, measured: false, tokensAtStake: null } })
  const say = sentence(s, TZ)
  assert.equal(say.tone, 'caution')
  assert.equal(say.action, null)
  const side = slimSide(say)
  assert.equal(side.kind, 'warn')
  assert.match(side.kind === 'warn' ? text(side) : '', /Cache drops in 2:00/)
})

const MARKS = [
  { value: '88', label: 'quality' },
  { value: '62%', label: 'context' },
  { value: '60m', label: 'cache' },
  { value: '40%', label: '5 hours' },
  { value: '20%', label: 'week' },
]
const fit = (over: Partial<SlimFitInput>) => slimFit({ columns: 120, marks: MARKS, savings: null, sentence: null, sentenceIcon: false, status: null, ...over })
const SAVED = 'Saved $237/30d · 602.7M kept out'

test('slimFit: an unknown or ample width keeps everything', () => {
  assert.deepEqual(fit({ columns: undefined, savings: SAVED }), { labels: true, savings: true, sentence: true, clip: false })
  assert.deepEqual(fit({ columns: 400, savings: SAVED }), { labels: true, savings: true, sentence: true, clip: false })
  assert.deepEqual(fit({}), { labels: true, savings: true, sentence: true, clip: false })
})

test('slimFit: too wide for the words and the savings, the words go first and the savings stay', () => {
  assert.deepEqual(fit({ columns: 100, savings: SAVED }), { labels: false, savings: true, sentence: true, clip: false })
})

test('slimFit: then the savings go, then a warning\'s words, and only then do the marks clip', () => {
  const warn = 'Weekly limit 95% used. Renews Thursday, Oct 8 at 9:00 AM.'
  assert.deepEqual(fit({ columns: 70, savings: SAVED }), { labels: false, savings: false, sentence: true, clip: false })
  assert.deepEqual(fit({ columns: 130, sentence: warn, savings: null }), { labels: false, savings: true, sentence: true, clip: false })
  assert.deepEqual(fit({ columns: 70, sentence: warn }), { labels: false, savings: false, sentence: false, clip: false })
  assert.deepEqual(fit({ columns: 50, savings: SAVED, sentence: warn }), { labels: false, savings: false, sentence: false, clip: true })
  assert.deepEqual(fit({ columns: 50 }), { labels: false, savings: false, sentence: false, clip: true })
})

test('slimFit: each step only happens when the one before did not fit, and the result never grows with the width', () => {
  let last = { labels: false, savings: false, sentence: false, clip: true }
  const score = (f: typeof last) => Number(f.labels) + Number(f.savings) + Number(f.sentence) + Number(!f.clip)
  for (let columns = 30; columns <= 200; columns++) {
    const f = fit({ columns, savings: SAVED, sentence: 'x'.repeat(40), status: 'Opening the dashboard.' })
    assert.ok(score(f) >= score(last), `width ${columns} keeps at least what ${columns - 1} kept`)
    last = f
  }
})

test('a cold sentence that somehow lost its button is still not calm', () => {
  const say = { icon: 'cold' as const, tone: 'cold' as const, runs: [{ text: 'Cache is cold.' }], action: null }
  const side = slimSide(say)
  assert.equal(side.kind, 'warn')
})
