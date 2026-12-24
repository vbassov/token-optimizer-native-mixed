// Tools the person hardly uses wait behind ToolSearch, on every surface (hooks/tool-loading.ts).
import type { On } from 'claude-code'
import { expect, type Engine } from 'claude-code/testing'

import { NOW_MS, START, stub, test, type World } from './world.ts'

const DIR = '/data/to'
const POLICY = `${DIR}/tool-loading.json`
const RECEIPT = `${DIR}/tool-loading-receipts/sess-1.json`
const policy = (tools: string[]) => JSON.stringify({ v: 1, built_at: NOW_MS / 1000 - 60, tools })
const LIST = 'The following deferred tools are now available via ToolSearch. To load them:\nWebSearch'

type Setup = { files?: Record<string, string>; env?: Record<string, string>; pool?: string[]; answered?: boolean; writeFails?: boolean }

async function begin($: Engine, on: On, { files = {}, env, answered = false, writeFails = false, pool = ['Bash', 'ToolSearch', 'Workflow', 'Agent'] }: Setup) {
  const wrote: Record<string, string> = {}
  const w: World = stub(on, { sessionId: 'sess-1', env: { TOKEN_OPTIMIZER_SNAPSHOT_DIR: DIR, ...env } })
  for (const [path, text] of Object.entries(files)) w.files[path] = [5, text]
  on('fs.write', (_, e) => {
    if (writeFails) throw new Error('disk full')
    const given = e as { data?: unknown; text?: unknown }
    wrote[e.path.replace(/\\/g, '/').replace(/^[A-Za-z]:/, '')] =String(given.data ?? given.text)
    return { value: undefined }
  })
  on('tool.describe', (_, e) => ({ description: e.description, isDeferred: e.isDeferred }))
  on('tool.list', () => ({ value: pool.map(name => ({ name, description: name, mcp: false })) as never }))
  on('prompt.attachment', (_, e) => ({ text: e.text }))
  on('session.messages', () => ({ value: (answered ? [{ role: 'user' }, { role: 'assistant' }] : []) as never }))
  await $.session.start({ ...START, surface: 'terminal' })
  await w.clock.settle()
  const waits = async (tool: string) =>
    (await $.tool.describe({ tool, description: tool, provider: { plugin: 'engine', tier: 'core' } } as never)).isDeferred === true
  const list = async (agentId?: string) =>
    (await $.prompt.attachment({ type: 'deferred_tools_delta', text: LIST, origin: { kind: 'engine' }, ...(agentId ? { agentId } : {}) } as never)).text
  return { w, wrote, waits, list }
}

test('a new conversation moves the policy tools, names them once and leaves a receipt', async ($, on) => {
  const s = await begin($, on, { files: { [POLICY]: policy(['Workflow', 'Bash', 'NotHere']) } })
  expect([await s.waits('Workflow'), await s.waits('Bash'), await s.waits('Agent')]).toEqual([true, false, false])
  expect(await s.list('a1')).toBe(LIST)
  expect(await s.list()).toBe(`${LIST}\nWorkflow`)
  expect(await s.list()).toBe(LIST)
  expect(JSON.parse(s.wrote[RECEIPT]!)).toEqual({ v: 1, tools: ['Workflow'] })
})

test('a resumed conversation without a receipt keeps its tool list', async ($, on) => {
  const s = await begin($, on, { files: { [POLICY]: policy(['Workflow']) }, answered: true })
  expect(await s.waits('Workflow')).toBe(false)
  expect(await s.list()).toBe(LIST)
  expect(Object.keys(s.wrote)).toEqual([])
})

test('a resumed conversation moves what it began with, not what the policy says now', async ($, on) => {
  const s = await begin($, on, { files: { [POLICY]: policy(['Workflow']), [RECEIPT]: '{"v":1,"tools":["Agent"]}' }, answered: true })
  expect([await s.waits('Workflow'), await s.waits('Agent')]).toEqual([false, true])
  expect(await s.list()).toBe(LIST)
})

test('after a clear the new conversation is decided anew', async ($, on) => {
  const s = await begin($, on, { files: { [POLICY]: policy(['Workflow']), [RECEIPT]: '{"v":1,"tools":[]}' } })
  expect(await s.waits('Workflow')).toBe(false)
  s.w.sessionId = 'sess-2'
  expect(await s.waits('Workflow')).toBe(true)
  expect(await s.list()).toBe(`${LIST}\nWorkflow`)
})

for (const [why, setup] of Object.entries<Setup>({
  'no policy': {},
  'the switch off': { files: { [POLICY]: policy(['Workflow']) }, env: { TOKEN_OPTIMIZER_TOOL_LOADING: '0' } },
  'no ToolSearch to load it with': { files: { [POLICY]: policy(['Workflow']) }, pool: ['Bash', 'Workflow'] },
  'a receipt that cannot be written': { files: { [POLICY]: policy(['Workflow']) }, writeFails: true },
})) {
  test(`${why}: Claude Code's own tool list stands`, async ($, on) => {
    const s = await begin($, on, setup)
    expect(await s.waits('Workflow')).toBe(false)
    expect(await s.list()).toBe(LIST)
  })
}
