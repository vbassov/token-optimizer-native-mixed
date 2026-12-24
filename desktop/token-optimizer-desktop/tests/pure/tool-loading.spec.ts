import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { KEEP, MAX_TOOLS, POLICY_MAX_AGE_S, announce, parsePolicy, parseReceipt, receipt } from '../../src/tool-loading.ts'

const NOW = 1_800_000_000
const policy = (over: Record<string, unknown> = {}) => JSON.stringify({ v: 1, built_at: NOW - 60, tools: ['Workflow', 'Agent'], ...over })

test('a fresh policy names its tools, never an everyday or MCP one', () => {
  assert.deepEqual(parsePolicy(policy(), NOW), ['Workflow', 'Agent'])
  assert.deepEqual(parsePolicy(policy({ tools: [...KEEP, 'mcp__a__b', 'Workflow'] }), NOW), ['Workflow'])
})

test('the Go side keeps the same tools in front', () => {
  const go = readFileSync(new URL('../../../../tokopt/internal/hooks/misc/tool_loading_windows.go', import.meta.url), 'utf8')
  const list = /tlKeep = \[\]string\{([^}]*)\}/.exec(go)?.[1] ?? ''
  assert.deepEqual([...list.matchAll(/"([^"]+)"/g)].map(m => m[1]).sort(), [...KEEP].sort())
})

test('anything malformed, stale, from the future or too large moves nothing', () => {
  for (const raw of ['{', 'null', '[]', policy({ v: 2 }), policy({ tools: 'Workflow' }), policy({ tools: ['a b'] }), policy({ tools: ['*'] }),
    policy({ tools: [1] }), policy({ built_at: NOW - POLICY_MAX_AGE_S - 1 }), policy({ built_at: NOW + 90_000 }), policy({ built_at: null }),
    policy({ tools: Array.from({ length: MAX_TOOLS + 1 }, (_, i) => `T${i}`) })]) assert.deepEqual(parsePolicy(raw, NOW), [], raw.slice(0, 80))
})

test('a receipt reads back as it was written; a damaged one says nothing', () => {
  assert.deepEqual(parseReceipt(receipt(['Workflow'])), ['Workflow'])
  assert.deepEqual(parseReceipt(receipt([])), [])
  assert.equal(parseReceipt('{'), null)
})

test('moved tools join the list once, inside it; unknown wording is left alone', () => {
  const list = ['<system-reminder>', 'The following deferred tools are now available via ToolSearch. To load them:', 'McpTaskCheck: a hint.', 'WebSearch', '</system-reminder>', ''].join('\n')
  const text = announce(list, ['Workflow', 'Agent', 'WebSearch', 'McpTaskCheck', 'Agent'])
  assert.deepEqual(text.split('\n').slice(2), ['McpTaskCheck: a hint.', 'WebSearch', 'Agent', 'Workflow', '</system-reminder>', ''])
  assert.equal(announce(text, ['Workflow', 'Agent']), text)
  assert.equal(announce('Tools were removed:\nWebSearch\n', ['Agent']), 'Tools were removed:\nWebSearch\n')
})
