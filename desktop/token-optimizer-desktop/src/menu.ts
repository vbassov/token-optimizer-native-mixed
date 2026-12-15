// What the desktop app's right-click menu offers on a row, and the words for it.
// Pure.
//
// A ContextMenu ask carries what the pointer was on (`row`, `selection`, `code`,
// types/claude-code ContextMenu); this decides which of Token Optimizer's rows
// to add, and says what each shows. The hooks module draws them and runs what
// a press does (`tokopt conversation`, `tokopt tool-original`).
import { shortModel } from './agents.ts'
import { figure, noteLine, type ToolNote } from './toolnotes.ts'
import { usdLabel } from './turncost.ts'

/** What a reply cost: the run of API calls behind it (see turnCostFor). */
export type TurnCost = {
  calls: number
  model: string | null
  /** Tokens read from the prompt cache, over every call. */
  cacheRead: number
  /** Tokens processed fresh: plain input plus cache writes. */
  fresh: number
  output: number
  /** Null when any call of the reply has no known cost: an unknown cost is never shown as a small one. */
  usd: number | null
  /** Cache-read tokens as a share of every input token (0 to 1). */
  rereadShare: number
}

const isRecord = (v: unknown): v is Record<string, unknown> => v !== null && typeof v === 'object' && !Array.isArray(v)

/** A count from a transcript figure: finite and not negative, else 0. */
const count = (v: unknown): number => (typeof v === 'number' && Number.isFinite(v) && v > 0 ? v : 0)

/**
 * The API message id behind an AssistantMessage row: the row's `requestId` is
 * that id plus a block suffix (`msg_01…-t0`), which the transcript's
 * `message.id` does not carry. Null for anything that is not a message id.
 */
export function messageIdOf(requestId: unknown): string | null {
  if (typeof requestId !== 'string') return null
  return /^(msg_[A-Za-z0-9_]+?)(?:-t\d+)?$/.exec(requestId)?.[1] ?? null
}

/**
 * What the reply holding `messageId` cost, from `tokopt conversation --json`
 * (one entry per API call, each with its `message_id`). A reply is the run of
 * calls from the first one after a call that used no tools up to the first call
 * that used none: each tool-using call is followed by another that reads its
 * results, and the call with no tools is the answer. Null when `turns` is not
 * a list or holds no such call (an older tokopt has no `message_id`).
 */
export function turnCostFor(turns: unknown, messageId: string): TurnCost | null {
  if (!Array.isArray(turns) || messageId === '') return null
  const at = turns.findIndex(t => isRecord(t) && t.message_id === messageId)
  if (at < 0) return null
  const usedTools = (t: unknown): boolean => isRecord(t) && Array.isArray(t.tools_used) && t.tools_used.length > 0
  let start = at
  while (start > 0 && isRecord(turns[start - 1]) && usedTools(turns[start - 1])) start -= 1
  let end = at
  while (end + 1 < turns.length && isRecord(turns[end + 1]) && usedTools(turns[end])) end += 1
  let cacheRead = 0
  let fresh = 0
  let output = 0
  let usd: number | null = 0
  for (const t of turns.slice(start, end + 1)) {
    if (!isRecord(t)) continue
    const tokens = count(t.cache_read) + count(t.input_tokens) + count(t.cache_creation) + count(t.output_tokens)
    cacheRead += count(t.cache_read)
    fresh += count(t.input_tokens) + count(t.cache_creation)
    output += count(t.output_tokens)
    // A priced call has a figure above zero. Missing, malformed, or zero beside real tokens
    // (a model with no price) is unknown, and one unknown call makes the whole reply unknown.
    const c = t.cost_usd
    const known = typeof c === 'number' && Number.isFinite(c) && c >= 0 && (c > 0 || tokens === 0)
    usd = known && usd !== null ? usd + c : null
  }
  const model = (turns[at] as Record<string, unknown>).model
  const input = cacheRead + fresh
  return {
    calls: end - start + 1,
    model: typeof model === 'string' && model !== '' && model !== 'unknown' && model !== '<synthetic>' ? model : null,
    cacheRead,
    fresh,
    output,
    usd,
    rereadShare: input > 0 ? cacheRead / input : 0,
  }
}

/** $1.02, under $0.01, $150. */
function replyUsd(usd: number): string {
  if (usd < 0.005) return 'under $0.01'
  return usd < 100 ? `$${usd.toFixed(2)}` : `$${Math.round(usd)}`
}

const callsWord = (n: number): string => `${n} ${n === 1 ? 'call' : 'calls'}`

/** The menu row's words once a reply's cost is known: 'Cost of this reply' over '3 calls · 1.9M cache read · $1.02'. */
export function replyRowLabel(t: TurnCost): { label: string; dim: string } {
  const parts = [callsWord(t.calls)]
  if (t.cacheRead > 0) parts.push(`${figure(t.cacheRead)} cache read`)
  if (t.usd !== null) parts.push(replyUsd(t.usd))
  return { label: 'Cost of this reply', dim: parts.join(' · ') }
}

/** The lines of the row placed in the chat. The re-read line only when at least half the input was re-read. */
export function placedReply(t: TurnCost): string[] {
  const model = shortModel(t.model ?? undefined)
  const lines = [
    `Cost of this reply: ${[t.usd !== null ? replyUsd(t.usd) : null, callsWord(t.calls), model].filter(p => p !== null).join(' · ')}`,
    `${figure(t.cacheRead)} read from cache · ${figure(t.fresh)} new input · ${figure(t.output)} output`,
  ]
  if (t.rereadShare >= 0.5) {
    lines.push(`↺ ${Math.round(t.rereadShare * 100)}% of the input was re-read from cache; a shorter context makes every call cheaper`)
  }
  return lines
}

/** The id `$.ui.place` is given for a reply's row: 1 to 64 of letters, digits, `_` and `-`. */
export function placedRowId(messageId: string): string {
  const safe = messageId.replace(/[^A-Za-z0-9_-]/g, '').slice(0, 57)
  return `reply-${safe === '' ? 'x' : safe}`
}

/** What a selection or a code block weighs: a quarter of its characters, rounded up. */
export function selectionTokens(text: string): number {
  return Math.ceil(text.length / 4)
}

/** '≈ 1.2k tokens', plus '≈ $0.04 per call' (carried at the cache-read rate, USD per million tokens) once that is half a cent. */
export function countTokensLine(tokens: number, perMtokCacheRead: number): string {
  const usd = Number.isFinite(perMtokCacheRead) && perMtokCacheRead > 0 ? (tokens * perMtokCacheRead) / 1e6 : 0
  return `≈ ${figure(tokens)} tokens${usd >= 0.005 ? ` · ≈ ${usdLabel(usd)} per call` : ''}`
}

/** An archive key as `tokopt tool-original` takes it: the archive's own alphabet, bounded. */
export function archiveKeyOk(key: string): boolean {
  return key.length > 0 && key.length <= 128 && /^[A-Za-z0-9_-]+$/.test(key) && !key.startsWith('-')
}

/** What the engine's ContextMenu ask says the pointer was on, as far as the plan reads it. */
export type MenuProps = {
  row?: { component?: unknown; requestId?: unknown }
  selection?: { text?: unknown }
  code?: { text?: unknown; isBlock?: unknown }
}

export type MenuItem =
  | { kind: 'reply-cost'; key: string; label: string; dim: null; messageId: string }
  | { kind: 'note'; key: string; label: string; dim: string }
  | { kind: 'original'; key: string; label: string; dim: string; archiveKey: string }
  | { kind: 'count'; key: string; label: string; dim: string; tokens: number }

/**
 * The rows to add to one right-click menu. `note` is the note of the tool row
 * under the pointer, from the live session's own notes (undefined for none);
 * `cacheReadRate` the live session's cache-read price per million tokens (0
 * when unknown).
 */
export function menuPlan(props: MenuProps, note: ToolNote | undefined, cacheReadRate: number): MenuItem[] {
  const items: MenuItem[] = []
  const row = isRecord(props.row) ? props.row : null
  if (row !== null && row.component === 'AssistantMessage') {
    const messageId = messageIdOf(row.requestId)
    if (messageId !== null) items.push({ kind: 'reply-cost', key: 'reply-cost', label: 'Cost of this reply', dim: null, messageId })
  }
  if (row !== null && row.component === 'ToolUse' && note !== undefined) {
    items.push({ kind: 'note', key: 'tool-did', label: 'What Token Optimizer did here', dim: noteLine(note) })
    if (archiveKeyOk(note.original)) {
      items.push({ kind: 'original', key: 'tool-original', label: 'View original output', dim: 'Opens the full text Token Optimizer kept', archiveKey: note.original })
    }
  }
  const text = isRecord(props.selection) && typeof props.selection.text === 'string' && props.selection.text !== ''
    ? props.selection.text
    : isRecord(props.code) && typeof props.code.text === 'string' && props.code.text !== '' ? props.code.text : ''
  if (text !== '') {
    const tokens = selectionTokens(text)
    items.push({ kind: 'count', key: 'count-tokens', label: 'Count tokens', dim: countTokensLine(tokens, cacheReadRate), tokens })
  }
  return items
}
