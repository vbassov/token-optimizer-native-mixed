// Moves rarely used built-in tools behind ToolSearch: the engine side of ../src/tool-loading.ts,
// which holds the rules. Runs on every surface. TOKEN_OPTIMIZER_TOOL_LOADING=0 turns it off.
import type { EngineInterface, On } from 'claude-code'
import { POLICY_FILE, RECEIPT_DIR, announce, parsePolicy, parseReceipt, receipt } from '../src/tool-loading.ts'
import { switchedOff } from '../src/switches.ts'
import { dataDirs } from './data.ts'

/** Rows looked at for an answer: a conversation stopped midway ends in a few tool results. */
const LAST = 40

let isRegistered = false
let decided: { id: string; tools: Promise<ReadonlySet<string>> } | null = null
/** The conversation whose first list of waiting tools went out. */
let announced = ''

const NONE: ReadonlySet<string> = new Set()

async function readText($: EngineInterface, path: string): Promise<string | null> {
  try {
    return String(await $.fs.read(path))
  } catch {
    return null
  }
}

async function decide($: EngineInterface, id: string): Promise<ReadonlySet<string>> {
  try {
    if (!/^[A-Za-z0-9_-]{1,128}$/.test(id) || switchedOff(await $.env.get('TOKEN_OPTIMIZER_TOOL_LOADING'))) return NONE
    const pool = new Set((await $.tool.list()).map(t => t.name))
    if (!pool.has('ToolSearch')) return NONE // Nothing could load a waiting tool.
    const dirs = await dataDirs({
      envHome: () => $.env.get('HOME'),
      envUserProfile: () => $.env.get('USERPROFILE'),
      envConfigDir: () => $.env.get('CLAUDE_CONFIG_DIR'),
      envSnapshotDir: () => $.env.get('TOKEN_OPTIMIZER_SNAPSHOT_DIR'),
      envPluginData: () => $.env.get('TOKEN_OPTIMIZER_PLUGIN_DATA'),
      read: async path => String(await $.fs.read(path)),
    })
    for (const dir of dirs) {
      const raw = await readText($, `${dir}/${RECEIPT_DIR}/${id}.json`)
      if (raw !== null) return new Set(parseReceipt(raw) ?? [])
    }
    const rows = await $.session.messages({ last: LAST })
    if (!Array.isArray(rows) || rows.some(row => row.role === 'assistant')) return NONE
    const nowS = await $.clock.now() / 1000
    for (const dir of dirs) {
      const raw = await readText($, `${dir}/${POLICY_FILE}`)
      if (raw === null) continue
      const tools = parsePolicy(raw, nowS).filter(name => pool.has(name))
      if (!tools.length) return NONE
      // Not moved until it is on disk: a resumed conversation must find the same list.
      await $.fs.write(`${dir}/${RECEIPT_DIR}/${id}.json`, receipt(tools))
      return new Set(tools)
    }
  } catch { /* Claude Code's own tool list stands. */ }
  return NONE
}

async function moved($: EngineInterface): Promise<{ id: string; tools: ReadonlySet<string> }> {
  const id = await $.session.id()
  if (decided === null || decided.id !== id) decided = { id, tools: decide($, id) }
  const { tools } = decided
  return { id, tools: await tools }
}

export function resetToolLoading(): void {
  isRegistered = false
  decided = null
  announced = ''
}

/** Called from session.start, not at load: a Claude Code without these events keeps the band. */
export function startToolLoading($: EngineInterface, on: On): void {
  if (isRegistered) return
  isRegistered = true
  void moved($).catch(() => undefined) // Begun now, so the first request waits less.
  try {
    on('tool.describe', async ($, e, next) => {
      const answer = await next(e)
      if (e.isDeferred || answer.isDeferred || e.mcpServer !== undefined) return answer
      const { tools } = await moved($)
      return tools.has(e.tool) ? { ...answer, isDeferred: true } : answer
    })
    on('prompt.attachment', { type: 'deferred_tools_delta' }, async ($, e, next) => {
      // A subagent may lack a tool of the main list: only the main conversation is told of it.
      if (e.agentId !== undefined) return next(e)
      const { id, tools } = await moved($)
      if (announced === id || !tools.size) return next(e)
      announced = id
      // Rows already sent stay as they are: only a conversation with no answer yet is told here.
      const rows = await $.session.messages({ last: LAST }).catch(() => null)
      if (!Array.isArray(rows) || rows.some(row => row.role === 'assistant')) return next(e)
      return next({ ...e, text: announce(e.text, [...tools]) })
    })
  } catch { /* An older Claude Code: its own tool list stands. */ }
}
