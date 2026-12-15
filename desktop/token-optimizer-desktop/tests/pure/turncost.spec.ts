// The cost of the next call and the compaction advice (src/turncost.ts).

import { test } from 'node:test'
import assert from 'node:assert/strict'

import { compactSavingUsd, ctxLabel, nextCallUsd, postCompactEstimate, usdLabel, type TurnRates } from '../../src/turncost.ts'
import { parseTurnRates } from '../../src/parse.ts'

const OPUS: TurnRates = {
  input: 5, cacheRead: 0.5, cacheWrite5m: 6.25, cacheWrite1h: 10, output: 25,
  callsPerMin: 2, lastCallTs: 1_000_000, avgOutput: 0, postCompactCtx: 0,
}

test('a warm call reads the context at the cache-read rate', () => {
  assert.equal(nextCallUsd(650_000, true, 3600, OPUS), 0.325)
  assert.equal(usdLabel(nextCallUsd(650_000, true, 3600, OPUS)), '$0.33')
})

test('a cold call writes the context at its lifetime rate, and output counts', () => {
  assert.equal(nextCallUsd(100_000, false, 3600, OPUS), 1)
  assert.equal(nextCallUsd(100_000, false, 300, OPUS), 0.625)
  assert.equal(nextCallUsd(100_000, true, 300, { ...OPUS, avgOutput: 4000 }), 0.15)
})

test('compacting is advised only when it pays at the recent rhythm', () => {
  const now = OPUS.lastCallTs + 60
  // 30 calls in 15 minutes over 650k: carrying on reads 19.5M, compacting ~4.5M.
  const saving = compactSavingUsd(650_000, now, OPUS)
  assert.ok(saving !== null && saving > 5, `saving ${saving}`)
  assert.equal(compactSavingUsd(100_000, now, OPUS), null, 'a small context')
  assert.equal(compactSavingUsd(650_000, now, { ...OPUS, callsPerMin: 0.1 }), null, 'one more call')
  assert.equal(compactSavingUsd(650_000, OPUS.lastCallTs + 3600, OPUS), null, 'idle')
  assert.equal(compactSavingUsd(650_000, now, { ...OPUS, postCompactCtx: 640_000 }), null, 'little to gain')
})

test('the post-compaction context is the measured one, else a tenth', () => {
  assert.equal(postCompactEstimate(650_000, OPUS), 65_000)
  assert.equal(postCompactEstimate(200_000, OPUS), 30_000)
  assert.equal(postCompactEstimate(650_000, { ...OPUS, postCompactCtx: 48_000 }), 48_000)
})

test('labels', () => {
  assert.equal(ctxLabel(650_000), '650k')
  assert.equal(ctxLabel(1_234_567), '1.2M')
  assert.equal(usdLabel(4.56), '$4.6')
  assert.equal(usdLabel(12.4), '$12')
})

test('turn_cost parses only with every rate positive', () => {
  const raw = {
    per_mtok: { input: 5, cache_read: 0.5, cache_write_5m: 6.25, cache_write_1h: 10, output: 25 },
    calls_per_min: 1.5, last_call_ts: 1700000000, avg_output: 900, post_compact_ctx: 0,
  }
  assert.deepEqual(parseTurnRates(raw), {
    input: 5, cacheRead: 0.5, cacheWrite5m: 6.25, cacheWrite1h: 10, output: 25,
    callsPerMin: 1.5, lastCallTs: 1700000000, avgOutput: 900, postCompactCtx: 0,
  })
  assert.equal(parseTurnRates({ ...raw, per_mtok: { ...raw.per_mtok, output: 0 } }), null)
  assert.equal(parseTurnRates(null), null)
  assert.equal(parseTurnRates({ calls_per_min: 1 }), null)
})
