import { test } from 'node:test'
import assert from 'node:assert/strict'

import { AGENT_WARN_USD, agentLine, mainCost, shortModel, warnCeiling, type AgentCost } from '../../src/agents.ts'

const agent = (over: Partial<AgentCost> = {}): AgentCost => ({ model: 'opus', usd: 0.41, unknownPrice: false, ...over })

test('agentLine: a runaway agent shows its cost and "over $10"', () => {
  assert.deepEqual(agentLine(agent({ usd: 24.86 }), 300, 10), { model: 'opus', cost: '$24.86', warn: 'over $10' })
})

test('agentLine: an agent dearer than the main session says so, below the ceiling', () => {
  const line = agentLine(agent({ usd: 161 }), 120, 500)
  assert.equal(line.cost, '$161.00')
  assert.equal(line.warn, 'already costs more than the main session')
})

test('agentLine: a cheap agent shows its cost and no warning', () => {
  assert.deepEqual(agentLine(agent({ usd: 0.41 }), 300, 10), { model: 'opus', cost: '$0.41', warn: null })
})

test('agentLine: under half a cent says "under $0.01", never $0.00', () => {
  for (const usd of [0.0004, 0.0049]) {
    assert.deepEqual(agentLine(agent({ usd }), 300, 10), { model: 'opus', cost: 'under $0.01', warn: null })
  }
  assert.equal(agentLine(agent({ usd: 0.005 }), 300, 10).cost, '$0.01')
})

test('agentLine: the ceiling itself is not over it; an unknown main cost compares nothing', () => {
  assert.equal(agentLine(agent({ usd: 10 }), 300, 10).warn, null)
  assert.equal(agentLine(agent({ usd: 50 }), null, 100).warn, null)
  assert.equal(agentLine(agent({ usd: 50 }), 0, 100).warn, null)
})

test('agentLine: an unknown cost is no figure and no warning, never $0.00 (RF3)', () => {
  for (const a of [agent({ usd: null }), agent({ usd: 0 }), agent({ usd: 99, unknownPrice: true }), agent({ usd: Number.NaN })]) {
    const line = agentLine(a, 5, 10)
    assert.equal(line.cost, null)
    assert.equal(line.warn, null)
  }
  // The model still shows.
  assert.equal(agentLine(agent({ usd: null }), 5, 10).model, 'opus')
  assert.equal(agentLine({ model: null, usd: null, unknownPrice: false }, 5, 10).model, null)
})

test('shortModel: the family name; an id it does not know is kept; nothing is null', () => {
  assert.equal(shortModel('claude-haiku-5-5'), 'haiku')
  assert.equal(shortModel('claude-opus-5-5'), 'opus')
  assert.equal(shortModel('claude-sonnet-5-5[1m]'), 'sonnet')
  assert.equal(shortModel('claude-3-5-haiku-20241022'), 'haiku')
  assert.equal(shortModel('gpt-x'), 'gpt-x')
  assert.equal(shortModel(undefined), null)
  assert.equal(shortModel('  '), null)
})

test('mainCost: the session total less what its agents cost', () => {
  assert.ok(Math.abs((mainCost(45.19, [0.007, 0.008]) ?? 0) - 45.175) < 1e-9)
  assert.equal(mainCost(10, []), 10)
  assert.equal(mainCost(10, [null, undefined as never, 4]), 6)
  // Never below zero (a ledger that restarted under it).
  assert.equal(mainCost(1, [3]), 0)
  assert.equal(mainCost(null, [1]), null)
  assert.equal(mainCost(Number.NaN, [1]), null)
})

test('warnCeiling: a positive number; anything else is the default', () => {
  assert.equal(AGENT_WARN_USD, 10)
  assert.equal(warnCeiling('25'), 25)
  assert.equal(warnCeiling(' 7.5 '), 7.5)
  for (const bad of [undefined, '', 'abc', '0', '-3', 'Infinity']) assert.equal(warnCeiling(bad), AGENT_WARN_USD)
})
